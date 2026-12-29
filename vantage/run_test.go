package vantage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/dnssecchain"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

type engineFunc = func(engine.RunRequest) ([]engine.LogEntry, error)

var bothSources = Sources{IPv4: "198.51.100.7", IPv6: "2001:db8:7::7"}

// testOptions are the options of a node with both families, no blocklist and no log.
func testOptions(t *testing.T, run engineFunc) Options {
	t.Helper()
	return Options{
		Sources:     bothSources,
		BadkeysPath: t.TempDir(),
		Logger:      slog.New(slog.DiscardHandler),
		Engine:      run,
	}
}

// mustRun runs the payload and requires a report.
func mustRun(t *testing.T, p Payload, opts Options) Report {
	t.Helper()
	report, err := Run(t.Context(), p, opts)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// captureRequest runs the payload and returns the request the engine received.
func captureRequest(t *testing.T, p Payload, opts Options) engine.RunRequest {
	t.Helper()
	var requests []engine.RunRequest
	opts.Engine = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		requests = append(requests, req)
		return nil, nil
	}
	mustRun(t, p, opts)
	if len(requests) != 1 {
		t.Fatalf("engine calls = %d, want 1", len(requests))
	}
	return requests[0]
}

func tags(entries []engine.LogEntry) []string {
	out := []string{}
	for _, entry := range entries {
		out = append(out, entry.Tag)
	}
	return out
}

func TestRequestNodeSettings(t *testing.T) {
	payload := parseFile(t, noProfilePayload)
	payload.StoredLevel = "DEBUG2"
	payload.Profile = json.RawMessage(`{
		"resolver": {"source4": "203.0.113.1", "source6": "2001:db8:bad::1"},
		"badkeys": {"path": "/payload"}
	}`)
	for _, tt := range []struct {
		name             string
		source4, source6 string
	}{
		{name: "configured sources", source4: "198.51.100.7", source6: "2001:db8:7::7"},
		{name: "sources chosen by the host"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := testOptions(t, nil)
			opts.SourceAddr4, opts.SourceAddr6 = tt.source4, tt.source6
			req := captureRequest(t, payload, opts)
			effective, err := engine.EffectiveProfile(req)
			if err != nil {
				t.Fatal(err)
			}
			if got := effective.Resolver.Source4; got != tt.source4 {
				t.Errorf("source4 = %q, want %q", got, tt.source4)
			}
			if got := effective.Resolver.Source6; got != tt.source6 {
				t.Errorf("source6 = %q, want %q", got, tt.source6)
			}
			if got := effective.Badkeys.Path; got != opts.BadkeysPath {
				t.Errorf("badkeys path = %q, want %q", got, opts.BadkeysPath)
			}
			if req.MinLevel != "DEBUG2" || req.CaptureMinLevel != "DEBUG" {
				t.Errorf("levels = %s, %s, want DEBUG2, DEBUG", req.MinLevel, req.CaptureMinLevel)
			}
		})
	}
}

func TestRequestFamilies(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		sources Sources
		want    Sources
	}{
		{name: "both", profile: `{"net": {"ipv4": true, "ipv6": true}}`, sources: bothSources, want: bothSources},
		{name: "payload without IPv4", profile: `{"net": {"ipv4": false}}`, sources: bothSources, want: Sources{IPv6: bothSources.IPv6}},
		{name: "payload without IPv6", profile: `{"net": {"ipv6": false}}`, sources: bothSources, want: Sources{IPv4: bothSources.IPv4}},
		{name: "node without IPv4", profile: `{}`, sources: Sources{IPv6: bothSources.IPv6}, want: Sources{IPv6: bothSources.IPv6}},
		{name: "node without IPv6", profile: `{}`, sources: Sources{IPv4: bothSources.IPv4}, want: Sources{IPv4: bothSources.IPv4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := parseFile(t, noProfilePayload)
			payload.Profile = json.RawMessage(tt.profile)
			var req engine.RunRequest
			opts := testOptions(t, func(r engine.RunRequest) ([]engine.LogEntry, error) {
				req = r
				return nil, nil
			})
			opts.Sources = tt.sources
			report := mustRun(t, payload, opts)
			if report.Sources != tt.want {
				t.Errorf("sources = %v, want %v", report.Sources, tt.want)
			}
			if req.IPv4 == nil || *req.IPv4 != (tt.want.IPv4 != "") {
				t.Errorf("IPv4 = %v, want %t", req.IPv4, tt.want.IPv4 != "")
			}
			if req.IPv6 == nil || *req.IPv6 != (tt.want.IPv6 != "") {
				t.Errorf("IPv6 = %v, want %t", req.IPv6, tt.want.IPv6 != "")
			}
		})
	}
}

func TestRequestNonGlobalTargets(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		option  bool
		want    bool
	}{
		{name: "payload and option", profile: `{"net": {"allow_non_global_targets": true}}`, option: true, want: true},
		{name: "payload only", profile: `{"net": {"allow_non_global_targets": true}}`},
		{name: "option only", profile: `{"net": {"allow_non_global_targets": false}}`, option: true},
		{name: "option without a profile", option: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := parseFile(t, noProfilePayload)
			payload.Profile = json.RawMessage(tt.profile)
			opts := testOptions(t, nil)
			opts.AllowNonGlobalTargets = tt.option
			req := captureRequest(t, payload, opts)
			if req.AllowNonGlobalTargets == nil || *req.AllowNonGlobalTargets != tt.want {
				t.Fatalf("allow non-global targets = %v, want %t", req.AllowNonGlobalTargets, tt.want)
			}
		})
	}
}

func TestRequestUndelegated(t *testing.T) {
	req := captureRequest(t, parseFile(t, undelegatedPayload), testOptions(t, nil))
	if req.Domain != "example.com" {
		t.Errorf("domain = %q, want example.com", req.Domain)
	}
	if len(req.UndelegatedNameservers) != 2 || req.UndelegatedNameservers[0].IP != "192.0.2.53" {
		t.Errorf("nameservers = %v, want two rows, the first with 192.0.2.53", req.UndelegatedNameservers)
	}
	if len(req.UndelegatedDSInfo) != 1 || req.UndelegatedDSInfo[0].KeyTag != 12345 {
		t.Errorf("ds = %v, want one row with key tag 12345", req.UndelegatedDSInfo)
	}
}

func TestRequestDefaultProfile(t *testing.T) {
	defaults, err := profile.Default()
	if err != nil {
		t.Fatal(err)
	}
	want, err := defaults.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, sent := range []string{"", "null"} {
		t.Run(sent, func(t *testing.T) {
			payload := parseFile(t, noProfilePayload)
			payload.Profile = json.RawMessage(sent)
			if got := captureRequest(t, payload, testOptions(t, nil)).ProfileData; got != want {
				t.Fatalf("profile = %s, want the default profile", got)
			}
		})
	}
}

func TestRequestUnknownProfileProperty(t *testing.T) {
	payload := parseFile(t, noProfilePayload)
	payload.Profile = json.RawMessage(`{"net": {"future": 1}, "resolver": {"defaults": {"timeout": 7}}}`)
	var log bytes.Buffer
	opts := testOptions(t, nil)
	opts.Logger = slog.New(slog.NewTextHandler(&log, nil))
	effective, err := engine.EffectiveProfile(captureRequest(t, payload, opts))
	if err != nil {
		t.Fatal(err)
	}
	if got := effective.Resolver.Defaults.Timeout; got != 7 {
		t.Errorf("timeout = %d, want 7", got)
	}
	if got := log.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "net.future") {
		t.Errorf("log = %q, want a warning with net.future", got)
	}
}

func TestRunProfileNotUsable(t *testing.T) {
	payload := parseFile(t, noProfilePayload)
	payload.Profile = json.RawMessage(`"default"`)
	_, err := Run(t.Context(), payload, testOptions(t, func(engine.RunRequest) ([]engine.LogEntry, error) {
		t.Error("the engine ran")
		return nil, nil
	}))
	if err == nil || !strings.HasPrefix(err.Error(), "payload: load json profile") {
		t.Fatalf("error = %v, want a profile error", err)
	}
}

func TestRunTests(t *testing.T) {
	payload := parseFile(t, threeTestsPayload)
	tests := []struct {
		name       string
		failAt     string
		wantCalls  []string
		wantStatus string
	}{
		{name: "all", wantCalls: []string{"basic01", "nameserver16", "dnssec07"}, wantStatus: StatusDone},
		{name: "error in the second", failAt: "nameserver16", wantCalls: []string{"basic01", "nameserver16"}, wantStatus: StatusFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests []engine.RunRequest
			report := mustRun(t, payload, testOptions(t, func(req engine.RunRequest) ([]engine.LogEntry, error) {
				requests = append(requests, req)
				if len(req.Testcases) != 1 {
					t.Fatalf("testcases = %v, want one", req.Testcases)
				}
				entries := []engine.LogEntry{{Tag: req.Testcases[0]}}
				if req.Testcases[0] == tt.failAt {
					return entries, errors.New("refused")
				}
				return entries, nil
			}))
			if got := tags(report.Entries); !slices.Equal(got, tt.wantCalls) {
				t.Errorf("entries = %v, want %v", got, tt.wantCalls)
			}
			if report.Status != tt.wantStatus {
				t.Errorf("status = %s, want %s", report.Status, tt.wantStatus)
			}
			if len(requests) != len(tt.wantCalls) {
				t.Fatalf("engine calls = %d, want %d", len(requests), len(tt.wantCalls))
			}
			for i, req := range requests {
				if req.NameserverCache == nil || req.NameserverCache != requests[0].NameserverCache {
					t.Errorf("call %d has another cache store", i)
				}
			}
		})
	}
}

func TestRunCachePerAssignment(t *testing.T) {
	payload := parseFile(t, noProfilePayload)
	opts := testOptions(t, nil)
	if captureRequest(t, payload, opts).NameserverCache == captureRequest(t, payload, opts).NameserverCache {
		t.Fatal("two assignments have the same cache store")
	}
}

func TestRunFailed(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want ReportError
	}{
		{name: "error", err: errors.New("refused"), want: ReportError{Code: "engine_error", Message: "refused"}},
		{
			name: "panic",
			err:  &engine.PanicError{Value: "index out of range", Stack: []byte("goroutine 1")},
			want: ReportError{Code: "engine_panic", Message: "index out of range"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := mustRun(t, parseFile(t, noProfilePayload), testOptions(t, func(engine.RunRequest) ([]engine.LogEntry, error) {
				return nil, tt.err
			}))
			if report.Status != "failed" {
				t.Errorf("status = %s, want failed", report.Status)
			}
			if report.Error == nil || *report.Error != tt.want {
				t.Errorf("error = %v, want %v", report.Error, tt.want)
			}
		})
	}
}

func TestRunStopped(t *testing.T) {
	// The engine can return with or without an error after its context has ended.
	for _, engineErr := range []error{nil, errors.New("query failed")} {
		for _, tt := range []struct {
			name   string
			cancel bool
			want   error
		}{
			{name: "timeout", want: context.DeadlineExceeded},
			{name: "cancelled", cancel: true, want: context.Canceled},
		} {
			t.Run(tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					start := time.Now()
					_, err := Run(ctx, parseFile(t, noProfilePayload), testOptions(t, func(req engine.RunRequest) ([]engine.LogEntry, error) {
						if tt.cancel {
							cancel()
						}
						<-req.Context.Done()
						return []engine.LogEntry{{Tag: "PARTIAL"}}, engineErr
					}))
					if !errors.Is(err, tt.want) {
						t.Fatalf("error = %v, want %v", err, tt.want)
					}
					if elapsed := time.Since(start); !tt.cancel && elapsed != 280*time.Second {
						t.Fatalf("stopped after %s, want 280s", elapsed)
					}
				})
			})
		}
	}
}

func TestRunDNSSECChain(t *testing.T) {
	parentEvidence := &dnssecchain.Summary{Zone: "parent", Parent: dnssecchain.Parent{ServersQueried: []string{"192.0.2.1"}}}
	childEvidence := &dnssecchain.Summary{Zone: "child", Child: dnssecchain.Child{ServersQueried: []string{"192.0.2.2"}}}
	summaries := map[string]*dnssecchain.Summary{"basic01": childEvidence, "nameserver16": parentEvidence, "dnssec07": childEvidence}
	run := func(req engine.RunRequest) ([]engine.LogEntry, error) {
		if req.DNSSECChainSink != nil {
			req.DNSSECChainSink(summaries[req.Testcases[0]])
		}
		return nil, nil
	}
	payload := parseFile(t, threeTestsPayload)
	if got := mustRun(t, payload, testOptions(t, run)).DNSSECChain; got != nil {
		t.Errorf("chain = %v without want, want none", got)
	}
	payload.Want = []string{"future", "dnssec_chain"}
	if got := mustRun(t, payload, testOptions(t, run)).DNSSECChain; got != parentEvidence {
		t.Errorf("chain = %v, want the summary with parent evidence", got)
	}
}

func TestRunReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		opts := testOptions(t, func(req engine.RunRequest) ([]engine.LogEntry, error) {
			for _, address := range []string{"192.0.2.53", "2001:db8::53", "192.0.2.54"} {
				if err := req.LogCallback(externalQuery(t, address)); err != nil {
					t.Error(err)
				}
			}
			req.NameserverCache.RecordQueryTime("ns1.example.net/192.0.2.53", 10*time.Millisecond)
			time.Sleep(1500 * time.Millisecond) // Fake clock.
			return nil, nil
		})
		writeFile(t, filepath.Join(opts.BadkeysPath, "blocklist.dat"), "")
		writeFile(t, filepath.Join(opts.BadkeysPath, "badkeysdata.json"), `{"blocklist_sha256": "5d0c1b0e"}`)

		report := mustRun(t, parseFile(t, noProfilePayload), opts)
		text, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"protocol":1,"assignment":"p4Vn8TzH3cWe","status":"done","engine_version":"` + engine.Version +
			`","output_revision":` + strconv.Itoa(engine.OutputRevision) + `,"started_at":"` + started.UTC().Format(time.RFC3339Nano) +
			`","duration_ms":1500,"entries":[],` +
			`"query_stats":{"queries_ipv4":2,"queries_ipv6":1,"cache_hits":0,"cache_misses":0},` +
			`"nameserver_timings":[{"address":"192.0.2.53","count":1,"min_ms":10,"max_ms":10,"median_ms":10,"avg_ms":10,` +
			`"stddev_ms":0,"timeout_count":0,"refused_count":0}],` +
			`"sources":{"ipv4":"198.51.100.7","ipv6":"2001:db8:7::7"},"badkeys_dataset":"5d0c1b0e"}`
		if got := string(text); got != want {
			t.Fatalf("report = %s, want %s", got, want)
		}
	})
}

// An unknown id in test_cases of the profile is ignored; an unknown id in tests fails the run.
func TestRunUnknownTestcase(t *testing.T) {
	var store *nameserver.CacheStore
	opts := testOptions(t, func(req engine.RunRequest) ([]engine.LogEntry, error) {
		store = req.NameserverCache
		return engine.Run(req)
	})
	// The source address is not on the host, so the engine sends no packet.
	opts.Sources = Sources{IPv4: "192.0.2.1"}
	opts.SourceAddr4 = "192.0.2.1"
	payload := parseFile(t, noProfilePayload)
	payload.StoredLevel = "DEBUG"
	payload.Profile = json.RawMessage(`{"test_cases": ["basic01", "future01"]}`)

	report := mustRun(t, payload, opts)
	if report.Status != StatusDone {
		t.Fatalf("status = %s, error = %v, want done", report.Status, report.Error)
	}
	var started []string
	for _, entry := range report.Entries {
		if entry.Tag == "TEST_CASE_START" {
			started = append(started, entry.Testcase)
		}
	}
	if want := []string{"Basic01"}; !slices.Equal(started, want) {
		t.Errorf("started = %v, want %v", started, want)
	}
	cache := store.QueryMetrics()
	if cache.Misses == 0 || cache.Hits == cache.Misses {
		t.Fatalf("cache metrics = %+v, want misses and another number of hits", cache)
	}
	if got := report.QueryStats; got.CacheHits != int(cache.Hits) || got.CacheMisses != int(cache.Misses) {
		t.Errorf("query stats = %+v, want cache metrics %+v", got, cache)
	}

	payload.Tests = []string{"future01"}
	report = mustRun(t, payload, opts)
	if report.Error == nil || report.Error.Code != ErrorEngine || !strings.Contains(report.Error.Message, "future01") {
		t.Errorf("error = %v, want engine_error with future01", report.Error)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// externalQuery is the entry the engine logs for one query to address.
func externalQuery(t *testing.T, address string) *logger.Entry {
	t.Helper()
	entry, err := logger.NewEntry("EXTERNAL_QUERY", map[string]any{"address": address}, "Unspecified", "System")
	if err != nil {
		t.Fatal(err)
	}
	return entry
}
