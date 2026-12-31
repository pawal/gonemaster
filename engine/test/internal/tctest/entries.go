package tctest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/internal/tagcover"
)

// TB is the subset of testing.TB the assertion helpers use.
type TB interface {
	Helper()
	Cleanup(func())
	Context() context.Context
	Fatalf(format string, args ...any)
	Name() string
}

// Has reports whether any entry carries the tag.
func Has(entries []*logger.Entry, tag string) bool {
	return First(entries, tag) != nil
}

// Count returns the number of entries carrying the tag.
func Count(entries []*logger.Entry, tag string) int {
	n := 0
	for _, entry := range entries {
		if entry != nil && entry.Tag == tag {
			n++
		}
	}
	return n
}

// First returns the first entry carrying the tag, or nil.
func First(entries []*logger.Entry, tag string) *logger.Entry {
	for _, entry := range entries {
		if entry != nil && entry.Tag == tag {
			return entry
		}
	}
	return nil
}

// All returns every entry carrying the tag, in emission order.
func All(entries []*logger.Entry, tag string) []*logger.Entry {
	var out []*logger.Entry
	for _, entry := range entries {
		if entry != nil && entry.Tag == tag {
			out = append(out, entry)
		}
	}
	return out
}

// Tags returns the tags of all entries, in emission order.
var Tags = dnstest.Tags

// TagsWithPrefix returns the tags starting with prefix, in emission order.
func TagsWithPrefix(entries []*logger.Entry, prefix string) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry != nil && strings.HasPrefix(entry.Tag, prefix) {
			out = append(out, entry.Tag)
		}
	}
	return out
}

// RequireTag fails the test unless the tag was emitted, and returns its first entry.
func RequireTag(t TB, entries []*logger.Entry, tag string) *logger.Entry {
	t.Helper()
	entry := First(entries, tag)
	if entry == nil {
		t.Fatalf("expected %s, got %v", tag, Tags(entries))
	}
	tagcover.Mark(t, entry)
	return entry
}

// RequireTags fails the test unless every tag was emitted.
func RequireTags(t TB, entries []*logger.Entry, tags ...string) {
	t.Helper()
	found := make([]*logger.Entry, 0, len(tags))
	for _, tag := range tags {
		entry := First(entries, tag)
		if entry == nil {
			t.Fatalf("expected %s, got %v", tag, Tags(entries))
		}
		found = append(found, entry)
	}
	tagcover.Mark(t, found...)
}

// RequireNoTag fails the test if any of the tags was emitted.
func RequireNoTag(t TB, entries []*logger.Entry, tags ...string) {
	t.Helper()
	for _, tag := range tags {
		if Has(entries, tag) {
			t.Fatalf("did not expect %s, got %v", tag, Tags(entries))
		}
	}
}

// RequireCount fails the test unless the tag was emitted exactly want times.
func RequireCount(t TB, entries []*logger.Entry, tag string, want int) {
	t.Helper()
	if got := Count(entries, tag); got != want {
		t.Fatalf("expected %d %s entries, got %d (%v)", want, tag, got, Tags(entries))
	}
	if want > 0 {
		tagcover.Mark(t, First(entries, tag))
	}
}

// RequireFindings asserts that the entries with the tag prefix are exactly want, as "TAG key=value ... [servers]".
func RequireFindings(t TB, entries []*logger.Entry, prefix string, want ...string) {
	t.Helper()
	var got []string
	for _, entry := range entries {
		if entry == nil || !strings.HasPrefix(entry.Tag, prefix) {
			continue
		}
		line := entry.Tag
		for _, key := range slices.Sorted(maps.Keys(entry.Args)) {
			if key != "servers" {
				line += fmt.Sprintf(" %s=%v", key, entry.Args[key])
			}
		}
		if _, ok := entry.Args["servers"]; ok {
			line += fmt.Sprintf(" %v", ServerNames(t, entry.Args))
		}
		got = append(got, line)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	RequireTags(t, entries, TagsWithPrefix(entries, prefix)...)
}

// RequireLimit fails the test unless one LIMIT_REACHED for bound was logged by testcase with these args.
func RequireLimit(t TB, entries []*logger.Entry, testcase string, bound string, limit int, count int) {
	t.Helper()
	var found []*logger.Entry
	for _, entry := range All(entries, "LIMIT_REACHED") {
		if entry.Args["bound"] == bound {
			found = append(found, entry)
		}
	}
	if len(found) != 1 {
		t.Fatalf("LIMIT_REACHED %s entries = %d, want 1", bound, len(found))
	}
	entry := found[0]
	if entry.Module != logger.ModuleName || entry.Testcase != testcase || entry.Args["limit"] != limit || entry.Args["count"] != count {
		t.Fatalf("LIMIT_REACHED = %s/%s %v, want %s/%s limit %d count %d", entry.Module, entry.Testcase, entry.Args, logger.ModuleName, testcase, limit, count)
	}
	tagcover.Mark(t, entry)
}

// Normalize renders entries as "module:testcase:tag args" strings for comparison.
func Normalize(entries []*logger.Entry) []string {
	normalized := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		item := entry.Module + ":" + entry.Testcase + ":" + entry.Tag
		if args := entry.ArgString(); args != "" {
			item += " " + args
		}
		normalized = append(normalized, item)
	}
	return normalized
}

// NormalizeStable is Normalize without System/Unspecified DEBUG entries, whose
// emission order varies under parallel execution.
func NormalizeStable(entries []*logger.Entry) []string {
	kept := make([]*logger.Entry, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || isSystemDebug(entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return Normalize(kept)
}

func isSystemDebug(entry *logger.Entry) bool {
	return strings.EqualFold(entry.Module, "System") &&
		strings.EqualFold(entry.Testcase, "Unspecified") &&
		strings.HasPrefix(strings.ToUpper(entry.Level()), "DEBUG")
}
