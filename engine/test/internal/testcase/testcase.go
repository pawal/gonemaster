package testcase

import (
	"context"
	"fmt"
	"runtime/debug"
	"sort"
	"sync"

	"codeberg.org/pawal/gonemaster/engine/internal/parallel"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/util"
)

// Case runs a single test case and returns its log entries.
type Case func(context.Context) ([]*logger.Entry, error)

// Run executes a test case with an isolated logger and flushes entries to the parent logger.
// An error or panic of the case ends only the case while ctx is not done.
func Run(ctx context.Context, fn Case) ([]*logger.Entry, error) {
	if fn == nil {
		return nil, nil
	}

	parent := util.LoggerFromContext(ctx)
	buf := logger.New()
	buf.CopyConfigFrom(parent)
	buf.CopyStartTimeFrom(parent)
	useSilentAppend := parent != nil && parent.Callback != nil
	if useSilentAppend {
		buf.Callback = parent.Callback
	}

	var frame caseFrame
	buf.Observe = frame.observe
	runCtx := logger.WithContext(ctx, buf)
	entries, caught, err := call(runCtx, fn)
	switch {
	case err != nil && ctx.Err() == nil:
		var stack []byte
		if caught != nil {
			stack = caught.Stack
		}
		frame.recordError(ctx, buf, err, stack)
		err = nil
	case caught != nil:
		panic(caught)
	}

	bufEntries := buf.Entries()
	var extras []*logger.Entry
	if entries == nil {
		entries = bufEntries
	} else if len(bufEntries) > 0 {
		seen := map[*logger.Entry]bool{}
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			seen[entry] = true
		}
		for _, entry := range bufEntries {
			if entry == nil {
				continue
			}
			if !seen[entry] {
				extras = append(extras, entry)
			}
		}
		if len(extras) > 0 {
			sort.SliceStable(extras, func(i, j int) bool {
				left := extras[i]
				right := extras[j]
				if left == nil {
					return false
				}
				if right == nil {
					return true
				}
				return left.Timestamp < right.Timestamp
			})

			merged := make([]*logger.Entry, 0, len(entries)+len(extras))
			extraIdx := 0
			for _, entry := range entries {
				for extraIdx < len(extras) {
					extra := extras[extraIdx]
					if extra == nil {
						extraIdx++
						continue
					}
					if entry != nil && extra.Timestamp < entry.Timestamp {
						merged = append(merged, extra)
						extraIdx++
						continue
					}
					break
				}
				merged = append(merged, entry)
			}
			for extraIdx < len(extras) {
				merged = append(merged, extras[extraIdx])
				extraIdx++
			}
			entries = merged
		}
	}
	if parent != nil && len(entries) > 0 {
		if !useSilentAppend {
			_ = parent.Append(entries...)
		} else if len(bufEntries) == 0 {
			_ = parent.Append(entries...)
		} else {
			bufSeen := map[*logger.Entry]bool{}
			for _, entry := range bufEntries {
				if entry == nil {
					continue
				}
				bufSeen[entry] = true
			}
			for _, entry := range entries {
				if entry == nil {
					continue
				}
				if bufSeen[entry] {
					_ = parent.AppendWithoutCallback(entry)
				} else {
					_ = parent.Append(entry)
				}
			}
		}
	}

	return entries, err
}

// call runs fn and turns a panic into an error, keeping the panic with its stack.
func call(ctx context.Context, fn Case) (entries []*logger.Entry, caught *parallel.Panic, err error) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		p, ok := v.(*parallel.Panic)
		if !ok {
			p = &parallel.Panic{Value: v, Stack: debug.Stack()}
		}
		caught = p
		err = fmt.Errorf("panic: %v", p.Value)
	}()
	entries, err = fn(ctx)
	return entries, nil, err
}

// caseFrame tracks the TEST_CASE_START and TEST_CASE_END a case logs, whatever the capture level.
type caseFrame struct {
	mu    sync.Mutex
	start *logger.Entry
	ended bool
}

func (f *caseFrame) observe(entry *logger.Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch entry.Tag {
	case "TEST_CASE_START":
		if f.start == nil {
			f.start = entry
		}
	case "TEST_CASE_END":
		f.ended = true
	}
}

// recordError logs TESTCASE_ERROR, closes the case with TEST_CASE_END when it is open, and calls the hook.
func (f *caseFrame) recordError(ctx context.Context, buf *logger.Logger, err error, stack []byte) {
	f.mu.Lock()
	start, ended := f.start, f.ended
	f.mu.Unlock()
	name := ""
	if start != nil {
		name, _ = start.Args["testcase"].(string)
	}
	_, _ = buf.Add("TESTCASE_ERROR", map[string]any{"testcase": name, "exception": err.Error()}, "", "")
	if start != nil && !ended {
		_, _ = buf.Add("TEST_CASE_END", map[string]any{"testcase": name}, start.Module, start.Testcase)
	}
	if hook := util.TestcaseErrorHookFrom(ctx); hook != nil {
		hook(name, err, stack)
	}
}
