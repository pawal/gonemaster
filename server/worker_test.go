package server

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/badkeys"
	"codeberg.org/pawal/gonemaster/engine/logargs"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

func TestProgressUpdatesForMultipleTests(t *testing.T) {
	srv := newTestServer(t)
	spy := newProgressSpy()
	srv.store = spy

	srv.engineRunner = func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return nil, nil
	}

	job := Job{
		ID:        "job-progress",
		Domain:    "example.com",
		Tests:     []string{"t1", "t2", "t3"},
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
		Progress:  0,
	}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	if err := srv.runJob(job.ID); err != nil {
		t.Fatalf("run job: %v", err)
	}

	progresses := spy.Progresses()
	seen := map[int]bool{}
	for _, value := range progresses {
		seen[value] = true
	}
	if !seen[33] || !seen[67] || !seen[100] {
		t.Fatalf("expected progress updates including 33, 67, 100, got %v", progresses)
	}
}

func TestUpdateJobProgressCoalescesSmallIncrements(t *testing.T) {
	srv := newTestServer(t)
	spy := newProgressSpy()
	srv.store = spy
	srv.progressWriteMinStep = 10
	srv.progressWriteMinInterval = time.Hour

	job := Job{
		ID:        "job-progress-coalesce",
		Domain:    "example.com",
		Status:    JobRunning,
		CreatedAt: time.Now().UTC(),
		Progress:  0,
	}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	srv.initProgressWriteState(job.ID, 0, time.Now().UTC())
	defer srv.clearProgressWriteState(job.ID)

	for progress := 1; progress < 10; progress++ {
		srv.updateJobProgress(job.ID, progress)
	}
	if got := spy.Progresses(); len(got) != 0 {
		t.Fatalf("expected no persisted progress before threshold, got %v", got)
	}

	srv.updateJobProgress(job.ID, 10)
	progresses := spy.Progresses()
	if len(progresses) != 1 || progresses[0] != 10 {
		t.Fatalf("expected one persisted progress update [10], got %v", progresses)
	}
}

func TestUpdateJobProgressAlwaysPersistsTerminal100(t *testing.T) {
	srv := newTestServer(t)
	spy := newProgressSpy()
	srv.store = spy
	srv.progressWriteMinStep = 200
	srv.progressWriteMinInterval = time.Hour

	job := Job{
		ID:        "job-progress-terminal",
		Domain:    "example.com",
		Status:    JobRunning,
		CreatedAt: time.Now().UTC(),
		Progress:  0,
	}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	srv.initProgressWriteState(job.ID, 0, time.Now().UTC())
	defer srv.clearProgressWriteState(job.ID)

	srv.updateJobProgress(job.ID, 99)
	if got := spy.Progresses(); len(got) != 0 {
		t.Fatalf("expected no persisted progress before terminal update, got %v", got)
	}

	srv.updateJobProgress(job.ID, 100)
	progresses := spy.Progresses()
	if len(progresses) != 1 || progresses[0] != 100 {
		t.Fatalf("expected terminal progress update [100], got %v", progresses)
	}
	jobAfter, ok := srv.store.Get(job.ID)
	if !ok {
		t.Fatalf("expected stored job")
	}
	if jobAfter.Progress != 100 {
		t.Fatalf("expected stored progress 100, got %d", jobAfter.Progress)
	}
}

// twoRuns starts two concurrent runEngineForJob calls against a server capped
// at maxConcurrent, with the engine stub parked until release is called. Both
// TestRunEngineForJobParallel and TestRunEngineForJobLimiter run it inside a
// synctest bubble, so synctest.Wait settles the runs instead of a timeout.
type twoRuns struct {
	started chan struct{}
	errs    chan error
	release func()
}

func startTwoRuns(t *testing.T, maxConcurrent int) *twoRuns {
	t.Helper()
	srv := newTestServer(t, withConfig(func(c *Config) { c.MaxConcurrentJobs = maxConcurrent }))

	release := make(chan struct{})
	r := &twoRuns{
		started: make(chan struct{}, 2),
		errs:    make(chan error, 2),
		release: sync.OnceFunc(func() { close(release) }),
	}
	srv.engineRunner = func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		r.started <- struct{}{}
		<-release
		return nil, nil
	}
	for _, job := range []Job{
		{ID: "job-run-1", Domain: "example.com", Tests: []string{"basic01"}},
		{ID: "job-run-2", Domain: "example.net", Tests: []string{"basic01"}},
	} {
		go func() {
			_, err := srv.runEngineForJob(job, context.Background())
			r.errs <- err
		}()
	}
	return r
}

// finish unparks both runs and asserts neither returned an error.
func (r *twoRuns) finish(t *testing.T) {
	t.Helper()
	r.release()
	for i := range 2 {
		if err := <-r.errs; err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
}

func TestRunEngineForJobParallel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startTwoRuns(t, 0)
		synctest.Wait()
		if got := len(r.started); got != 2 {
			t.Fatalf("started = %d, want both runs to start in parallel", got)
		}
		r.finish(t)
	})
}

func TestRunEngineForJobLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startTwoRuns(t, 1)
		// Once everything is durably blocked, exactly one run has entered the
		// engine; the other is still waiting on the limiter token.
		synctest.Wait()
		if got := len(r.started); got != 1 {
			t.Fatalf("started = %d, want 1: the limiter must block the second run", got)
		}
		r.finish(t)
	})
}

func TestRunEngineForJobPassesUndelegatedInputs(t *testing.T) {
	srv := newTestServer(t)

	var captured engine.RunRequest
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		captured = req
		return nil, nil
	}

	job := Job{
		ID:        "job-undel",
		Domain:    "example.com",
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
		UndelegatedNS: []engine.UndelegatedNameserver{
			{Name: "ns1.example.com", IP: "192.0.2.1"},
			{Name: "ns1.example.com", IP: "2001:db8::1"},
		},
		UndelegatedDS: []engine.UndelegatedDSInfo{
			{KeyTag: 12345, Algorithm: 13, DigestType: 2, Digest: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		},
	}

	_, err := srv.runEngineForJob(job, context.Background())
	if err != nil {
		t.Fatalf("runEngineForJob: %v", err)
	}
	if len(captured.UndelegatedNameservers) != 2 {
		t.Fatalf("expected 2 undelegated nameservers, got %d", len(captured.UndelegatedNameservers))
	}
	if captured.UndelegatedNameservers[0].Name != "ns1.example.com" || captured.UndelegatedNameservers[0].IP != "192.0.2.1" {
		t.Fatalf("unexpected first nameserver: %+v", captured.UndelegatedNameservers[0])
	}
	if captured.UndelegatedNameservers[1].Name != "ns1.example.com" || captured.UndelegatedNameservers[1].IP != "2001:db8::1" {
		t.Fatalf("unexpected second nameserver: %+v", captured.UndelegatedNameservers[1])
	}
	if len(captured.UndelegatedDSInfo) != 1 {
		t.Fatalf("expected 1 undelegated DS record, got %d", len(captured.UndelegatedDSInfo))
	}
	if captured.UndelegatedDSInfo[0].KeyTag != 12345 {
		t.Fatalf("unexpected DS key tag: %d", captured.UndelegatedDSInfo[0].KeyTag)
	}
}

func TestRunEngineForJobSharesBadkeysLoader(t *testing.T) {
	srv := newTestServer(t)
	var loaders []*badkeys.Loader
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		loaders = append(loaders, req.Badkeys)
		return nil, nil
	}
	for _, id := range []string{"job-bk-1", "job-bk-2"} {
		if _, err := srv.runEngineForJob(Job{ID: id, Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()}, t.Context()); err != nil {
			t.Fatalf("runEngineForJob: %v", err)
		}
	}
	if len(loaders) != 2 || loaders[0] == nil || loaders[0] != loaders[1] || loaders[0] != srv.badkeys {
		t.Errorf("loaders = %v, want the server's loader twice", loaders)
	}
}

func TestRunEngineForJobPassesSourceAddrOverrides(t *testing.T) {
	source4 := "192.0.2.70"
	source6 := "2001:db8::70"
	srv := newTestServer(t, withConfig(func(c *Config) {
		c.SourceAddr4 = &source4
		c.SourceAddr6 = &source6
	}))

	var captured engine.RunRequest
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		captured = req
		return nil, nil
	}

	job := Job{
		ID:        "job-sourceaddr",
		Domain:    "example.com",
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
	}

	_, err := srv.runEngineForJob(job, context.Background())
	if err != nil {
		t.Fatalf("runEngineForJob: %v", err)
	}
	if captured.SourceAddr4 == nil || *captured.SourceAddr4 != source4 {
		t.Fatalf("expected SourceAddr4 %q, got %#v", source4, captured.SourceAddr4)
	}
	if captured.SourceAddr6 == nil || *captured.SourceAddr6 != source6 {
		t.Fatalf("expected SourceAddr6 %q, got %#v", source6, captured.SourceAddr6)
	}
}

func TestRunEngineForJobPassesIPDisableFlags(t *testing.T) {
	srv := newTestServer(t)

	var captured engine.RunRequest
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		captured = req
		return nil, nil
	}

	job := Job{
		ID:           "job-ipv6-disabled",
		Domain:       "example.com",
		Status:       JobQueued,
		CreatedAt:    time.Now().UTC(),
		IPv6Disabled: true,
	}

	_, err := srv.runEngineForJob(job, context.Background())
	if err != nil {
		t.Fatalf("runEngineForJob: %v", err)
	}
	if captured.IPv6 == nil {
		t.Fatal("expected captured.IPv6 pointer to be set")
	}
	if *captured.IPv6 {
		t.Fatalf("expected captured.IPv6 == false, got true")
	}
	if captured.IPv4 != nil {
		t.Fatalf("expected captured.IPv4 to stay nil, got %#v", captured.IPv4)
	}

	// IPv4-only path.
	job2 := Job{
		ID:           "job-ipv4-disabled",
		Domain:       "example.com",
		Status:       JobQueued,
		CreatedAt:    time.Now().UTC(),
		IPv4Disabled: true,
	}
	_, err = srv.runEngineForJob(job2, context.Background())
	if err != nil {
		t.Fatalf("runEngineForJob: %v", err)
	}
	if captured.IPv4 == nil || *captured.IPv4 {
		t.Fatalf("expected captured.IPv4 == false, got %#v", captured.IPv4)
	}
}

func TestDNSQueryCounterCallback(t *testing.T) {
	counter := &dnsQueryCounter{}
	entries := []*logger.Entry{
		{Tag: "EXTERNAL_QUERY", Args: map[string]any{logargs.KeyAddress: "192.0.2.10"}},
		{Tag: "external_query", Args: map[string]any{logargs.KeyAddress: "2001:db8::10"}},
		{Tag: "EXTERNAL_QUERY", Args: map[string]any{logargs.KeyAddress: "not-an-ip"}},
		{Tag: "EXTERNAL_RESPONSE", Args: map[string]any{logargs.KeyAddress: "198.51.100.20"}},
	}
	for _, entry := range entries {
		if err := counter.Callback(entry); err != nil {
			t.Fatalf("callback error: %v", err)
		}
	}
	ipv4, ipv6 := counter.Totals()
	if ipv4 != 1 {
		t.Fatalf("ipv4 = %d, want 1", ipv4)
	}
	if ipv6 != 1 {
		t.Fatalf("ipv6 = %d, want 1", ipv6)
	}
}

func TestRunEngineForJobPassesCacheStore(t *testing.T) {
	srv := newTestServer(t)

	var captured engine.RunRequest
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		captured = req
		return nil, nil
	}

	job := Job{
		ID:        "job-cache",
		Domain:    "example.com",
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
	}

	art, err := srv.runEngineForJob(job, context.Background())
	stats := art.stats
	if err != nil {
		t.Fatalf("runEngineForJob: %v", err)
	}
	if captured.NameserverCache == nil {
		t.Fatalf("expected NameserverCache to be set on RunRequest")
	}
	// With a stub engine that does no real queries, cache stats should be zero.
	if stats.cacheHits != 0 || stats.cacheMisses != 0 || stats.cacheEvictions != 0 {
		t.Fatalf("expected zero cache stats from stub engine, got hits=%d misses=%d evictions=%d",
			stats.cacheHits, stats.cacheMisses, stats.cacheEvictions)
	}
}

func TestRunEngineForJobHotCacheReportsWarmQueryMetrics(t *testing.T) {
	srv := newTestServer(t, withConfig(func(c *Config) { c.CrossJobHotCache = true }))

	var networkCalls atomic.Int32
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		ns, err := nameserver.NewWithCache(req.NameserverCache, "ns.example", "192.0.2.60", nil)
		if err != nil {
			return nil, err
		}
		ns.SetQueryHook(func(_ context.Context, _ string, _ string, _ string, _ *nameserver.QueryOptions) (packet.Packet, error) {
			networkCalls.Add(1)
			msg := new(dns.Msg)
			msg.Rcode = dns.RcodeSuccess
			msg.Answer = []dns.RR{
				&dns.A{
					Hdr: dns.Header{
						Name:  "warm.example.",
						Class: dns.ClassINET,
						TTL:   60,
					},
					A: rdata.A{Addr: netip.MustParseAddr("192.0.2.60")},
				},
			}
			return packet.Packet{Msg: msg}, nil
		})
		_, err = ns.QueryWithOptions(req.Context, "warm.example", "A", nil)
		return nil, err
	}

	jobA := Job{ID: "job-hot-a", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()}
	artA, err := srv.runEngineForJob(jobA, context.Background())
	statsA := artA.stats
	if err != nil {
		t.Fatalf("first runEngineForJob: %v", err)
	}
	if statsA.cacheHits != 0 || statsA.cacheMisses != 1 {
		t.Fatalf("first run cache stats = hits=%d misses=%d, want hits=0 misses=1", statsA.cacheHits, statsA.cacheMisses)
	}

	jobB := Job{ID: "job-hot-b", Domain: "example.net", Status: JobQueued, CreatedAt: time.Now().UTC()}
	artB, err := srv.runEngineForJob(jobB, context.Background())
	statsB := artB.stats
	if err != nil {
		t.Fatalf("second runEngineForJob: %v", err)
	}
	if statsB.cacheHits != 1 || statsB.cacheMisses != 0 {
		t.Fatalf("second run cache stats = hits=%d misses=%d, want hits=1 misses=0", statsB.cacheHits, statsB.cacheMisses)
	}
	if got := networkCalls.Load(); got != 1 {
		t.Fatalf("network calls = %d, want 1", got)
	}
}

func TestRunJobSnapshotsEffectiveProfile(t *testing.T) {
	srv := newTestServer(t)

	stored, err := srv.store.CreateProfile(StoredProfile{
		Name:   "strict",
		Config: `{"net":{"ipv4":false},"resolver":{"defaults":{"timeout":5}}}`,
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	srv.engineRunner = func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return nil, nil
	}

	job := Job{
		ID:        "job-effective-profile",
		Domain:    "example.com",
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
		ProfileID: &stored.ID,
		Overrides: map[string]any{
			"resolver": map[string]any{
				"defaults": map[string]any{
					"timeout": 7,
				},
			},
		},
	}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	if err := srv.runJob(job.ID); err != nil {
		t.Fatalf("run job: %v", err)
	}

	run, ok := srv.store.GetRun(job.ID)
	if !ok {
		t.Fatal("expected run")
	}
	if run.EffectiveProfile == "" {
		t.Fatal("expected effective_profile snapshot")
	}
	effective, err := profile.FromJSON(run.EffectiveProfile)
	if err != nil {
		t.Fatalf("parse effective profile: %v", err)
	}
	ipv4, err := effective.Get("net.ipv4")
	if err != nil {
		t.Fatalf("get net.ipv4: %v", err)
	}
	if value, ok := ipv4.(bool); !ok || value != false {
		t.Fatalf("expected net.ipv4 false, got %v", ipv4)
	}
	timeout, err := effective.Get("resolver.defaults.timeout")
	if err != nil {
		t.Fatalf("get timeout: %v", err)
	}
	if value, ok := timeout.(int); !ok || value != 7 {
		t.Fatalf("expected timeout 7, got %v", timeout)
	}
}

func TestRunJobPersistsNameserverTimingsForDelegatedNameserversOnly(t *testing.T) {
	srv := newTestServer(t)
	srv.delegationLookup = func(_ context.Context, domain string) DelegationInfo {
		if domain != "example.com" {
			t.Fatalf("unexpected domain %q", domain)
		}
		return DelegationInfo{
			Nameservers: []DelegationNS{
				{NS: "ns1.example.com", IP: "192.0.2.10"},
				{NS: "ns2.example.com", IP: "192.0.2.20"},
			},
		}
	}
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) {
		req.NameserverCache.RecordQueryTime("ns1.example.com/192.0.2.10", 20*time.Millisecond)
		req.NameserverCache.RecordQueryTime("ns1.example.com/192.0.2.10", 40*time.Millisecond)
		req.NameserverCache.RecordQueryTime("ns2.example.com/192.0.2.20", 15*time.Millisecond)
		req.NameserverCache.RecordQueryTime("a.gtld-servers.net/192.5.6.30", 100*time.Millisecond)
		return []engine.LogEntry{{Module: "Nameserver", Testcase: "Nameserver01", Tag: "NO_RESPONSE", Level: "INFO"}}, nil
	}

	job := Job{
		ID:        "job-ns-timings",
		Domain:    "example.com",
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
	}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}

	if err := srv.runJob(job.ID); err != nil {
		t.Fatalf("runJob: %v", err)
	}

	result, ok := srv.store.GetResult(job.ID)
	if !ok {
		t.Fatal("expected result")
	}
	if len(result.NameserverTimings) != 2 {
		t.Fatalf("nameserver timings len = %d, want 2", len(result.NameserverTimings))
	}
	if result.NameserverTimings[0].Nameserver != "ns1.example.com" {
		t.Fatalf("first nameserver = %q, want ns1.example.com", result.NameserverTimings[0].Nameserver)
	}
	if result.NameserverTimings[0].Count != 2 {
		t.Fatalf("first count = %d, want 2", result.NameserverTimings[0].Count)
	}
	if result.NameserverTimings[0].AvgMS != 30 {
		t.Fatalf("first avg_ms = %v, want 30", result.NameserverTimings[0].AvgMS)
	}
	if result.NameserverTimings[1].Nameserver != "ns2.example.com" {
		t.Fatalf("second nameserver = %q, want ns2.example.com", result.NameserverTimings[1].Nameserver)
	}
}

func TestRunEngineForJobClampsNonGlobalGuard(t *testing.T) {
	// An override that enables non-global queries is clamped off unless the
	// instance permits it; the clamp is the typed RunRequest override, so it
	// wins over the merged profile in the effective profile.
	overrides := map[string]any{"net": map[string]any{"allow_non_global_targets": true}}
	makeJob := func() Job {
		return Job{ID: "job-clamp", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC(), Overrides: overrides}
	}

	// Default instance: the guard is enforced and the override is clamped off.
	srv := newTestServer(t)
	var captured engine.RunRequest
	srv.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) { captured = req; return nil, nil }
	artDefault, err := srv.runEngineForJob(makeJob(), context.Background())
	effective := artDefault.effectiveProfile
	if err != nil {
		t.Fatalf("runEngineForJob: %v", err)
	}
	if captured.AllowNonGlobalTargets == nil || *captured.AllowNonGlobalTargets {
		t.Fatalf("expected guard clamped on (false), got %#v", captured.AllowNonGlobalTargets)
	}
	p, err := profile.FromJSON(effective)
	if err != nil {
		t.Fatalf("parse effective profile: %v", err)
	}
	if p.Net.AllowNonGlobalTargets {
		t.Fatal("expected effective net.allow_non_global_targets false (clamped)")
	}

	// Instance permits non-global targets: no clamp, the override is honored.
	srvAllow := newTestServer(t, withPublicAPI(func(c *PublicAPIConfig) { c.AllowNonGlobalTargets = true }))
	var capturedAllow engine.RunRequest
	srvAllow.engineRunner = func(req engine.RunRequest) ([]engine.LogEntry, error) { capturedAllow = req; return nil, nil }
	artAllow, err := srvAllow.runEngineForJob(makeJob(), context.Background())
	effectiveAllow := artAllow.effectiveProfile
	if err != nil {
		t.Fatalf("runEngineForJob (allow): %v", err)
	}
	if capturedAllow.AllowNonGlobalTargets != nil {
		t.Fatalf("expected no clamp when instance permits, got %#v", capturedAllow.AllowNonGlobalTargets)
	}
	pAllow, err := profile.FromJSON(effectiveAllow)
	if err != nil {
		t.Fatalf("parse effective profile (allow): %v", err)
	}
	if !pAllow.Net.AllowNonGlobalTargets {
		t.Fatal("expected effective net.allow_non_global_targets true (override honored)")
	}
}

func TestRunEngineForJobAppliesIPv6Mode(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string
		jobDisables bool
		wantIPv6    string
		wantSkip    bool
	}{
		{name: "auto", mode: IPv6ModeAuto, wantIPv6: "<nil>"},
		{name: "on", mode: IPv6ModeOn, wantIPv6: "<nil>", wantSkip: true},
		{name: "off", mode: IPv6ModeOff, wantIPv6: "false"},
		{name: "auto, job disables IPv6", mode: IPv6ModeAuto, jobDisables: true, wantIPv6: "false"},
		{name: "on, job disables IPv6", mode: IPv6ModeOn, jobDisables: true, wantIPv6: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured engine.RunRequest
			srv := newTestServer(t,
				withConfig(func(c *Config) { c.IPv6Mode = tc.mode }),
				withEngineRunner(func(req engine.RunRequest) ([]engine.LogEntry, error) { captured = req; return nil, nil }))
			job := queuedJob("job-ipv6")
			job.IPv6Disabled = tc.jobDisables
			if _, err := srv.runEngineForJob(job, t.Context()); err != nil {
				t.Fatalf("runEngineForJob: %v", err)
			}
			if got := boolPtrString(captured.IPv6); got != tc.wantIPv6 {
				t.Fatalf("IPv6 = %s, want %s", got, tc.wantIPv6)
			}
			if captured.SkipIPv6Detect != tc.wantSkip {
				t.Fatalf("SkipIPv6Detect = %t, want %t", captured.SkipIPv6Detect, tc.wantSkip)
			}
		})
	}
}

// excludeDNSSEC sets the instance exclusion to the dnssec module.
func excludeDNSSEC(c *Config) { c.Exclude = []string{"dnssec"} }

// effectiveTestcases returns test_cases from the run's stored effective profile.
func effectiveTestcases(t *testing.T, srv *Server, jobID string) []string {
	t.Helper()
	run, ok := srv.store.GetRun(jobID)
	if !ok {
		t.Fatal("expected run")
	}
	effective, err := profile.FromJSON(run.EffectiveProfile)
	if err != nil {
		t.Fatalf("parse effective profile: %v", err)
	}
	out := []string{}
	for _, item := range effective.TestCases {
		name, _ := item.(string)
		out = append(out, name)
	}
	return out
}

func TestRunJobExcludeBeatsStoredProfile(t *testing.T) {
	var got engine.RunRequest
	srv := newTestServer(t, withConfig(excludeDNSSEC), withEngineRunner(func(req engine.RunRequest) ([]engine.LogEntry, error) {
		got = req
		return nil, nil
	}))
	stored, err := srv.store.CreateProfile(StoredProfile{Name: "some", Config: `{"test_cases":["basic01","dnssec10"]}`})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	job := Job{ID: "job-exclude-stored", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC(), ProfileID: &stored.ID}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := srv.runJob(job.ID); err != nil {
		t.Fatalf("run job: %v", err)
	}
	if want := []string{"dnssec"}; !slices.Equal(got.Exclude, want) {
		t.Fatalf("Exclude = %v, want %v", got.Exclude, want)
	}
	if got, want := effectiveTestcases(t, srv, job.ID), []string{"basic01"}; !slices.Equal(got, want) {
		t.Fatalf("effective test_cases = %v, want %v", got, want)
	}
}

func TestRunJobExcludeBeatsOverrides(t *testing.T) {
	srv := newTestServer(t, withConfig(excludeDNSSEC), withEngineRunner(func(engine.RunRequest) ([]engine.LogEntry, error) { return nil, nil }))
	job := Job{
		ID:        "job-exclude-overrides",
		Domain:    "example.com",
		Status:    JobQueued,
		CreatedAt: time.Now().UTC(),
		Overrides: map[string]any{"test_cases": []any{"basic02", "dnssec07", "zone01"}},
	}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := srv.runJob(job.ID); err != nil {
		t.Fatalf("run job: %v", err)
	}
	if got, want := effectiveTestcases(t, srv, job.ID), []string{"basic02", "zone01"}; !slices.Equal(got, want) {
		t.Fatalf("effective test_cases = %v, want %v", got, want)
	}
}

func TestRunJobExcludedTestFails(t *testing.T) {
	srv := newTestServer(t, withConfig(excludeDNSSEC))
	job := Job{ID: "job-excluded-test", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC(), Tests: []string{"dnssec10"}}
	if _, err := srv.store.Create(job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := srv.runJob(job.ID); !errors.Is(err, engine.ErrNotImplemented) {
		t.Fatalf("run job: %v, want ErrNotImplemented", err)
	}
	got, ok := srv.store.Get(job.ID)
	if !ok {
		t.Fatal("expected job")
	}
	if got.Status != JobFailed || !strings.Contains(got.Error, `testcase "dnssec10" is excluded`) {
		t.Fatalf("status %q error %q, want failed with the exclusion message", got.Status, got.Error)
	}
}

// The first job's engine panics; that job fails and the worker runs the next.
func TestQueueContinuesAfterEnginePanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged bytes.Buffer
		srv := newTestServer(t, withWorkers(1, 1), withLogTo(&logged, "error"),
			withEngineRunner(func(req engine.RunRequest) ([]engine.LogEntry, error) {
				if req.Domain == "panic.example" {
					panic("boom")
				}
				return nil, nil
			}))
		for _, job := range []Job{
			{ID: "job-panic", Domain: "panic.example", Status: JobQueued, CreatedAt: time.Now().UTC()},
			{ID: "job-next", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()},
		} {
			if _, err := srv.store.Create(job); err != nil {
				t.Fatalf("create %s: %v", job.ID, err)
			}
			if err := srv.queue.Enqueue(job.ID, PriorityNormal); err != nil {
				t.Fatalf("enqueue %s: %v", job.ID, err)
			}
		}
		srv.Start()
		defer srv.Stop(t.Context())
		synctest.Wait()

		if run, ok := srv.store.GetRun("job-panic"); !ok || run.Status != JobFailed || run.Error != "panic: boom" {
			t.Fatalf("job-panic = %s %q (stored %t), want failed with panic: boom", run.Status, run.Error, ok)
		}
		if run, ok := srv.store.GetRun("job-next"); !ok || run.Status != JobSucceeded {
			t.Fatalf("job-next = %s (stored %t), want succeeded", run.Status, ok)
		}
		if log := logged.String(); !strings.Contains(log, `"msg":"engine panic"`) || !strings.Contains(log, "worker_test.go") {
			t.Fatalf("log %q, want engine panic with the stub's stack", log)
		}
	})
}

// panicProjector panics when projecting runID.
type panicProjector struct {
	*spyAnalysisController
	runID string
}

func (p panicProjector) ProjectRun(runID string) error {
	if runID == p.runID {
		panic("boom")
	}
	return nil
}

// jobOutcome reads a job's status and error from its run, or from the job row.
func jobOutcome(srv *Server, id string) (JobStatus, string) {
	if run, ok := srv.store.GetRun(id); ok {
		return run.Status, run.Error
	}
	job, _ := srv.store.Get(id)
	return job.Status, job.Error
}

// A panic in server code around the run fails or keeps that job; the worker runs the next.
func TestQueueContinuesAfterJobPanic(t *testing.T) {
	cases := []struct {
		name      string
		arm       func(t *testing.T, srv *Server)
		wantState JobStatus
		wantError string
		// wantFailed is whether the worker logs the job as failed.
		wantFailed bool
	}{
		{"before graduation", func(t *testing.T, srv *Server) {
			wrapStore(t, srv).updateHook = func(job Job) error {
				if job.ID == "job-panic" && job.Status == JobRunning {
					panic("boom")
				}
				return nil
			}
		}, JobFailed, "panic: boom", true},
		{"after graduation", func(t *testing.T, srv *Server) {
			srv.SetAnalysisController(panicProjector{newSpyAnalysisController(), "job-panic"})
		}, JobSucceeded, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logged bytes.Buffer
				srv := newTestServer(t, withWorkers(1, 1), withLogTo(&logged, "error"),
					withEngineRunner(func(engine.RunRequest) ([]engine.LogEntry, error) { return nil, nil }))
				tc.arm(t, srv)
				for _, id := range []string{"job-panic", "job-next"} {
					if _, err := srv.store.Create(Job{ID: id, Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()}); err != nil {
						t.Fatalf("create %s: %v", id, err)
					}
					if err := srv.queue.Enqueue(id, PriorityNormal); err != nil {
						t.Fatalf("enqueue %s: %v", id, err)
					}
				}
				srv.Start()
				defer srv.Stop(t.Context())
				synctest.Wait()

				if state, msg := jobOutcome(srv, "job-panic"); state != tc.wantState || msg != tc.wantError {
					t.Fatalf("job-panic = %s %q, want %s %q", state, msg, tc.wantState, tc.wantError)
				}
				if state, _ := jobOutcome(srv, "job-next"); state != JobSucceeded {
					t.Fatalf("job-next = %s, want succeeded", state)
				}
				log := logged.String()
				if !strings.Contains(log, `"msg":"job panic"`) || !strings.Contains(log, "worker_test.go") {
					t.Fatalf("log %q, want job panic with the stack", log)
				}
				if got := strings.Contains(log, `"msg":"job failed"`); got != tc.wantFailed {
					t.Fatalf("job failed logged = %t, want %t", got, tc.wantFailed)
				}
			})
		})
	}
}

// A run longer than job_timeout_minutes fails; a shorter or unbounded one succeeds.
func TestRunJobTimeout(t *testing.T) {
	cases := []struct {
		name       string
		minutes    string
		run        time.Duration
		wantStatus JobStatus
		wantError  string
	}{
		{"exceeds the limit", "20", 30 * time.Minute, JobFailed, "timed out"},
		{"within the limit", "20", 10 * time.Minute, JobSucceeded, ""},
		{"no limit", "0", 30 * time.Minute, JobSucceeded, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := newTestServer(t, withEngineRunner(func(req engine.RunRequest) ([]engine.LogEntry, error) {
					select {
					case <-req.Context.Done():
						return nil, req.Context.Err()
					case <-time.After(tc.run):
						return nil, nil
					}
				}))
				srv.applySetting("job_timeout_minutes", tc.minutes)
				job := Job{ID: "job-timeout", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()}
				if _, err := srv.store.Create(job); err != nil {
					t.Fatalf("create job: %v", err)
				}
				_ = srv.runJob(job.ID)
				if state, msg := jobOutcome(srv, job.ID); state != tc.wantStatus || msg != tc.wantError {
					t.Fatalf("job = %s %q, want %s %q", state, msg, tc.wantStatus, tc.wantError)
				}
			})
		})
	}
}

// A testcase error keeps the job succeeded, stores the entry, logs it and counts it.
func TestRunJobTestcaseError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged bytes.Buffer
		entries := []engine.LogEntry{
			{Module: "Basic", Testcase: "Basic01", Tag: "TEST_CASE_START", Level: "DEBUG"},
			{Module: "System", Testcase: "Unspecified", Tag: "TESTCASE_ERROR", Level: "ERROR", Args: map[string]any{"testcase": "Basic01", "exception": "panic: boom"}},
		}
		srv := newTestServer(t, withLogTo(&logged, "error"),
			withEngineRunner(func(req engine.RunRequest) ([]engine.LogEntry, error) {
				req.OnTestcaseError("Basic01", errors.New("panic: boom"), []byte("goroutine 7 [running]:\nstub.frame()"))
				return entries, nil
			}))
		job := Job{ID: "job-tc-error", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()}
		if _, err := srv.store.Create(job); err != nil {
			t.Fatalf("create job: %v", err)
		}
		_ = srv.runJob(job.ID)

		if state, msg := jobOutcome(srv, job.ID); state != JobSucceeded || msg != "" {
			t.Fatalf("job = %s %q, want succeeded with no error", state, msg)
		}
		result, ok := srv.store.GetResult(job.ID)
		if !ok || result.Raw == nil || !slices.ContainsFunc(result.Raw.Entries, func(e JobResultEntry) bool { return e.Tag == "TESTCASE_ERROR" }) {
			t.Fatalf("stored result has no TESTCASE_ERROR (stored %t)", ok)
		}
		log := logged.String()
		for _, want := range []string{`"msg":"testcase error"`, `"testcase":"Basic01"`, `"err":"panic: boom"`, "stub.frame()"} {
			if !strings.Contains(log, want) {
				t.Fatalf("log %q, want %s", log, want)
			}
		}
		if got := srv.metrics.Snapshot().Jobs.TestcaseErrors["Basic01"]; got != 1 {
			t.Fatalf("testcase_errors[Basic01] = %d, want 1", got)
		}
	})
}

// A job that times out keeps the entries the run logged and has no score.
func TestRunJobTimeoutKeepsEntries(t *testing.T) {
	forEachStore(t, func(t *testing.T, store JobStore) {
		synctest.Test(t, func(t *testing.T) {
			partial := []engine.LogEntry{
				{Module: "Basic", Testcase: "Basic01", Tag: "TEST_CASE_START", Level: "DEBUG"},
				{Module: "Basic", Testcase: "Basic01", Tag: "B01_CHILD_FOUND", Level: "INFO", Args: map[string]any{"domain": "example.com"}},
			}
			srv := newTestServer(t, withStore(store), withEngineRunner(func(req engine.RunRequest) ([]engine.LogEntry, error) {
				<-req.Context.Done()
				return partial, req.Context.Err()
			}))
			srv.applySetting("job_timeout_minutes", "20")
			job := Job{ID: "job-partial", Domain: "example.com", Status: JobQueued, CreatedAt: time.Now().UTC()}
			if _, err := srv.store.Create(job); err != nil {
				t.Fatalf("create job: %v", err)
			}
			_ = srv.runJob(job.ID)

			if state, msg := jobOutcome(srv, job.ID); state != JobFailed || msg != "timed out" {
				t.Fatalf("job = %s %q, want failed timed out", state, msg)
			}
			result, ok := srv.store.GetResult(job.ID)
			if !ok || result.Raw == nil || !slices.ContainsFunc(result.Raw.Entries, func(e JobResultEntry) bool { return e.Tag == "B01_CHILD_FOUND" }) {
				t.Fatalf("stored result lacks the partial entries (stored %t)", ok)
			}
			if result.Score != nil {
				t.Fatalf("score = %+v, want none for a failed job", result.Score)
			}
		})
	})
}
