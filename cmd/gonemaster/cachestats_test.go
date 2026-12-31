package main

import (
	"strings"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/nameserver"
)

func TestRestoredCacheSummary(t *testing.T) {
	got := restoredCacheSummary(nameserver.CacheMetrics{Hits: 3, Misses: 5})
	want := "packet cache: 3 hits, 5 misses"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPrintCacheMisses(t *testing.T) {
	var out strings.Builder
	printCacheMisses(&out, nil)
	if out.String() != "" {
		t.Fatalf("no misses printed %q", out.String())
	}
	printCacheMisses(&out, []string{"ns1.example/192.0.2.1 NAME=a\x1b[31m"})
	want := "1 queries have no answer in the cache file and read as no response:\n  ns1.example/192.0.2.1 NAME=a\\x1b[31m\n"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}
