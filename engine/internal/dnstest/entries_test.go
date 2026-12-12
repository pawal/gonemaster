package dnstest

import (
	"slices"
	"strings"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/internal/tagcover"
	"codeberg.org/pawal/gonemaster/internal/tbtest"
)

// entry builds a log entry directly so tests can pick module/testcase freely.
func entry(tag string, args map[string]any) *logger.Entry {
	return &logger.Entry{Tag: tag, Args: args, Testcase: "TEST01", Module: "Test"}
}

func TestHasTagAndEntryByTag(t *testing.T) {
	entries := []*logger.Entry{entry("A", nil), nil, entry("B", map[string]any{"ns": "ns1.test"})}

	if !HasTag(entries, "B") {
		t.Fatal("expected HasTag to find B")
	}
	if HasTag(entries, "MISSING") {
		t.Fatal("expected HasTag not to find MISSING")
	}
	if got := EntryByTag(entries, "B"); got == nil || got.Args["ns"] != "ns1.test" {
		t.Fatalf("unexpected entry for B: %#v", got)
	}
	if got := EntryByTag(entries, "MISSING"); got != nil {
		t.Fatalf("expected nil for a missing tag, got %#v", got)
	}
}

func TestCountTag(t *testing.T) {
	entries := []*logger.Entry{entry("A", nil), nil, entry("B", nil), entry("A", nil)}
	if got := CountTag(entries, "A"); got != 2 {
		t.Fatalf("CountTag(A) = %d, want 2", got)
	}
	if got := CountTag(entries, "MISSING"); got != 0 {
		t.Fatalf("CountTag(MISSING) = %d, want 0", got)
	}
}

func TestTagsSkipsNilEntries(t *testing.T) {
	got := Tags([]*logger.Entry{entry("A", nil), nil, entry("B", nil)})
	if strings.Join(got, ",") != "A,B" {
		t.Fatalf("unexpected tags: %v", got)
	}
}

func TestSignatureRendersModuleTestcaseTagLevel(t *testing.T) {
	got := Signature([]*logger.Entry{entry("A", nil), nil})
	if len(got) != 1 {
		t.Fatalf("expected one signature line, got %v", got)
	}
	if !strings.HasPrefix(got[0], "Test/TEST01/A/") {
		t.Fatalf("unexpected signature: %q", got[0])
	}
}

func TestRequireEntryByTagAndStringArg(t *testing.T) {
	entries := []*logger.Entry{entry("A", map[string]any{"ns": "ns1.test", "n": 1})}

	got := RequireEntryByTag(t, entries, "A")
	if RequireStringArg(t, got, "ns") != "ns1.test" {
		t.Fatalf("unexpected ns arg: %#v", got.Args["ns"])
	}

	tbtest.MustFail(t, "expected a MISSING entry", func(tb *tbtest.TB) { RequireEntryByTag(tb, entries, "MISSING") })
	tbtest.MustFail(t, "expected string arg n", func(tb *tbtest.TB) { RequireStringArg(tb, got, "n") })
}

func TestAssertOnlyTag(t *testing.T) {
	entries := []*logger.Entry{entry("WANTED", nil), entry("ALSO", nil)}

	AssertOnlyTag(t, entries, "WANTED", []string{"NOT_FIRED"})

	tbtest.MustFail(t, "expected MISSING to fire", func(tb *tbtest.TB) {
		AssertOnlyTag(tb, entries, "MISSING", nil)
	})
	tbtest.MustFail(t, "expected ALSO not to fire alongside WANTED", func(tb *tbtest.TB) {
		AssertOnlyTag(tb, entries, "WANTED", []string{"ALSO"})
	})
}

func TestRequireHelpersRecordMatchedEntries(t *testing.T) {
	entries := []*logger.Entry{entry("WANTED", map[string]any{"ns": "ns1.test"}), entry("ALSO", nil)}

	for _, tc := range []struct {
		name string
		call func(t *testing.T)
		want []string
	}{
		{"RequireEntryByTag", func(t *testing.T) { RequireEntryByTag(t, entries, "ALSO") }, []string{"ALSO"}},
		{"RequireStringArg", func(t *testing.T) { RequireStringArg(t, entries[0], "ns") }, []string{"WANTED"}},
		{"AssertOnlyTag", func(t *testing.T) { AssertOnlyTag(t, entries, "WANTED", []string{"NOT_FIRED"}) }, []string{"WANTED"}},
		{"failed AssertOnlyTag", func(t *testing.T) {
			tbtest.MustFail(t, "expected ALSO not to fire", func(tb *tbtest.TB) { AssertOnlyTag(tb, entries, "WANTED", []string{"ALSO"}) })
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
				if r.Module != "test" || r.Testcase != "test01" || r.Test != t.Name() {
					t.Fatalf("unexpected record %+v", r)
				}
				got = append(got, r.Tag)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("recorded %v, want %v", got, tc.want)
			}
		})
	}
}
