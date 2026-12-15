package testcase

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/internal/parallel"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/util"
)

// hookCall is one call of the testcase error hook.
type hookCall struct {
	testcase string
	err      string
	stack    bool
}

// start logs TEST_CASE_START for Demo01 in module Demo.
func start(ctx context.Context) error {
	_, err := util.LoggerFromContext(ctx).Add("TEST_CASE_START", map[string]any{"testcase": "Demo01"}, "Demo", "Demo01")
	return err
}

func TestRunEndsOnlyTheTestcaseOnError(t *testing.T) {
	tests := []struct {
		name      string
		fn        Case
		exception string
		stack     bool
	}{
		{"error", func(ctx context.Context) ([]*logger.Entry, error) {
			if err := start(ctx); err != nil {
				return nil, err
			}
			return nil, errors.New("boom")
		}, "boom", false},
		{"panic", func(ctx context.Context) ([]*logger.Entry, error) {
			if err := start(ctx); err != nil {
				return nil, err
			}
			panic("bad index")
		}, "panic: bad index", true},
		{"panic in a fan-out task", func(ctx context.Context) ([]*logger.Entry, error) {
			if err := start(ctx); err != nil {
				return nil, err
			}
			tasks := []parallel.Task[int]{
				func(context.Context) (int, error) { return 1, nil },
				func(context.Context) (int, error) { panic("in task") },
			}
			parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: 2})
			return nil, nil
		}, "panic: in task", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := logger.New()
			var calls []hookCall
			ctx := util.WithTestcaseErrorHook(logger.WithContext(t.Context(), parent), func(testcase string, err error, stack []byte) {
				calls = append(calls, hookCall{testcase: testcase, err: err.Error(), stack: stack != nil})
			})

			entries, err := Run(ctx, tt.fn)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			var tags []string
			for _, e := range entries {
				tags = append(tags, e.Tag)
			}
			if want := []string{"TEST_CASE_START", "TESTCASE_ERROR", "TEST_CASE_END"}; !slices.Equal(tags, want) {
				t.Fatalf("tags = %v, want %v", tags, want)
			}
			if got := entries[1].Args["testcase"]; got != "Demo01" {
				t.Fatalf("testcase = %v, want Demo01", got)
			}
			if got := entries[1].Args["exception"]; got != tt.exception {
				t.Fatalf("exception = %v, want %q", got, tt.exception)
			}
			if entries[1].Module != "System" {
				t.Fatalf("module = %q, want System", entries[1].Module)
			}
			if entries[2].Module != "Demo" || entries[2].Testcase != "Demo01" {
				t.Fatalf("TEST_CASE_END in %s/%s, want Demo/Demo01", entries[2].Module, entries[2].Testcase)
			}
			if len(parent.Entries()) != 3 {
				t.Fatalf("parent entries = %d, want 3", len(parent.Entries()))
			}
			want := []hookCall{{testcase: "Demo01", err: tt.exception, stack: tt.stack}}
			if !slices.Equal(calls, want) {
				t.Fatalf("hook calls = %+v, want %+v", calls, want)
			}
		})
	}
}

func TestRunKeepsAnEndTheTestcaseLogged(t *testing.T) {
	ctx := logger.WithContext(t.Context(), logger.New())
	entries, err := Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
		if err := start(ctx); err != nil {
			return nil, err
		}
		if _, err := util.LoggerFromContext(ctx).Add("TEST_CASE_END", map[string]any{"testcase": "Demo01"}, "Demo", "Demo01"); err != nil {
			return nil, err
		}
		return nil, errors.New("late")
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var ends int
	for _, e := range entries {
		if e.Tag == "TEST_CASE_END" {
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("TEST_CASE_END entries = %d, want 1", ends)
	}
}

func TestRunReturnsTheErrorWhenTheContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(logger.WithContext(t.Context(), logger.New()))
	cancel()
	called := false
	ctx = util.WithTestcaseErrorHook(ctx, func(string, error, []byte) { called = true })

	entries, err := Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
		if err := start(ctx); err != nil {
			return nil, err
		}
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if slices.ContainsFunc(entries, func(e *logger.Entry) bool { return e.Tag == "TESTCASE_ERROR" }) {
		t.Fatalf("TESTCASE_ERROR logged for a done context")
	}
	if called {
		t.Fatalf("hook called for a done context")
	}
}

func TestRunRaisesAPanicWhenTheContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(logger.WithContext(t.Context(), logger.New()))
	cancel()
	defer func() {
		p, ok := recover().(*parallel.Panic)
		if !ok {
			t.Fatalf("recovered %T, want *parallel.Panic", p)
		}
		if p.Value != "late panic" || !strings.Contains(string(p.Stack), "errors_test.go") {
			t.Fatalf("panic = %v with stack %q, want late panic raised here", p.Value, p.Stack)
		}
	}()
	_, _ = Run(ctx, func(context.Context) ([]*logger.Entry, error) {
		panic("late panic")
	})
	t.Fatalf("Run returned after a panic with a done context")
}

func TestRunNamesTheTestcaseWhenItsStartIsNotStored(t *testing.T) {
	parent := logger.New()
	if err := parent.SetCaptureLevel("CRITICAL"); err != nil {
		t.Fatalf("capture level: %v", err)
	}
	var names []string
	ctx := util.WithTestcaseErrorHook(logger.WithContext(t.Context(), parent), func(testcase string, _ error, _ []byte) {
		names = append(names, testcase)
	})

	if _, err := Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
		if err := start(ctx); err != nil {
			return nil, err
		}
		panic("boom")
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !slices.Equal(names, []string{"Demo01"}) {
		t.Fatalf("hook names = %v, want [Demo01]", names)
	}
}
