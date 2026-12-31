package main

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestComparePlaceholdersParityPass(t *testing.T) {
	missing, extra := comparePlaceholders("Nameserver {ns} has address {address}.", "Adresse {address} pa {ns}.")
	if len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("expected no parity issues, got missing=%v extra=%v", missing, extra)
	}
}

func TestComparePlaceholdersParityFail(t *testing.T) {
	missing, extra := comparePlaceholders("Nameserver {ns} has address {address}.", "Adresse pa {ns}.")
	if !reflect.DeepEqual(missing, []string{"address"}) {
		t.Fatalf("expected missing [address], got %v", missing)
	}
	if len(extra) != 0 {
		t.Fatalf("expected no extra placeholders, got %v", extra)
	}
}

func TestLegacyPlaceholderFailForNonAllowlistedContext(t *testing.T) {
	e := entry{
		context: "ADDRESS:TEST",
		msgID:   "Nameserver {nsname} has IP {ip}.",
	}
	got := legacyKeysForEntry(e)
	want := []string{"ip", "nsname"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected legacy keys %v, got %v", want, got)
	}
}

func TestLegacyPlaceholderFailForFormerAllowlistedContext(t *testing.T) {
	e := entry{
		context: "SYSTEM:LOOKUP_ERROR",
		msgID:   "DNS query to {ns} for {domain}/{type}/{class} failed with error: {message}",
	}
	got := legacyKeysForEntry(e)
	want := []string{"class", "type"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected legacy keys %v, got %v", want, got)
	}
}

func TestLegacyPlaceholderAllowlistEmpty(t *testing.T) {
	if len(legacyPlaceholderAllowlist) != 0 {
		t.Fatalf("expected empty allowlist, got %d entries", len(legacyPlaceholderAllowlist))
	}
}

func TestParsePOIgnoresObsoleteEntries(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "sample.po")
	content := `#~ msgctxt "OLD:LEGACY"
#~ msgid "Old {nsname}"
#~ msgstr "Gammal {nsname}"

msgctxt "BASIC:OK"
msgid "All good for {ns}."
msgstr "Allt bra for {ns}."
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write po file: %v", err)
	}

	entries, err := parsePO(path)
	if err != nil {
		t.Fatalf("parsePO: %v", err)
	}
	var nonEmpty []entry
	for _, e := range entries {
		if e.context != "" || e.msgID != "" || e.msgStr != "" {
			nonEmpty = append(nonEmpty, e)
		}
	}
	if len(nonEmpty) != 1 {
		t.Fatalf("expected exactly one non-empty parsed entry, got %d", len(nonEmpty))
	}
	if nonEmpty[0].context != "BASIC:OK" {
		t.Fatalf("expected BASIC:OK context, got %q", nonEmpty[0].context)
	}
	if got := legacyKeysForEntry(nonEmpty[0]); len(got) != 0 {
		t.Fatalf("expected no legacy keys in parsed non-obsolete entry, got %v", got)
	}
}

// TestMessagesUseSpecifiedArgs checks each message against the argument table of its spec.
func TestMessagesUseSpecifiedArgs(t *testing.T) {
	specs, err := filepath.Glob("../../../docs/specifications/tests/*/*.md")
	if err != nil || len(specs) == 0 {
		t.Fatalf("no testcase specs: %v", err)
	}
	row := regexp.MustCompile("(?m)^\\| `([A-Z][A-Z0-9_]+)` \\| `([a-z0-9_]+|-)` \\|")
	args := map[string]map[string]bool{}
	for _, path := range specs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		module := strings.ToUpper(filepath.Base(filepath.Dir(path)))
		for _, m := range row.FindAllStringSubmatch(string(data), -1) {
			key := module + ":" + m[1]
			if args[key] == nil {
				args[key] = map[string]bool{}
			}
			args[key]["{"+m[2]+"}"] = true
		}
	}

	catalogs, err := filepath.Glob("../../../share/lang/*.po")
	if err != nil || len(catalogs) == 0 {
		t.Fatalf("no catalogs: %v", err)
	}
	checked := 0
	for _, path := range catalogs {
		entries, err := parsePO(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			known := args[e.context]
			if known == nil {
				continue
			}
			checked++
			for _, p := range placeholderPattern.FindAllString(e.msgID+e.msgStr, -1) {
				if !known[p] {
					t.Errorf("%s: %s uses %s, which its spec does not list", filepath.Base(path), e.context, p)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no message has a specified argument table")
	}
}
