// Package ianatest reads snapshots of the IANA DNSSEC algorithm and DS digest registries.
package ianatest

import (
	_ "embed"
	"encoding/csv"
	"strconv"
	"strings"
	"testing"
)

// algorithmsCSV is dns-sec-alg-numbers-1.csv, updated 2026-12-03.
//
//go:embed dns-sec-alg-numbers.csv
var algorithmsCSV []byte

// digestsCSV is ds-rr-types-1.csv, updated 2026-01-13.
//
//go:embed ds-rr-types.csv
var digestsCSV []byte

// Algorithm is one row of the algorithm registry, over the numbers First to Last.
type Algorithm struct {
	First, Last uint8
	Description string
	Mnemonic    string
	ZoneSigning string
	Signing     string
	Validation  string
}

// Digest is one row of the DS digest registry, over the values First to Last.
type Digest struct {
	First, Last uint8
	Description string
	Delegation  string
	Validation  string
}

// Algorithms returns the algorithm registry rows.
func Algorithms(t testing.TB) []Algorithm {
	t.Helper()
	var out []Algorithm
	var spans [][2]uint8
	for _, r := range records(t, algorithmsCSV, 10) {
		first, last := span(t, r[0])
		spans = append(spans, [2]uint8{first, last})
		out = append(out, Algorithm{first, last, r[1], r[2], r[3], r[5], r[6]})
	}
	covers(t, spans)
	return out
}

// Digests returns the DS digest registry rows.
func Digests(t testing.TB) []Digest {
	t.Helper()
	var out []Digest
	var spans [][2]uint8
	for _, r := range records(t, digestsCSV, 7) {
		first, last := span(t, r[0])
		spans = append(spans, [2]uint8{first, last})
		out = append(out, Digest{first, last, r[1], r[2], r[3]})
	}
	covers(t, spans)
	return out
}

// covers fails unless the spans list every value from 0 to 255 once, in order.
func covers(t testing.TB, spans [][2]uint8) {
	t.Helper()
	next := 0
	for _, s := range spans {
		if int(s[0]) != next || s[1] < s[0] {
			t.Fatalf("registry span %d-%d, want one starting at %d", s[0], s[1], next)
		}
		next = int(s[1]) + 1
	}
	if next != 256 {
		t.Fatalf("registry spans end at %d, want 255", next-1)
	}
}

// records parses a registry CSV and drops its header row.
func records(t testing.TB, data []byte, columns int) [][]string {
	t.Helper()
	rows, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
	if err != nil {
		t.Fatalf("parse registry snapshot: %v", err)
	}
	if len(rows) < 2 {
		t.Fatalf("registry snapshot has %d rows", len(rows))
	}
	for _, r := range rows {
		if len(r) != columns {
			t.Fatalf("registry row %q has %d columns, want %d", r, len(r), columns)
		}
	}
	return rows[1:]
}

// span reads "19" or "20-22".
func span(t testing.TB, field string) (uint8, uint8) {
	t.Helper()
	lo, hi, found := strings.Cut(field, "-")
	first, err := strconv.ParseUint(lo, 10, 8)
	if err != nil {
		t.Fatalf("registry number %q: %v", field, err)
	}
	if !found {
		return uint8(first), uint8(first)
	}
	last, err := strconv.ParseUint(hi, 10, 8)
	if err != nil {
		t.Fatalf("registry number %q: %v", field, err)
	}
	return uint8(first), uint8(last)
}
