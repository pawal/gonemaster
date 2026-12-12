package tagcover

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/logger"
)

func entry(module, testcase, tag string) *logger.Entry {
	return &logger.Entry{Module: module, Testcase: testcase, Tag: tag}
}

func TestMarkWithoutEnvWritesNothing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(Env, "")
	Mark(t, entry("DNSSEC", "DNSSEC10", "DS10_HAS_NSEC3"))

	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("expected no files, got %d", len(files))
	}
}

func TestMarkAppendsRecordsThatReadReturns(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(Env, dir)
	Mark(t, entry("DNSSEC", "DNSSEC10", "DS10_HAS_NSEC3"), entry("Connectivity", "CONNECTIVITY01", "CN01_IPV4_TCP_OK"))
	Mark(t, entry("Zone", "ZONE11", "Z11_NO_SPF_FOUND"))

	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	name := "TestMarkAppendsRecordsThatReadReturns"
	want := []Record{
		{Module: "dnssec", Testcase: "dnssec10", Tag: "DS10_HAS_NSEC3", Test: name},
		{Module: "connectivity", Testcase: "connectivity01", Tag: "CN01_IPV4_TCP_OK", Test: name},
		{Module: "zone", Testcase: "zone11", Tag: "Z11_NO_SPF_FOUND", Test: name},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Read = %v, want %v", got, want)
	}
}

func TestMarkFromConcurrentTestsLosesNoRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(Env, dir)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { Mark(t, entry("Basic", "BASIC01", "B01_CHILD_FOUND")) })
	}
	wg.Wait()

	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 32 {
		t.Fatalf("expected 32 records, got %d", len(got))
	}
}

func TestReadJoinsFilesAndSkipsOthers(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("1.jsonl", `{"module":"basic","testcase":"basic01","tag":"B01_CHILD_FOUND","test":"TestA"}`+"\n")
	write("2.jsonl", `{"module":"zone","testcase":"zone01","tag":"Z01_MNAME_IS_LOCALHOST","test":"TestB"}`+"\n")
	write("test.log", "not a record\n")

	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []Record{
		{Module: "basic", Testcase: "basic01", Tag: "B01_CHILD_FOUND", Test: "TestA"},
		{Module: "zone", Testcase: "zone01", Tag: "Z01_MNAME_IS_LOCALHOST", Test: "TestB"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Read = %v, want %v", got, want)
	}
}

func TestReadNamesTheMalformedLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.jsonl")
	if err := os.WriteFile(path, []byte(`{"tag":"A"}`+"\n{\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Read(dir)
	if err == nil || !strings.HasPrefix(err.Error(), path+":2: ") {
		t.Fatalf("expected an error naming %s:2, got %v", path, err)
	}
}
