package smartcut

import (
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// variableGOP is the video cutter item's own finding-1 sample: real,
// irregularly-spaced keyframe timestamps from a real file, not an evenly
// spaced fixture that could hide a bug in boundary selection.
var variableGOP = []float64{0.04, 4.92, 6.44, 8.60, 10.08, 12.00, 14.36, 16.04, 18.44, 20.60}

func TestPlanCutBothOnKeyframe(t *testing.T) {
	p := PlanCut(videocut.Range{Start: 4.92, End: 10.08}, variableGOP)
	if p.NeedsEncode() {
		t.Fatalf("both ends already on a keyframe should need no encode at all: %+v", p)
	}
	if p.WholeEncode || p.HeadEncode || p.TailEncode {
		t.Errorf("no flag should be set: %+v", p)
	}
}

func TestPlanCutHeadOnly(t *testing.T) {
	// 5.5 sits between 4.92 and 6.44; End lands exactly on 10.08.
	p := PlanCut(videocut.Range{Start: 5.5, End: 10.08}, variableGOP)
	if !p.HeadEncode || p.TailEncode || p.WholeEncode {
		t.Fatalf("want head-only: %+v", p)
	}
	if p.MiddleStart != 6.44 {
		t.Errorf("MiddleStart = %v, want the next keyframe at or after Start (6.44)", p.MiddleStart)
	}
	if p.MiddleEnd != 10.08 {
		t.Errorf("MiddleEnd = %v, want End itself (10.08, already on a keyframe)", p.MiddleEnd)
	}
}

func TestPlanCutTailOnly(t *testing.T) {
	// Start lands exactly on 6.44; 9.0 sits between 8.60 and 10.08.
	p := PlanCut(videocut.Range{Start: 6.44, End: 9.0}, variableGOP)
	if p.HeadEncode || !p.TailEncode || p.WholeEncode {
		t.Fatalf("want tail-only: %+v", p)
	}
	if p.MiddleStart != 6.44 {
		t.Errorf("MiddleStart = %v, want Start itself (6.44, already on a keyframe)", p.MiddleStart)
	}
	if p.MiddleEnd != 8.60 {
		t.Errorf("MiddleEnd = %v, want the previous keyframe at or before End (8.60)", p.MiddleEnd)
	}
}

func TestPlanCutBothEncoded(t *testing.T) {
	p := PlanCut(videocut.Range{Start: 5.0, End: 9.0}, variableGOP)
	if !p.HeadEncode || !p.TailEncode || p.WholeEncode {
		t.Fatalf("want both ends encoded with a real middle: %+v", p)
	}
	if p.MiddleStart != 6.44 || p.MiddleEnd != 8.60 {
		t.Errorf("middle = [%v, %v), want [6.44, 8.60)", p.MiddleStart, p.MiddleEnd)
	}
}

// TestPlanCutNoRoomForMiddle covers the case the item's own plan named
// directly: a request entirely inside one GOP, where there is no keyframe
// to split on at all. One continuous re-encode, not two abutting ones with
// nothing between them.
func TestPlanCutNoRoomForMiddle(t *testing.T) {
	p := PlanCut(videocut.Range{Start: 5.0, End: 6.0}, variableGOP)
	if !p.WholeEncode {
		t.Fatalf("a range with no keyframe inside it must be WholeEncode: %+v", p)
	}
	if !p.NeedsEncode() {
		t.Error("WholeEncode must report NeedsEncode true")
	}
}

// TestPlanCutAdjacentKeyframesNoMiddle: Start and End each land off-
// keyframe but their bracketing keyframes coincide (nothing measurable
// between them) — still WholeEncode, for the same reason as the no-room
// case above: two zero-length-middle encoded segments are strictly worse
// than one.
func TestPlanCutAdjacentKeyframesNoMiddle(t *testing.T) {
	// Between 6.44 and 8.60 there is no other keyframe, so a Start/End pair
	// whose brackets both resolve to the same pair collapses the middle.
	p := PlanCut(videocut.Range{Start: 6.5, End: 8.5}, variableGOP)
	if !p.WholeEncode {
		t.Fatalf("want WholeEncode when the middle would be empty: %+v", p)
	}
}

func TestPlanCutStartBeforeAnyKeyframe(t *testing.T) {
	// Every real keyframe list starts near 0 in practice, but a defensive
	// check still matters: an empty or malformed index must degrade
	// cleanly rather than index out of range.
	p := PlanCut(videocut.Range{Start: 1, End: 2}, nil)
	if !p.WholeEncode {
		t.Fatalf("no keyframes at all must be WholeEncode: %+v", p)
	}
}

func TestPlanCutEndAfterEveryKeyframe(t *testing.T) {
	p := PlanCut(videocut.Range{Start: 19.0, End: 25.0}, variableGOP)
	if !p.WholeEncode {
		t.Fatalf("an End past every keyframe has no tail bracket and must be WholeEncode: %+v", p)
	}
}

func TestNextAtOrAfter(t *testing.T) {
	if v, ok := nextAtOrAfter(5.0, variableGOP); !ok || v != 6.44 {
		t.Errorf("nextAtOrAfter(5.0) = %v, %v, want 6.44, true", v, ok)
	}
	if v, ok := nextAtOrAfter(4.92, variableGOP); !ok || v != 4.92 {
		t.Errorf("nextAtOrAfter(4.92) = %v, %v, want 4.92, true (>= is inclusive)", v, ok)
	}
	if _, ok := nextAtOrAfter(100, variableGOP); ok {
		t.Error("past every keyframe must report false")
	}
}

// TestPlanCutSnapsStartToKeyframe: a Start within a millisecond of a
// keyframe (a client's rounded copy of it) is the keyframe — and the plan
// carries the keyframe's own time, which is where the copy must start.
func TestPlanCutSnapsStartToKeyframe(t *testing.T) {
	kfs := []float64{0, 49.066667, 57.4}
	p := PlanCut(videocut.Range{Start: 49.067, End: 60}, kfs)
	if p.HeadEncode || p.Range.Start != 49.066667 || p.MiddleStart != 49.066667 {
		t.Errorf("want no head and the keyframe's own time; got %+v", p)
	}
}

func TestPrevAtOrBefore(t *testing.T) {
	if v, ok := prevAtOrBefore(9.0, variableGOP); !ok || v != 8.60 {
		t.Errorf("prevAtOrBefore(9.0) = %v, %v, want 8.60, true", v, ok)
	}
	if v, ok := prevAtOrBefore(8.60, variableGOP); !ok || v != 8.60 {
		t.Errorf("prevAtOrBefore(8.60) = %v, %v, want 8.60, true (<= is inclusive)", v, ok)
	}
	if _, ok := prevAtOrBefore(0.01, variableGOP); ok {
		t.Error("before every keyframe must report false")
	}
}

func TestAnnexbFilter(t *testing.T) {
	if got := annexbFilter(encodeprofile.CodecH264); got != "h264_mp4toannexb" {
		t.Errorf("h264 filter = %v, want h264_mp4toannexb", got)
	}
	if got := annexbFilter(encodeprofile.CodecH265); got != "hevc_mp4toannexb" {
		// Any Codec value that is not literally CodecH264 falls to hevc —
		// pinned here so a third codec added later does not silently pick
		// up the wrong bitstream filter without a test noticing.
		t.Errorf("h265 filter = %v, want hevc_mp4toannexb", got)
	}
}

func TestSegmentEncodeArgsDropsTag(t *testing.T) {
	// Import indirectly via encodeprofile is exercised by TestAnnexbFilter
	// leaving codec typed; here we just confirm the tag-stripping
	// contract that segmentEncodeArgs' own doc comment promises.
	args := segmentEncodeArgs("h265", 0, mediainfo.VideoFormat{})
	for i, a := range args {
		if a == "-tag:v" || a == "-c:a" {
			t.Fatalf("segment args must never carry -tag:v (final remux only) or audio (copied): %v (at %d)", args, i)
		}
	}
}

// TestSegmentEncodeArgsMatchesSourceFormat: a 10-bit HLG source's head and
// tail are encoded 10-bit with its colour tags, not the profile's 8-bit
// yuv420p — a real iPhone clip's middle was rejected after an 8-bit head.
func TestSegmentEncodeArgsMatchesSourceFormat(t *testing.T) {
	vf := mediainfo.VideoFormat{PixFmt: "yuv420p10le", Range: "tv", Space: "bt2020nc", Transfer: "arib-std-b67", Primaries: "bt2020"}
	got := strings.Join(segmentEncodeArgs("h265", 22, vf), " ")
	for _, w := range []string{"-pix_fmt yuv420p10le", "-color_range tv", "-color_primaries bt2020", "-color_trc arib-std-b67", "-colorspace bt2020nc"} {
		if !strings.Contains(got, w) {
			t.Errorf("args %q missing %q", got, w)
		}
	}
	if strings.Contains(got, "yuv420p ") || strings.HasSuffix(got, "yuv420p") {
		t.Errorf("args %q still carry the profile's 8-bit pix_fmt", got)
	}
	if got := strings.Join(segmentEncodeArgs("h265", 22, mediainfo.VideoFormat{Transfer: "unknown"}), " "); !strings.Contains(got, "-pix_fmt yuv420p") || strings.Contains(got, "-color_trc") {
		t.Errorf("unknown format falls back to the profile's: %q", got)
	}
}

func TestConcatQuoteEscapesSingleQuote(t *testing.T) {
	got := concatQuote("/lib/Kids' videos/.mmsmartcut-x-mid.ts")
	want := `'/lib/Kids'\'' videos/.mmsmartcut-x-mid.ts'`
	if got != want {
		t.Errorf("concatQuote = %q, want %q", got, want)
	}
}

func TestPlanDescribe(t *testing.T) {
	r := videocut.Range{Start: 3, End: 84.333}
	for _, c := range []struct {
		p    Plan
		want string
	}{
		{Plan{Range: r}, "both marks are on keyframes: every stream copied losslessly, nothing re-encoded"},
		{Plan{Range: r, HeadEncode: true, MiddleStart: 8.333333, MiddleEnd: 83.833333, TailEncode: true},
			"re-encode 3.000s–8.333s, then copy 8.333s–83.833s losslessly, then re-encode 83.833s–84.333s"},
		{Plan{Range: r, HeadEncode: true, MiddleStart: 8.333333, MiddleEnd: 84.333},
			"re-encode 3.000s–8.333s, then copy 8.333s–84.333s losslessly"},
		{Plan{Range: r, WholeEncode: true},
			"refused: 3.000s–84.333s has no keyframe inside it to copy from, so all of it would be re-encoded"},
	} {
		if got := c.p.Describe(); got != c.want {
			t.Errorf("Describe(%+v) = %q, want %q", c.p, got, c.want)
		}
	}
}

// TestEndBeforeLeading: the copied middle stops where its end keyframe's
// leading pictures begin, and a tail re-encodes them — including when End
// sits exactly on that keyframe, which otherwise needs no tail at all.
func TestEndBeforeLeading(t *testing.T) {
	kfs := []float64{0, 8.333333, 16.666667, 25}
	p := PlanCut(videocut.Range{Start: 3, End: 20}, kfs).endBeforeLeading(16.566667)
	if !p.TailEncode || p.MiddleStart != 8.333333 || p.MiddleEnd != 16.566667 {
		t.Errorf("want copy 8.333..16.567 then a tail; got %+v", p)
	}
	onKF := PlanCut(videocut.Range{Start: 8.333333, End: 16.666667}, kfs)
	if onKF.NeedsEncode() {
		t.Fatalf("fixture: both marks on keyframes; got %+v", onKF)
	}
	p = onKF.endBeforeLeading(16.566667)
	if p.HeadEncode || !p.TailEncode || p.MiddleStart != 8.333333 || p.MiddleEnd != 16.566667 {
		t.Errorf("End on an open-GOP keyframe must re-encode its leading frames; got %+v", p)
	}
	if p := onKF.endBeforeLeading(16.666667); p.NeedsEncode() {
		t.Errorf("no leading pictures: nothing changes; got %+v", p)
	}
}
