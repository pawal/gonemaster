// Package tagcover records the finding tags that engine tests assert, for the tag coverage count.
package tagcover

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"codeberg.org/pawal/gonemaster/engine/logger"
)

// Env names the directory records are written to; empty disables recording.
const Env = "GONEMASTER_TAG_COVERAGE_DIR"

// Record is one asserted tag.
type Record struct {
	Module   string `json:"module"`
	Testcase string `json:"testcase"`
	Tag      string `json:"tag"`
	Test     string `json:"test"`
}

// TB is the subset of testing.TB that Mark uses.
type TB interface {
	Name() string
	Fatalf(format string, args ...any)
}

var mu sync.Mutex

// Mark appends a record per entry to this process's file in the Env directory.
func Mark(t TB, entries ...*logger.Entry) {
	dir := os.Getenv(Env)
	if dir == "" || len(entries) == 0 {
		return
	}
	var buf []byte
	for _, entry := range entries {
		line, err := json.Marshal(Record{
			Module:   strings.ToLower(entry.Module),
			Testcase: strings.ToLower(entry.Testcase),
			Tag:      entry.Tag,
			Test:     t.Name(),
		})
		if err != nil {
			t.Fatalf("tag coverage: %v", err)
		}
		buf = append(append(buf, line...), '\n')
	}
	mu.Lock()
	defer mu.Unlock()
	path := filepath.Join(dir, strconv.Itoa(os.Getpid())+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("tag coverage: %v", err)
	}
	_, werr := f.Write(buf)
	if err := errors.Join(werr, f.Close()); err != nil {
		t.Fatalf("tag coverage: %v", err)
	}
}

// Read returns the records of every .jsonl file in dir.
func Read(dir string) ([]Record, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, path := range paths {
		records, err := readFile(path)
		if err != nil {
			return nil, err
		}
		out = append(out, records...)
	}
	return out, nil
}

func readFile(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Record
	scanner := bufio.NewScanner(f)
	for n := 1; scanner.Scan(); n++ {
		var record Record
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		out = append(out, record)
	}
	return out, scanner.Err()
}
