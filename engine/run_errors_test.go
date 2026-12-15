package engine

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/util"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

// stubModule replaces the entry point of module for the test.
func stubModule(t *testing.T, module string, fn func(context.Context, *zone.Zone) ([]*logger.Entry, error)) {
	t.Helper()
	orig := moduleRuns
	moduleRuns = maps.Clone(orig)
	info := moduleRuns[module]
	info.fn = fn
	moduleRuns[module] = info
	t.Cleanup(func() { moduleRuns = orig })
}

// startOnly is a module that logs TEST_CASE_START for testcase and sends no query.
func startOnly(module string, testcase string) func(context.Context, *zone.Zone) ([]*logger.Entry, error) {
	return func(ctx context.Context, _ *zone.Zone) ([]*logger.Entry, error) {
		entry, err := util.LoggerFromContext(ctx).Add("TEST_CASE_START", map[string]any{"testcase": testcase}, module, testcase)
		if err != nil {
			return nil, err
		}
		return []*logger.Entry{entry}, nil
	}
}

func tagsOf(entries []LogEntry) []string {
	var tags []string
	for _, e := range entries {
		tags = append(tags, e.Tag)
	}
	return tags
}

func TestRunContinuesAfterModuleError(t *testing.T) {
	stubModule(t, "basic", func(context.Context, *zone.Zone) ([]*logger.Entry, error) {
		return nil, errors.New("boom")
	})
	stubModule(t, "syntax", startOnly("Syntax", "Syntax01"))
	runner := newTestRunner(t, withRunLimits(1))
	entries, err := RunWithRunner(RunRequest{Domain: "example.com", Testcases: []string{"basic01", "syntax01"}, MinLevel: "DEBUG"}, runner)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	i := slices.IndexFunc(entries, func(e LogEntry) bool { return e.Tag == "MODULE_ERROR" })
	if i < 0 {
		t.Fatalf("no MODULE_ERROR in %v", tagsOf(entries))
	}
	if entries[i].Level != "ERROR" || entries[i].Args["module"] != "Basic" || entries[i].Args["exception"] != "boom" {
		t.Fatalf("MODULE_ERROR = %+v, want level ERROR, module Basic, exception boom", entries[i])
	}
	if !slices.ContainsFunc(entries, func(e LogEntry) bool { return e.Tag == "TEST_CASE_START" && e.Testcase == "Syntax01" }) {
		t.Fatalf("syntax01 did not run after the module error: %v", tagsOf(entries))
	}
}

func TestRunReturnsEntriesWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	stubModule(t, "basic", func(ctx context.Context, _ *zone.Zone) ([]*logger.Entry, error) {
		entry, err := util.LoggerFromContext(ctx).Add("TEST_CASE_START", map[string]any{"testcase": "Basic01"}, "Basic", "Basic01")
		if err != nil {
			return nil, err
		}
		cancel()
		return []*logger.Entry{entry}, ctx.Err()
	})
	stubModule(t, "syntax", startOnly("Syntax", "Syntax01"))
	runner := newTestRunner(t, withRunLimits(1))
	entries, err := RunWithRunner(RunRequest{Domain: "example.com", Testcases: []string{"basic01", "syntax01"}, MinLevel: "DEBUG", Context: ctx}, runner)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !slices.ContainsFunc(entries, func(e LogEntry) bool { return e.Tag == "TEST_CASE_START" && e.Testcase == "Basic01" }) {
		t.Fatalf("entries logged before the cancel are missing: %v", tagsOf(entries))
	}
	if slices.ContainsFunc(entries, func(e LogEntry) bool { return e.Tag == "MODULE_ERROR" || e.Testcase == "Syntax01" }) {
		t.Fatalf("the run went on after the cancel: %v", tagsOf(entries))
	}
}
