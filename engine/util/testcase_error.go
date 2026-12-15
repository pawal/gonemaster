package util

import "context"

// TestcaseErrorHook receives a testcase that ended on an error; stack is set for a panic.
type TestcaseErrorHook func(testcase string, err error, stack []byte)

type testcaseErrorHookKey struct{}

// WithTestcaseErrorHook returns ctx carrying hook.
func WithTestcaseErrorHook(ctx context.Context, hook TestcaseErrorHook) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, testcaseErrorHookKey{}, hook)
}

// TestcaseErrorHookFrom returns the hook of ctx, or nil.
func TestcaseErrorHookFrom(ctx context.Context) TestcaseErrorHook {
	if ctx == nil {
		return nil
	}
	hook, _ := ctx.Value(testcaseErrorHookKey{}).(TestcaseErrorHook)
	return hook
}
