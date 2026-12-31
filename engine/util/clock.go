package util

import (
	"context"
	"time"
)

type nowKey struct{}

// WithNow returns ctx with the run time pinned to now; a zero now pins nothing.
func WithNow(ctx context.Context, now time.Time) context.Context {
	if now.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, nowKey{}, now.UTC())
}

// PinnedNow returns the pinned run time of ctx.
func PinnedNow(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	now, ok := ctx.Value(nowKey{}).(time.Time)
	return now, ok
}

// Now returns the pinned run time of ctx, or the wall clock, in UTC.
func Now(ctx context.Context) time.Time {
	if now, ok := PinnedNow(ctx); ok {
		return now
	}
	return time.Now().UTC()
}
