// Command registry-check compares the IANA DNSSEC algorithm and DS digest registries with the snapshots the engine tests read.
//
// Usage:
//
//	go run ./tools/registry-check [--algorithms URL|PATH] [--digests URL|PATH] [--snapshots DIR]
//
// It needs the network, and is never part of make test.
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	algorithmsURL  = "https://www.iana.org/assignments/dns-sec-alg-numbers/dns-sec-alg-numbers-1.csv"
	digestsURL     = "https://www.iana.org/assignments/ds-rr-types/ds-rr-types-1.csv"
	snapshotDir    = "engine/internal/ianatest"
	algorithmsFile = "dns-sec-alg-numbers.csv"
	digestsFile    = "ds-rr-types.csv"
	fetchTimeout   = 30 * time.Second
)

type options struct {
	algorithms string
	digests    string
	snapshots  string
}

func main() {
	opts := options{}
	flag.StringVar(&opts.algorithms, "algorithms", algorithmsURL, "algorithm registry CSV, URL or path")
	flag.StringVar(&opts.digests, "digests", digestsURL, "DS digest registry CSV, URL or path")
	flag.StringVar(&opts.snapshots, "snapshots", snapshotDir, "directory of the snapshots")
	flag.Parse()

	if err := run(opts); err != nil {
		fmt.Fprintln(os.Stderr, "registry-check:", err)
		os.Exit(1)
	}
}

func run(opts options) error {
	var problems []string
	for _, r := range []struct{ name, source, file string }{
		{"algorithm", opts.algorithms, algorithmsFile},
		{"digest", opts.digests, digestsFile},
	} {
		current, err := read(r.source)
		if err != nil {
			return err
		}
		snapshot, err := os.ReadFile(filepath.Join(opts.snapshots, r.file))
		if err != nil {
			return err
		}
		diff, err := compare(r.name, snapshot, current)
		if err != nil {
			return err
		}
		problems = append(problems, diff...)
	}
	if len(problems) > 0 {
		return errors.New(opts.snapshots + " differs from IANA:\n  " + strings.Join(problems, "\n  ") +
			"\nrefresh the snapshot, update engine/dnssecutil/policy.go and the engine/test/dnssec tables, then run make test")
	}
	fmt.Printf("registry-check: the snapshots in %s match IANA\n", opts.snapshots)
	return nil
}

// read takes a URL or a path, so the check runs against a stored copy.
func read(source string) ([]byte, error) {
	if !strings.HasPrefix(source, "http://") && !strings.HasPrefix(source, "https://") {
		return os.ReadFile(source)
	}
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: %s", source, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// compare reports the rows, keyed by number, that differ between snapshot and current.
func compare(name string, snapshot, current []byte) ([]string, error) {
	old, err := rows(snapshot)
	if err != nil {
		return nil, fmt.Errorf("the %s snapshot: %w", name, err)
	}
	now, err := rows(current)
	if err != nil {
		return nil, fmt.Errorf("the %s registry: %w", name, err)
	}
	var problems []string
	for _, key := range keys(old, now) {
		o, inOld := old[key]
		n, inNow := now[key]
		switch {
		case !inOld:
			problems = append(problems, fmt.Sprintf("%s %s: IANA added %q", name, key, n))
		case !inNow:
			problems = append(problems, fmt.Sprintf("%s %s: IANA removed %q", name, key, o))
		case !slices.Equal(o, n):
			problems = append(problems, fmt.Sprintf("%s %s: IANA has %q, the snapshot %q", name, key, n, o))
		}
	}
	return problems, nil
}

// rows parses a registry CSV into its rows keyed by the first column, header included.
func rows(data []byte) (map[string][]string, error) {
	records, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, errors.New("no rows")
	}
	out := make(map[string][]string, len(records))
	for _, r := range records {
		out[r[0]] = r
	}
	return out, nil
}

// keys returns the keys of both maps, sorted.
func keys(a, b map[string][]string) []string {
	var out []string
	for k := range a {
		out = append(out, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
