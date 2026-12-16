package server

import (
	"testing"
)

func TestFactDistributionFromCountsLabelsAndOrdersBuckets(t *testing.T) {
	postureDist := factDistributionFromCounts(FactCategoryDNSSECPosture, map[string]int{
		FactKeyNSEC3:    1,
		FactKeyUnsigned: 1,
	})
	if postureDist.Label != "DNSSEC posture" {
		t.Fatalf("unexpected posture label: %q", postureDist.Label)
	}
	if len(postureDist.Buckets) != 2 {
		t.Fatalf("expected 2 posture buckets, got %+v", postureDist.Buckets)
	}
	// Unsigned (order=0) comes before nsec3 (order=3).
	if postureDist.Buckets[0].Key != FactKeyUnsigned || postureDist.Buckets[1].Key != FactKeyNSEC3 {
		t.Fatalf("expected unsigned,nsec3 ordering, got %+v", postureDist.Buckets)
	}
	if postureDist.Buckets[0].Count != 1 || postureDist.Buckets[1].Count != 1 {
		t.Fatalf("expected 1:1 unsigned/nsec3, got %+v", postureDist.Buckets)
	}
	if postureDist.Buckets[0].Tone != "warning" {
		t.Fatalf("expected unsigned tone=warning, got %q", postureDist.Buckets[0].Tone)
	}

	algoDist := factDistributionFromCounts(FactCategoryDNSKEYAlgorithm, map[string]int{"13": 2, "8": 1})
	if len(algoDist.Buckets) != 2 {
		t.Fatalf("expected 2 algo buckets, got %+v", algoDist.Buckets)
	}
	// Numeric ordering: algo 8 before algo 13.
	if algoDist.Buckets[0].Key != "8" || algoDist.Buckets[1].Key != "13" {
		t.Fatalf("expected numeric ordering, got %+v", algoDist.Buckets)
	}
	if algoDist.Buckets[0].Count != 1 || algoDist.Buckets[1].Count != 2 {
		t.Fatalf("expected counts 1 and 2, got %+v", algoDist.Buckets)
	}
	if algoDist.Buckets[0].Label != "RSASHA256" || algoDist.Buckets[1].Label != "ECDSAP256SHA256" {
		t.Fatalf("unexpected labels: %+v", algoDist.Buckets)
	}
}

func TestFactDistributionFromCountsUnknownCategoryGetsSafeDefaults(t *testing.T) {
	got := factDistributionFromCounts("unregistered", map[string]int{"x": 1})
	if got.Label != "unregistered" {
		t.Fatalf("fallback label should be category, got %q", got.Label)
	}
	if len(got.Buckets) != 1 || got.Buckets[0].Label != "x" || got.Buckets[0].Tone != "neutral" {
		t.Fatalf("unexpected fallback bucket: %+v", got.Buckets)
	}
}

func TestGradeDistributionKnownLettersUseSeverityTones(t *testing.T) {
	dist := factDistributionFromCounts(FactCategoryGrade, map[string]int{
		"A+": 1, "A": 1, "B": 1, "C": 1, "D": 1, "F": 1,
	})
	if len(dist.Buckets) != 6 {
		t.Fatalf("expected 6 buckets, got %+v", dist.Buckets)
	}
	want := []struct {
		key, tone string
	}{
		{"A+", "ok"},
		{"A", "ok"},
		{"B", "notice"},
		{"C", "warning"},
		{"D", "error"},
		{"F", "critical"},
	}
	for i, w := range want {
		got := dist.Buckets[i]
		if got.Key != w.key || got.Tone != w.tone {
			t.Fatalf("bucket %d: got %+v, want key=%q tone=%q", i, got, w.key, w.tone)
		}
	}
}

func TestGradeDistributionUnknownLabelFallsBackToNeutral(t *testing.T) {
	dist := factDistributionFromCounts(FactCategoryGrade, map[string]int{"Gold": 1, "A": 1})
	byKey := map[string]PublicAnalysisFactBucket{}
	for _, b := range dist.Buckets {
		byKey[b.Key] = b
	}
	if byKey["Gold"].Tone != "neutral" {
		t.Fatalf("custom grade should be neutral, got %q", byKey["Gold"].Tone)
	}
	if byKey["A"].Tone != "ok" {
		t.Fatalf("default grade should keep its tone, got %q", byKey["A"].Tone)
	}
	// Unknown grades sort after known ones, but A comes first.
	if dist.Buckets[0].Key != "A" {
		t.Fatalf("expected A first, got %+v", dist.Buckets)
	}
}

func TestDNSKEYAlgorithmKeyLabelAndToneForRecentAlgorithms(t *testing.T) {
	cases := []struct{ key, label, tone string }{
		{"17", "SM2SM3", "notice"},
		{"18", "MLDSA44", "ok"},
		{"19", "MTLMLDSA44", "ok"},
		{"23", "ECC-GOST12", "notice"},
	}
	for _, c := range cases {
		if got := dnskeyAlgorithmKeyLabel(c.key); got != c.label {
			t.Errorf("label(%s) = %q, want %q", c.key, got, c.label)
		}
		if got := dnskeyAlgorithmKeyTone(c.key); got != c.tone {
			t.Errorf("tone(%s) = %q, want %q", c.key, got, c.tone)
		}
	}
}

func TestDNSKEYAlgorithmKeyLabelFallback(t *testing.T) {
	if got := dnskeyAlgorithmKeyLabel("999"); got != "ALGO 999" {
		t.Fatalf("unknown algo number should render as ALGO <n>, got %q", got)
	}
	if got := dnskeyAlgorithmKeyLabel("not-numeric"); got != "not-numeric" {
		t.Fatalf("non-numeric key should pass through, got %q", got)
	}
}

// TestDNSKEYAlgorithmWeaknessRankOrdersByClassThenNumber pins the ordering
// the weakest-algorithm bar and the domain-list sort both depend on: the
// tone class dominates, the algorithm number only separates peers inside a
// class, and an algorithm the tone table does not know ranks below every
// usable class because no validator can use it.
func TestDNSKEYAlgorithmWeaknessRankOrdersByClassThenNumber(t *testing.T) {
	// Weakest first: unassigned (no class), deprecated (error),
	// dated RSA (notice), curves (ok).
	weakestFirst := []string{"200", "1", "5", "7", "8", "10", "13", "15"}
	for i := 1; i < len(weakestFirst); i++ {
		prev := DNSKEYAlgorithmWeaknessRank(weakestFirst[i-1])
		cur := DNSKEYAlgorithmWeaknessRank(weakestFirst[i])
		if prev >= cur {
			t.Errorf("rank(%s)=%d must be below rank(%s)=%d",
				weakestFirst[i-1], prev, weakestFirst[i], cur)
		}
	}

	// Same class, so only the number separates them.
	if DNSKEYAlgorithmWeaknessRank("8") >= DNSKEYAlgorithmWeaknessRank("10") {
		t.Error("within one class the lower algorithm number must rank first")
	}

	// A non-numeric key cannot be ranked; it sorts last rather than
	// masquerading as the weakest algorithm in the cohort.
	if DNSKEYAlgorithmWeaknessRank("bogus") <= DNSKEYAlgorithmWeaknessRank("15") {
		t.Error("a non-numeric key must sort after every real algorithm")
	}
}

// TestNewFactCategoriesAreRegistered guards the registry wiring: an
// extractor that emits a category with no display entry renders as a raw
// token with neutral tones on the overview.
func TestNewFactCategoriesAreRegistered(t *testing.T) {
	for _, category := range []string{FactCategoryIPv6Coverage, FactCategoryDNSKEYAlgoWeakest} {
		display, ok := factCategoryDisplays[category]
		if !ok {
			t.Fatalf("category %q has no display entry", category)
		}
		if display.Label == "" || display.KeyLabel == nil || display.KeyTone == nil || display.KeyOrder == nil {
			t.Errorf("category %q display entry is incomplete: %+v", category, display)
		}
	}
}

// TestIPv6CoverageBucketsReadWorstFirst pins the coverage bar's tones and
// order so "none" leads the bar in red and "full" closes it in green.
func TestIPv6CoverageBucketsReadWorstFirst(t *testing.T) {
	cases := []struct {
		key   string
		tone  string
		order int
	}{
		{FactKeyCoverageNone, "error", 0},
		{FactKeyCoveragePartial, "warning", 1},
		{FactKeyCoverageFull, "ok", 2},
	}
	for _, c := range cases {
		if got := coverageKeyTone(c.key); got != c.tone {
			t.Errorf("tone(%s) = %q, want %q", c.key, got, c.tone)
		}
		if got := coverageKeyOrder(c.key); got != c.order {
			t.Errorf("order(%s) = %d, want %d", c.key, got, c.order)
		}
		if got := coverageKeyLabel(c.key); got == "" || got == c.key {
			t.Errorf("label(%s) = %q, want a human label", c.key, got)
		}
	}
	if got := coverageKeyTone("unknown"); got != "neutral" {
		t.Errorf("unknown coverage key tone = %q, want neutral", got)
	}
}
