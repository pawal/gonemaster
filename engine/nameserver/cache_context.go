package nameserver

import (
	"context"

	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

type cacheContextKey struct{}

type cacheOnlyKey struct{}

// CacheOnly returns ctx for reads from the run cache: no queries, no log entries, no misses recorded.
func CacheOnly(ctx context.Context) context.Context {
	clone := *profile.FromContext(ctx)
	clone.NoNetwork = true
	ctx = profile.WithContext(ctx, &clone)
	ctx = logger.WithContext(ctx, logger.New())
	return context.WithValue(ctx, cacheOnlyKey{}, true)
}

// WithCache stores the cache store in ctx for downstream access.
func WithCache(ctx context.Context, cache *CacheStore) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, cacheContextKey{}, cache)
}

// CacheFromContext returns the cache store stored in ctx, or nil.
func CacheFromContext(ctx context.Context) *CacheStore {
	if ctx == nil {
		return nil
	}
	cache, _ := ctx.Value(cacheContextKey{}).(*CacheStore)
	return cache
}
