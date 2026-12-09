package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureModules() map[string]map[string][]string {
	return map[string]map[string][]string{
		"basic": {"basic01": {"A", "SHARED"}},
		"zone":  {"zone01": {"B", "SHARED"}, "zone02": {"C"}},
	}
}

func writeRecords(t *testing.T, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "1.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunCountsTagsAndTestcaseTags(t *testing.T) {
	dir := writeRecords(t,
		`{"module":"basic","testcase":"basic01","tag":"A","test":"TestA"}`,
		`{"module":"basic","testcase":"basic01","tag":"A","test":"TestA2"}`,
		`{"module":"zone","testcase":"zone01","tag":"SHARED","test":"TestB"}`,
		`{"module":"zone","testcase":"zone02","tag":"A","test":"TestC"}`,
		`{"module":"system","testcase":"dnssec08","tag":"LIMIT_REACHED","test":"TestD"}`,
		`{"module":"test","testcase":"test01","tag":"C","test":"TestE"}`,
		`{"module":"system","testcase":"zone02","tag":"C","test":"TestF"}`,
	)

	var out strings.Builder
	if err := run(&out, fixtureModules(), dir, true); err != nil {
		t.Fatal(err)
	}
	want := `Emittable tags asserted by an engine test:  2/4  50.0%
Testcase tags asserted in their testcase:   2/5  40.0%

module  tags          testcase tags
basic   2/2   100.0%  1/2  50.0%
zone    1/3   33.3%   1/3  33.3%

Asserted under a testcase whose Metadata() does not declare the tag:
  zone zone02 A

Testcase tags no test asserts in their testcase:
  basic basic01 SHARED (asserted in another testcase)
  zone zone01 B
  zone zone02 C
`
	if out.String() != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestRunOmitsUncoveredListByDefault(t *testing.T) {
	dir := writeRecords(t, `{"module":"basic","testcase":"basic01","tag":"A","test":"TestA"}`)

	var out strings.Builder
	if err := run(&out, fixtureModules(), dir, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "no test asserts") {
		t.Fatalf("expected no uncovered list, got:\n%s", out.String())
	}
}

func TestRunFailsWithoutRecords(t *testing.T) {
	for _, tc := range []struct {
		name, dir, want string
	}{
		{"no dir flag", "", "-dir is required"},
		{"empty dir", t.TempDir(), "no records in "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(&strings.Builder{}, fixtureModules(), tc.dir, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected an error containing %q, got %v", tc.want, err)
			}
		})
	}
}
