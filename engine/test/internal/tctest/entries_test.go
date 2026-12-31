package tctest

import (
	"reflect"
	"slices"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/internal/tagcover"
	"codeberg.org/pawal/gonemaster/internal/tbtest"
)

// entry builds a log entry directly so tests can pick module/testcase freely.
func entry(tag string, args map[string]any) *logger.Entry {
	return &logger.Entry{Tag: tag, Args: args, Testcase: "TEST01", Module: "Test"}
}

func TestHasCountFirstAll(t *testing.T) {
	entries := []*logger.Entry{
		entry("A", nil),
		nil,
		entry("B", map[string]any{"n": 1}),
		entry("B", map[string]any{"n": 2}),
	}

	if !Has(entries, "A") {
		t.Fatalf("expected Has to find A")
	}
	if Has(entries, "C") {
		t.Fatalf("did not expect Has to find C")
	}
	if got := Count(entries, "B"); got != 2 {
		t.Fatalf("expected 2 B entries, got %d", got)
	}
	if got := Count(entries, "C"); got != 0 {
		t.Fatalf("expected 0 C entries, got %d", got)
	}

	first := First(entries, "B")
	if first == nil || first.Args["n"] != 1 {
		t.Fatalf("expected the first B entry, got %#v", first)
	}
	if First(entries, "C") != nil {
		t.Fatalf("expected nil for a missing tag")
	}
	if got := All(entries, "B"); len(got) != 2 {
		t.Fatalf("expected 2 B entries, got %d", len(got))
	}
	if All(entries, "C") != nil {
		t.Fatalf("expected nil for a missing tag")
	}
}

func TestTagsSkipsNilEntries(t *testing.T) {
	entries := []*logger.Entry{entry("A", nil), nil, entry("DS21_B", nil)}

	if got, want := Tags(entries), []string{"A", "DS21_B"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	if got, want := TagsWithPrefix(entries, "DS21_"), []string{"DS21_B"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	if got := TagsWithPrefix(entries, "NONE_"); len(got) != 0 {
		t.Fatalf("expected no tags, got %v", got)
	}
}

func TestRequireHelpersPass(t *testing.T) {
	entries := []*logger.Entry{entry("A", nil), entry("B", nil), entry("B", nil)}

	if got := RequireTag(t, entries, "A"); got == nil || got.Tag != "A" {
		t.Fatalf("expected the A entry, got %#v", got)
	}
	RequireTags(t, entries, "A", "B")
	RequireNoTag(t, entries, "C", "D")
	RequireCount(t, entries, "B", 2)
	RequireCount(t, entries, "C", 0)
}

func TestRequireFindingsComparesArgsAndServers(t *testing.T) {
	entries := []*logger.Entry{
		entry("A_TWO", map[string]any{"servers": []map[string]any{{"ns": "ns2"}, {"ns": "ns1"}}, "keytag": 2, "algo": "x"}),
		nil,
		entry("B", nil),
		entry("A_ONE", nil),
	}
	RequireFindings(t, entries, "A_", "A_ONE", "A_TWO algo=x keytag=2 [ns1 ns2]")
	RequireFindings(t, entries, "C_")
}

func TestRequireHelpersFail(t *testing.T) {
	entries := []*logger.Entry{entry("A", nil)}

	t.Run("missing tag", func(t *testing.T) {
		tbtest.MustFail(t, "expected B", func(tb *tbtest.TB) { RequireTag(tb, entries, "B") })
	})
	t.Run("missing tag in list", func(t *testing.T) {
		tbtest.MustFail(t, "expected B", func(tb *tbtest.TB) { RequireTags(tb, entries, "A", "B") })
	})
	t.Run("unwanted tag", func(t *testing.T) {
		tbtest.MustFail(t, "did not expect A", func(tb *tbtest.TB) { RequireNoTag(tb, entries, "A") })
	})
	t.Run("wrong count", func(t *testing.T) {
		tbtest.MustFail(t, "expected 2 A entries", func(tb *tbtest.TB) { RequireCount(tb, entries, "A", 2) })
	})
	t.Run("other findings", func(t *testing.T) {
		tbtest.MustFail(t, "findings:\nA\nwant:\nA [ns1]", func(tb *tbtest.TB) { RequireFindings(tb, entries, "A", "A [ns1]") })
	})
	t.Run("no entries at all", func(t *testing.T) {
		tbtest.MustFail(t, "expected A", func(tb *tbtest.TB) { RequireTag(tb, nil, "A") })
	})
}

func TestNormalize(t *testing.T) {
	entries := []*logger.Entry{
		entry("A", nil),
		nil,
		entry("B", map[string]any{"ns": "ns1.example"}),
	}

	want := []string{"Test:TEST01:A", "Test:TEST01:B ns=ns1.example"}
	if got := Normalize(entries); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestNormalizeStableDropsSystemDebugOnly(t *testing.T) {
	log := logger.New()
	log.SetProfile(&profile.Profile{TestLevels: map[string]map[string]string{
		"SYSTEM": {"SYSTEM_NOTICE": "NOTICE"},
	}})
	systemDebug := addEntry(t, log, "system_debug", "System", "Unspecified")
	systemNotice := addEntry(t, log, "system_notice", "System", "Unspecified")
	testcaseDebug := addEntry(t, log, "testcase_debug", "Test", "TEST01")

	entries := []*logger.Entry{systemDebug, systemNotice, testcaseDebug}
	if got := len(Normalize(entries)); got != 3 {
		t.Fatalf("expected Normalize to keep all three entries, got %d", got)
	}

	stable := NormalizeStable(entries)
	want := []string{"System:Unspecified:SYSTEM_NOTICE", "Test:TEST01:TESTCASE_DEBUG"}
	if !reflect.DeepEqual(stable, want) {
		t.Fatalf("expected %v, got %v", want, stable)
	}
}

func addEntry(t *testing.T, log *logger.Logger, tag string, module string, testcase string) *logger.Entry {
	t.Helper()
	e, err := log.Add(tag, nil, module, testcase)
	if err != nil {
		t.Fatalf("add %s: %v", tag, err)
	}
	return e
}

func TestRequireLimit(t *testing.T) {
	limit := func(bound string, count int) *logger.Entry {
		return &logger.Entry{Tag: "LIMIT_REACHED", Module: logger.ModuleName, Testcase: "DNSSEC08",
			Args: map[string]any{"bound": bound, "limit": 4, "count": count}}
	}
	entries := []*logger.Entry{limit("keys_per_tag", 6), limit("rrsigs_per_rrset", 9)}
	RequireLimit(t, entries, "DNSSEC08", "keys_per_tag", 4, 6)

	cases := map[string]func(tb *tbtest.TB){
		"LIMIT_REACHED nsec3_iterations entries = 0": func(tb *tbtest.TB) { RequireLimit(tb, entries, "DNSSEC08", "nsec3_iterations", 4, 6) },
		"want System/DNSSEC09":                       func(tb *tbtest.TB) { RequireLimit(tb, entries, "DNSSEC09", "keys_per_tag", 4, 6) },
		"limit 4 count 7":                            func(tb *tbtest.TB) { RequireLimit(tb, entries, "DNSSEC08", "keys_per_tag", 4, 7) },
	}
	for want, fn := range cases {
		t.Run(want, func(t *testing.T) { tbtest.MustFail(t, want, fn) })
	}
}

func TestRequireHelpersRecordMatchedEntries(t *testing.T) {
	zone := func(tag string) *logger.Entry {
		return &logger.Entry{Tag: tag, Module: "Zone", Testcase: "ZONE01", Args: map[string]any{"ns": "ns1.example"}}
	}
	b := zone("B")
	limit := &logger.Entry{Tag: "LIMIT_REACHED", Module: logger.ModuleName, Testcase: "DNSSEC08",
		Args: map[string]any{"bound": "keys_per_tag", "limit": 4, "count": 6}}
	entries := []*logger.Entry{zone("A"), b, zone("B"), limit}

	for _, tc := range []struct {
		name string
		call func(t *testing.T)
		want []string
	}{
		{"RequireTag", func(t *testing.T) { RequireTag(t, entries, "B") }, []string{"zone/zone01/B"}},
		{"RequireTags", func(t *testing.T) { RequireTags(t, entries, "A", "B") }, []string{"zone/zone01/A", "zone/zone01/B"}},
		{"RequireCount", func(t *testing.T) { RequireCount(t, entries, "B", 2) }, []string{"zone/zone01/B"}},
		{"RequireCount zero", func(t *testing.T) { RequireCount(t, entries, "C", 0) }, nil},
		{"RequireNoTag", func(t *testing.T) { RequireNoTag(t, entries, "C") }, nil},
		{"RequireLimit", func(t *testing.T) { RequireLimit(t, entries, "DNSSEC08", "keys_per_tag", 4, 6) }, []string{"system/dnssec08/LIMIT_REACHED"}},
		{"RequireArg", func(t *testing.T) { RequireArg(t, b, "ns", "ns1.example") }, []string{"zone/zone01/B"}},
		{"RequireArgShape", func(t *testing.T) { RequireArgShape(t, b, ArgShape{NS: "ns1.example"}) }, []string{"zone/zone01/B"}},
		{"failed RequireTags", func(t *testing.T) {
			tbtest.MustFail(t, "expected MISSING", func(tb *tbtest.TB) { RequireTags(tb, entries, "A", "MISSING") })
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(tagcover.Env, dir)
			tc.call(t)

			records, err := tagcover.Read(dir)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range records {
				if r.Test != t.Name() {
					t.Fatalf("record test = %q, want %q", r.Test, t.Name())
				}
				got = append(got, r.Module+"/"+r.Testcase+"/"+r.Tag)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("recorded %v, want %v", got, tc.want)
			}
		})
	}
}
