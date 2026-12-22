package util

import (
	"context"
	"hash/fnv"
	"math/rand"
	"strings"
)

type seedKey struct{}

// WithSeed returns ctx with the run seed; a zero seed sets nothing.
func WithSeed(ctx context.Context, seed uint64) context.Context {
	if seed == 0 {
		return ctx
	}
	return context.WithValue(ctx, seedKey{}, seed)
}

// SeededRand returns a source for label derived from the run seed of ctx.
func SeededRand(ctx context.Context, label string) (*rand.Rand, bool) {
	if ctx == nil {
		return nil, false
	}
	seed, ok := ctx.Value(seedKey{}).(uint64)
	if !ok {
		return nil, false
	}
	h := fnv.New64a()
	h.Write([]byte(label))
	return rand.New(rand.NewSource(int64(seed ^ h.Sum64()))), true
}

// Rand returns SeededRand for label, or a randomly seeded source without a run seed.
func Rand(ctx context.Context, label string) *rand.Rand {
	if r, ok := SeededRand(ctx, label); ok {
		return r
	}
	return rand.New(rand.NewSource(rand.Int63()))
}

// ScrambleCaseWith mixes upper and lower case using r (DNS 0x20 query padding).
func ScrambleCaseWith(input string, r *rand.Rand) string {
	chars := strings.Split(input, "")
	uppers := 2.0
	downers := 1.0

	for i, c := range chars {
		limit := 1.0 + (downers / uppers)
		uppity := int(r.Float64() * limit)
		if uppity != 0 {
			chars[i] = strings.ToUpper(c)
			uppers++
		} else {
			chars[i] = strings.ToLower(c)
			downers++
		}
	}

	return strings.Join(chars, "")
}
