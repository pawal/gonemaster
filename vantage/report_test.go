package vantage

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/dnssecchain"
)

// pageExample returns the JSON example in one section of the protocol page.
func pageExample(t *testing.T, heading string) []byte {
	t.Helper()
	page := string(readFile(t, "../docs/vantage/protocol.md"))
	_, section, ok := strings.Cut(page, "\n## "+heading+"\n")
	if !ok {
		t.Fatalf("no section %q", heading)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	_, example, ok := strings.Cut(section, "\n```json\n")
	if !ok {
		t.Fatalf("no JSON example in section %q", heading)
	}
	example, _, ok = strings.Cut(example, "\n```")
	if !ok {
		t.Fatalf("no end of the JSON example in section %q", heading)
	}
	return []byte(example)
}

func TestReportRoundTrip(t *testing.T) {
	requireRoundTrip(t, pageExample(t, "Report"), &Report{})
}

func TestExampleReportRoundTrip(t *testing.T) {
	requireRoundTrip(t, readFile(t, "../docs/vantage/example-report.json"), &Report{})
}

func TestReportOptionalFields(t *testing.T) {
	required := []string{
		"assignment", "badkeys_dataset", "duration_ms", "engine_version", "entries", "nameserver_timings",
		"output_revision", "protocol", "query_stats", "sources", "started_at", "status",
	}
	tests := []struct {
		name        string
		report      Report
		extra       []string
		wantSources []string
	}{
		{name: "none"},
		{name: "error", report: Report{Error: &ReportError{Code: ErrorEngine, Message: "refused"}}, extra: []string{"error"}},
		{name: "DNSSEC chain", report: Report{DNSSECChain: &dnssecchain.Summary{}}, extra: []string{"dnssec_chain"}},
		{name: "IPv4 source", report: Report{Sources: Sources{IPv4: "198.51.100.7"}}, wantSources: []string{"ipv4"}},
		{name: "IPv6 source", report: Report{Sources: Sources{IPv6: "2001:db8:7::7"}}, wantSources: []string{"ipv6"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, err := json.Marshal(tt.report)
			if err != nil {
				t.Fatal(err)
			}
			object := decodeObject(t, text)
			want := slices.Sorted(slices.Values(append(slices.Clone(required), tt.extra...)))
			if got := slices.Sorted(maps.Keys(object)); !slices.Equal(got, want) {
				t.Errorf("fields = %v, want %v", got, want)
			}
			sources, ok := object["sources"].(map[string]any)
			if !ok {
				t.Fatalf("sources = %v, want an object", object["sources"])
			}
			if got := slices.Sorted(maps.Keys(sources)); !slices.Equal(got, tt.wantSources) {
				t.Errorf("sources = %v, want %v", got, tt.wantSources)
			}
		})
	}
}

func TestReportErrorFields(t *testing.T) {
	text, err := json.Marshal(ReportError{Code: ErrorEnginePanic, Message: "index out of range"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(text), `{"code":"engine_panic","message":"index out of range"}`; got != want {
		t.Fatalf("error = %s, want %s", got, want)
	}
}
