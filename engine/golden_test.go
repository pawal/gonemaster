package engine

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"codeberg.org/pawal/gonemaster/engine/asnlookup"
	"codeberg.org/pawal/gonemaster/engine/badkeys"
	"codeberg.org/pawal/gonemaster/engine/cachefile"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/recursor"
)

const goldenDir = "testdata/golden"

var updateGolden = flag.Bool("update", false, "rewrite the expected files of TestGolden")

// goldenSkip lists tags that depend on the build or on sent queries.
var goldenSkip = []string{"GLOBAL_VERSION", "DEPENDENCY_VERSION", "ASN_LOOKUP_SOURCE", "EXTERNAL_QUERY", "FAST_FAIL_SKIP"}

type goldenZone struct {
	Domain     string    `json:"domain"`
	CapturedAt time.Time `json:"captured_at"`
	Seed       uint64    `json:"seed"`
	Why        string    `json:"why"`
}

// file returns the path of the zone's file with the given suffix.
func (z goldenZone) file(suffix string) string {
	name := z.Domain
	if name == "." {
		name = "root"
	}
	return filepath.Join(goldenDir, name+suffix)
}

// goldenZones returns the zones of corpus.json.
func goldenZones(t *testing.T) []goldenZone {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(goldenDir, "corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var zones []goldenZone
	if err := json.Unmarshal(raw, &zones); err != nil {
		t.Fatal(err)
	}
	return zones
}

// TestGolden replays every captured zone offline and compares its findings with the expected file.
func TestGolden(t *testing.T) {
	zones := goldenZones(t)
	for _, suffix := range []string{".cache.json.gz", ".golden"} {
		files, err := filepath.Glob(filepath.Join(goldenDir, "*"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if len(zones) == 0 || (!*updateGolden && len(files) != len(zones)) {
			t.Errorf("%d %s files for %d zones in corpus.json", len(files), suffix, len(zones))
		}
	}

	blocklist := goldenBlocklist(t)
	loader := &badkeys.Loader{}
	var mu sync.Mutex
	tags := map[string]bool{}
	t.Cleanup(func() { t.Logf("%d distinct tags at INFO or above", len(tags)) })

	for _, z := range zones {
		t.Run(z.Domain, func(t *testing.T) {
			t.Parallel()
			if z.Why == "" || z.CapturedAt.IsZero() {
				t.Error("corpus.json has no why or captured_at for the zone")
			}
			got, found := replayGolden(t, z, blocklist, loader)
			mu.Lock()
			maps.Copy(tags, found)
			mu.Unlock()

			if *updateGolden {
				if err := os.WriteFile(z.file(".golden"), []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(z.file(".golden"))
			if err != nil {
				t.Fatal(err)
			}
			if diff := goldenDiff(strings.Split(strings.TrimSpace(string(want)), "\n"), got); len(diff) > 0 {
				t.Errorf("findings differ from %s:\n%s", z.file(".golden"), strings.Join(diff, "\n"))
			}
		})
	}
}

// goldenBlocklist writes a blocklist with the two listed keys of wb.sidnlabs.nl, so the host's own is not read.
func goldenBlocklist(t *testing.T) string {
	t.Helper()
	data, err := hex.DecodeString("1a0b485bd6cec84eec9b9e0494eeda0d" + "9043674edb933c2ada49f6363ac0810d")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blocklist.dat"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// replayGolden runs z from its capture and returns the sorted lines of its expected file and its tags at INFO or above.
func replayGolden(t *testing.T, z goldenZone, blocklist string, loader *badkeys.Loader) ([]string, map[string]bool) {
	t.Helper()
	store, asn := nameserver.NewCacheStore(), asnlookup.NewCache()
	rec, err := recursor.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := cachefile.Restore(z.file(".cache.json.gz"), store, rec, asn, cachefile.WithStrict()); err != nil {
		t.Fatal(err)
	}
	entries, err := Run(RunRequest{
		Domain:          z.Domain,
		MinLevel:        "DEBUG",
		Now:             z.CapturedAt,
		Seed:            z.Seed,
		NoNetwork:       true,
		SkipIPv6Detect:  true,
		BadkeysPath:     &blocklist,
		Badkeys:         loader,
		NameserverCache: store,
		Recursor:        rec,
		ASNCache:        asn,
		Context:         t.Context(),
	})
	if err != nil {
		t.Fatal(err)
	}

	tags := map[string]bool{}
	for _, e := range entries {
		if e.Level != "DEBUG" && !slices.Contains(goldenSkip, e.Tag) {
			tags[e.Tag] = true
		}
	}
	lines := goldenLines(t, entries)
	for _, miss := range store.Misses() {
		_, question, _ := strings.Cut(miss, " ")
		lines = append(lines, "UNANSWERED "+question)
	}
	slices.Sort(lines)
	return slices.Compact(lines), tags
}

// goldenLines returns one line per entry, without the tags of goldenSkip.
func goldenLines(t *testing.T, entries []LogEntry) []string {
	t.Helper()
	var lines []string
	for _, e := range entries {
		if slices.Contains(goldenSkip, e.Tag) {
			continue
		}
		var args bytes.Buffer
		enc := json.NewEncoder(&args)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(e.Args); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.Join([]string{e.Module, e.Testcase, e.Tag, e.Level, strings.TrimSpace(args.String())}, " "))
	}
	return lines
}

// goldenDiff returns the lines only in want, marked "-", and only in got, marked "+".
func goldenDiff(want, got []string) []string {
	var diff []string
	for _, line := range want {
		if !slices.Contains(got, line) {
			diff = append(diff, "- "+line)
		}
	}
	for _, line := range got {
		if !slices.Contains(want, line) {
			diff = append(diff, "+ "+line)
		}
	}
	return diff
}

func TestGoldenDiff(t *testing.T) {
	want := []string{"Basic Basic01 A INFO {}", "Zone Zone01 B ERROR {}", "Zone Zone02 C INFO {}"}
	got := []string{"Basic Basic01 A INFO {}", "UNANSWERED NAME=x", "Zone Zone01 B NOTICE {}"}
	diff := []string{"- Zone Zone01 B ERROR {}", "- Zone Zone02 C INFO {}", "+ UNANSWERED NAME=x", "+ Zone Zone01 B NOTICE {}"}
	if out := goldenDiff(want, got); !slices.Equal(out, diff) {
		t.Errorf("diff = %q, want %q", out, diff)
	}
	if out := goldenDiff(want, want); len(out) != 0 {
		t.Errorf("diff of equal lines = %q, want none", out)
	}
}
