package hoverframes

import (
	"math"
	"testing"
)

// Worked examples at N = 5, from the item's own table. The count is the
// same on every row — that is the property, not a coincidence — and D =
// 200s is the join where the two arms of the margin's min() agree exactly.
func TestOffsetsWorkedExamples(t *testing.T) {
	cases := []struct {
		duration float64
		want     []float64
	}{
		{2216.214, []float64{20, 564.0535, 1108.107, 1652.1605, 2196.214}},
		{600, []float64{20, 160, 300, 440, 580}},
		{300, []float64{20, 85, 150, 215, 280}},
		{200, []float64{20, 60, 100, 140, 180}}, // the join
		{199, []float64{19.9, 59.7, 99.5, 139.3, 179.1}},
		{120, []float64{12, 36, 60, 84, 108}},
		{90, []float64{9, 27, 45, 63, 81}},
		{35, []float64{3.5, 10.5, 17.5, 24.5, 31.5}},
		{10, []float64{1, 3, 5, 7, 9}},
	}
	for _, c := range cases {
		got := Offsets(c.duration, 5)
		if len(got) != len(c.want) {
			t.Fatalf("Offsets(%g, 5) = %v, want %v", c.duration, got, c.want)
		}
		for i := range got {
			if math.Abs(got[i]-c.want[i]) > 1e-6 {
				t.Errorf("Offsets(%g, 5)[%d] = %g, want %g", c.duration, i, got[i], c.want[i])
			}
		}
	}
}

// Below minDuration, or with an unknown/zero duration, there is no set at
// all — the route 404s rather than serving a degenerate one- or two-frame
// set nobody asked for.
func TestOffsetsBelowMinDuration(t *testing.T) {
	for _, d := range []float64{0, -5, 1.999} {
		if got := Offsets(d, 5); got != nil {
			t.Errorf("Offsets(%g, 5) = %v, want nil", d, got)
		}
	}
}

func TestOffsetsNonPositiveCount(t *testing.T) {
	for _, n := range []int{0, -1} {
		if got := Offsets(600, n); got != nil {
			t.Errorf("Offsets(600, %d) = %v, want nil", n, got)
		}
	}
}

// Property 1: the count is always exactly N for any duration at or above
// minDuration. This is what the 2026-09-07 revision bought by dropping the
// 60-second spacing floor — under the old rule a 3:00 clip produced fewer
// frames than a 2:59 one.
func TestOffsetsCountIsAlwaysN(t *testing.T) {
	for _, n := range []int{2, 3, 5, 10} {
		for d := 2.0; d <= 3000; d += 17.3 {
			got := Offsets(d, n)
			if len(got) != n {
				t.Fatalf("Offsets(%g, %d) has %d frames, want %d", d, n, len(got), n)
			}
		}
	}
}

// Property 2: continuity at the margin's min() join, D = 200s, where
// maxMargin (20) and marginFrac*D (0.10*200 = 20) agree exactly. Offsets
// either side of the join must differ only at the last decimal, not jump.
func TestOffsetsContinuousAtJoin(t *testing.T) {
	below := Offsets(199.99, 5)
	at := Offsets(200.00, 5)
	above := Offsets(200.01, 5)
	for i := range at {
		if math.Abs(below[i]-at[i]) > 0.01 {
			t.Errorf("frame %d: Offsets(199.99)=%g jumps against Offsets(200.00)=%g", i, below[i], at[i])
		}
		if math.Abs(above[i]-at[i]) > 0.01 {
			t.Errorf("frame %d: Offsets(200.01)=%g jumps against Offsets(200.00)=%g", i, above[i], at[i])
		}
	}
}

// Property 3: monotonicity. Every t(i) is non-decreasing as duration grows,
// swept from 2s to 3000s in 0.5s steps — the item records 0 non-monotonic
// steps found this way, for N = 5.
func TestOffsetsMonotonicInDuration(t *testing.T) {
	const n = 5
	prev := Offsets(2.0, n)
	violations := 0
	for d := 2.5; d <= 3000; d += 0.5 {
		cur := Offsets(d, n)
		for i := range cur {
			if cur[i] < prev[i]-1e-9 {
				violations++
				if violations <= 3 {
					t.Errorf("frame %d decreased at duration %g: %g -> %g", i, d, prev[i], cur[i])
				}
			}
		}
		prev = cur
	}
	if violations > 0 {
		t.Fatalf("%d non-monotonic steps found, want 0", violations)
	}
}

// Every offset must land strictly inside the clip, or ffmpeg's -ss would
// seek past end of stream for the frames nearest either edge.
func TestOffsetsStayWithinDuration(t *testing.T) {
	for _, n := range []int{2, 5, 10} {
		for d := 2.0; d <= 3000; d += 23.7 {
			for i, off := range Offsets(d, n) {
				if off < 0 || off > d {
					t.Errorf("Offsets(%g, %d)[%d] = %g, out of [0, %g]", d, n, i, off, d)
				}
			}
		}
	}
}
