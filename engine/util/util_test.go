package util

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"codeberg.org/pawal/gonemaster/engine/constants"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

func TestSerialGT(t *testing.T) {
	if SerialGT(1, 2) {
		t.Fatalf("expected 1 not greater than 2")
	}
	if !SerialGT(0, 0x80000001) {
		t.Fatalf("expected wrap-around comparison to be true")
	}
}

func TestScrambleCasePreservesLetters(t *testing.T) {
	input := "AbCdEf123"
	out := ScrambleCaseWith(input, rand.New(rand.NewSource(1)))
	if len(out) != len(input) {
		t.Fatalf("unexpected length: %d", len(out))
	}
	if !strings.EqualFold(out, input) {
		t.Fatalf("expected same letters ignoring case, got %q", out)
	}
}

func TestInfoAddsEntry(t *testing.T) {
	log := logger.New()
	ctx := logger.WithContext(context.Background(), log)

	entry, err := Info(ctx, "TEST_TAG", map[string]any{"value": "ok"})
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if entry == nil {
		t.Fatalf("expected entry")
	}
	entries := log.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Tag != "TEST_TAG" {
		t.Fatalf("unexpected tag %q", entries[0].Tag)
	}
}

func TestShouldRunTest(t *testing.T) {
	prof := testhelpers.DefaultProfile(t)
	prof.TestCases = []any{"alpha", "beta"}
	ctx := profile.WithContext(context.Background(), prof)

	if !ShouldRunTest(ctx, "alpha") {
		t.Fatalf("expected alpha to be enabled")
	}
	if ShouldRunTest(ctx, "gamma") {
		t.Fatalf("expected gamma to be disabled")
	}
	if ShouldRunTest(ctx, "") {
		t.Fatalf("expected empty test name to be disabled")
	}
}

func TestIPVersionOK(t *testing.T) {
	prof := testhelpers.DefaultProfile(t)
	prof.Net.IPv4 = false
	prof.Net.IPv6 = true
	ctx := profile.WithContext(context.Background(), prof)

	if IPVersionOK(ctx, constants.IPVersion4) {
		t.Fatalf("expected IPv4 to be disabled")
	}
	if !IPVersionOK(ctx, constants.IPVersion6) {
		t.Fatalf("expected IPv6 to be enabled")
	}
	if IPVersionOK(ctx, 0) {
		t.Fatalf("expected unknown version to be disabled")
	}
}

func TestWithNow(t *testing.T) {
	pinned := time.Date(2026, 12, 1, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	for _, tc := range []struct {
		name       string
		now        time.Time
		wantPinned bool
	}{
		{"pinned", pinned, true},
		{"zero pins nothing", time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithNow(t.Context(), tc.now)
			got, ok := PinnedNow(ctx)
			if ok != tc.wantPinned {
				t.Fatalf("PinnedNow ok = %v, want %v", ok, tc.wantPinned)
			}
			if !tc.wantPinned {
				return
			}
			want := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
			if got != want || Now(ctx) != want {
				t.Fatalf("PinnedNow = %v, Now = %v, want %v", got, Now(ctx), want)
			}
		})
	}
}

func TestSeededRand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seed   uint64
		seeded bool
	}{
		{"no seed", 0, false},
		{"seed", 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSeed(t.Context(), tc.seed)
			r, ok := SeededRand(ctx, "a")
			if ok != tc.seeded {
				t.Fatalf("SeededRand ok = %v, want %v", ok, tc.seeded)
			}
			if !tc.seeded {
				return
			}
			again, _ := SeededRand(ctx, "a")
			other, _ := SeededRand(ctx, "b")
			a1, a2, b := r.Uint64(), again.Uint64(), other.Uint64()
			if a1 != 0x35874f7a243b68b3 || a2 != a1 || b != 0x610db8ecb5feebdc {
				t.Fatalf("label a gave %#x and %#x, label b gave %#x", a1, a2, b)
			}
		})
	}
}
