package ianatest

import (
	"testing"

	"codeberg.org/pawal/gonemaster/internal/tbtest"
)

func TestAlgorithmsReadsTheSnapshot(t *testing.T) {
	var got []Algorithm
	for _, row := range Algorithms(t) {
		if row.First >= 18 && row.Last <= 23 {
			got = append(got, row)
		}
	}
	want := []Algorithm{
		{18, 18, "ML-DSA-44", "MLDSA44", "Y", "MAY", "MAY"},
		{19, 19, "MTL-ML-DSA-44", "MTLMLDSA44", "Y", "MAY", "MAY"},
		{20, 22, "Unassigned", "", "", "", ""},
		{23, 23, "GOST R 34.10-2012", "ECC-GOST12", "Y", "MAY", "MAY"},
	}
	if len(got) != len(want) {
		t.Fatalf("rows 18 to 23 = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDigestsReadsTheSnapshot(t *testing.T) {
	rows := Digests(t)
	if len(rows) < 4 {
		t.Fatalf("got %d digest rows", len(rows))
	}
	want := Digest{3, 3, "GOST R 34.11-94 (DEPRECATED)", "MUST NOT", "MUST NOT"}
	if rows[3] != want {
		t.Errorf("row 3 = %+v, want %+v", rows[3], want)
	}
}

func TestCoversRejectsAGapAndAShortRegistry(t *testing.T) {
	cases := []struct {
		name  string
		spans [][2]uint8
		want  string
	}{
		{"gap", [][2]uint8{{0, 3}, {5, 255}}, "registry span 5-255, want one starting at 4"},
		{"short", [][2]uint8{{0, 254}}, "registry spans end at 254, want 255"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tbtest.MustFail(t, c.want, func(tb *tbtest.TB) { covers(tb, c.spans) })
		})
	}
}

func TestSpanReadsANumberAndARange(t *testing.T) {
	if first, last := span(t, "19"); first != 19 || last != 19 {
		t.Errorf("span(19) = %d-%d", first, last)
	}
	if first, last := span(t, "20-22"); first != 20 || last != 22 {
		t.Errorf("span(20-22) = %d-%d", first, last)
	}
	tbtest.MustFail(t, `registry number "256"`, func(tb *tbtest.TB) { span(tb, "256") })
}
