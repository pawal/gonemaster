package vantage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/badkeys"
	"codeberg.org/pawal/gonemaster/engine/dnssecchain"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

// Options are the settings of the node, which a payload cannot change.
type Options struct {
	// SourceAddr4 and SourceAddr6 are the configured source addresses, empty when the host chooses.
	SourceAddr4 string
	SourceAddr6 string
	// Sources are the detected source addresses; an empty family is not a feature of the node.
	Sources Sources
	// AllowNonGlobalTargets lets a payload turn off the guard against non-global targets.
	AllowNonGlobalTargets bool
	// BadkeysPath is the directory of the badkeys blocklist, required.
	BadkeysPath string
	// Logger receives the log lines of the node, required.
	Logger *slog.Logger
	// Engine runs one engine request, required: engine.Run outside tests.
	Engine func(engine.RunRequest) ([]engine.LogEntry, error)
}

// Run runs a payload and returns its report; an error means there is no report.
func Run(ctx context.Context, p Payload, opts Options) (Report, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(p.TimeoutSeconds)*time.Second)
	defer cancel()

	var counter queryCounter
	var chain *dnssecchain.Summary
	req, sources, err := p.request(opts)
	if err != nil {
		return Report{}, fmt.Errorf("payload: %w", err)
	}
	store := nameserver.NewCacheStore()
	req.Context = ctx
	req.NameserverCache = store
	req.LogCallback = counter.count
	req.OnTestcaseError = func(testcase string, err error, stack []byte) {
		opts.Logger.Error("testcase error", "assignment", p.Assignment, "testcase", testcase, "err", err, "stack", string(stack))
	}
	if slices.Contains(p.Want, WantDNSSECChain) {
		req.DNSSECChainSink = func(s *dnssecchain.Summary) {
			if s.Evidence() >= chain.Evidence() {
				chain = s
			}
		}
	}

	// One engine run per id; without ids, one run of the profile's testcases.
	runs := [][]string{nil}
	if len(p.Tests) > 0 {
		runs = slices.Collect(slices.Chunk(p.Tests, 1))
	}
	entries := []engine.LogEntry{}
	var runErr error
	for _, testcases := range runs {
		req.Testcases = testcases
		var part []engine.LogEntry
		part, runErr = opts.Engine(req)
		if ctx.Err() != nil {
			return Report{}, fmt.Errorf("run stopped before it ended: %w", ctx.Err())
		}
		entries = append(entries, part...)
		if runErr != nil {
			break
		}
	}

	cache := store.QueryMetrics()
	report := Report{
		Protocol:       p.Protocol,
		Assignment:     p.Assignment,
		Status:         StatusDone,
		EngineVersion:  engine.Version,
		OutputRevision: engine.OutputRevision,
		StartedAt:      start.UTC(),
		DurationMS:     time.Since(start).Milliseconds(),
		Entries:        entries,
		QueryStats: QueryStats{
			QueriesIPv4: counter.ipv4,
			QueriesIPv6: counter.ipv6,
			CacheHits:   int(cache.Hits),
			CacheMisses: int(cache.Misses),
		},
		NameserverTimings: addressTimings(store.QueryTimings(), store.QueryTimeouts(), store.QueryRefused()),
		Sources:           sources,
		BadkeysDataset:    badkeys.DatasetID(opts.BadkeysPath),
		DNSSECChain:       chain,
	}
	if runErr != nil {
		report.Status = StatusFailed
		report.Error = &ReportError{Code: ErrorEngine, Message: runErr.Error()}
		if panicErr, ok := errors.AsType[*engine.PanicError](runErr); ok {
			report.Error = &ReportError{Code: ErrorEnginePanic, Message: fmt.Sprint(panicErr.Value)}
			opts.Logger.Error("engine panic", "assignment", p.Assignment, "panic", panicErr.Value, "stack", string(panicErr.Stack))
		}
	}
	return report, nil
}

// request maps the payload and the node's options to an engine request and the source addresses it uses.
func (p Payload) request(opts Options) (engine.RunRequest, Sources, error) {
	nameservers, ds, err := p.undelegated()
	if err != nil {
		return engine.RunRequest{}, Sources{}, err
	}
	effective, err := p.profile(opts.Logger)
	if err != nil {
		return engine.RunRequest{}, Sources{}, err
	}
	profileData, err := effective.ToJSON()
	if err != nil {
		return engine.RunRequest{}, Sources{}, err
	}
	var sources Sources
	if effective.Net.IPv4 {
		sources.IPv4 = opts.Sources.IPv4
	}
	if effective.Net.IPv6 {
		sources.IPv6 = opts.Sources.IPv6
	}
	return engine.RunRequest{
		Domain:                 p.Domain,
		UndelegatedNameservers: nameservers,
		UndelegatedDSInfo:      ds,
		ProfileData:            profileData,
		MinLevel:               p.StoredLevel,
		CaptureMinLevel:        "DEBUG",
		IPv4:                   new(sources.IPv4 != ""),
		IPv6:                   new(sources.IPv6 != ""),
		AllowNonGlobalTargets:  new(effective.Net.AllowNonGlobalTargets && opts.AllowNonGlobalTargets),
		SourceAddr4:            &opts.SourceAddr4,
		SourceAddr6:            &opts.SourceAddr6,
		BadkeysPath:            &opts.BadkeysPath,
	}, sources, nil
}

// profile returns the engine's default profile with the payload's profile merged into it.
func (p Payload) profile(logger *slog.Logger) (*profile.Profile, error) {
	effective, err := profile.Default()
	if err != nil {
		return nil, err
	}
	if len(p.Profile) == 0 {
		return effective, nil
	}
	sent, unknown, err := profile.FromJSONLenient(string(p.Profile))
	if err != nil {
		return nil, err
	}
	if len(unknown) > 0 {
		logger.Warn("unknown profile properties ignored", "assignment", p.Assignment, "properties", unknown)
	}
	return effective, effective.Merge(sent)
}
