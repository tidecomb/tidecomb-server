package keyframes

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseIndex(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []float64
	}{
		{"empty", "", nil},
		{
			"one keyframe, rest not",
			"0.000000,K__\n0.100000,___\n0.200000,___\n",
			[]float64{0},
		},
		{
			// The finding-1 shape: irregular gaps within one file.
			"variable gaps",
			"0.000000,K__\n1.480000,K__\n4.920000,K__\n6.440000,K__\n",
			[]float64{0, 1.48, 4.92, 6.44},
		},
		{
			// Packets can arrive out of presentation order (B-frame
			// reordering); the parser must sort rather than trust input
			// order.
			"out of order input",
			"10.000000,K__\n0.000000,K__\n5.000000,K__\n",
			[]float64{0, 5, 10},
		},
		{
			"non-keyframe-only file",
			"0.100000,___\n0.200000,___\n",
			nil,
		},
		{
			// A malformed or N/A line is skipped, not fatal to the probe.
			"tolerates a bad line",
			"0.000000,K__\nN/A,K__\n1.000000,K__\n",
			[]float64{0, 1},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseIndex([]byte(c.in))
			if err != nil {
				t.Fatalf("parseIndex: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("parseIndex(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestWindowInterval(t *testing.T) {
	w := NewWindow(10, 5)
	if got, want := w.interval(), "10%15"; got != want {
		t.Errorf("interval() = %q, want %q", got, want)
	}
}

// TestIndexVariableGOP is the item's own required assertion (stage 1
// verification): a synthesized file with known forced keyframe positions
// must return exactly those positions, not anything evenly spaced. This is
// the one bug an evenly-spaced test fixture cannot catch — arithmetic on an
// assumed GOP size would still pass against a uniform file.
func TestIndexVariableGOP(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")

	// Force keyframes at irregular offsets so an averaged/computed GOP
	// could never reproduce them by accident.
	forced := "0,1.5,3.0,7.0,7.5"
	out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=10",
		"-force_key_frames", forced,
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src).CombinedOutput()
	if err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}

	got, err := Index(context.Background(), src, Window{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}

	want := []float64{0, 1.5, 3.0, 7.0, 7.5}
	if len(got) != len(want) {
		t.Fatalf("Index returned %v, want exactly %v", got, want)
	}
	for i, w := range want {
		// libx264 places the forced keyframe at the nearest frame boundary
		// (rate=10 -> 0.1s steps), so allow half a frame of slack rather
		// than asserting bit-exact floats against an encoder's own
		// rounding.
		if diff := got[i] - w; diff > 0.05 || diff < -0.05 {
			t.Errorf("keyframe %d = %v, want ~%v (got %v)", i, got[i], w, got)
		}
	}
}

// TestIndexWindowBounded confirms a windowed probe only sees keyframes
// inside [from, from+dur) — the shape a future bounded probe would rely on.
func TestIndexWindowBounded(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=10",
		"-force_key_frames", "0,2,4,6,8",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src).CombinedOutput()
	if err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}

	got, err := Index(context.Background(), src, NewWindow(3, 3))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	// ffprobe seeks to the nearest keyframe at or before the window start
	// (see interval's doc comment), so the keyframe at 2 legitimately shows
	// up alongside the one at 4 — that is not a bug. What must hold is that
	// the probe is still bounded: nothing from well past the window (6, 8)
	// leaks in.
	for _, tm := range got {
		if tm >= 6 {
			t.Errorf("windowed Index returned %v, expected the probe to stay well short of the file's end", tm)
		}
	}
	var sawFour bool
	for _, tm := range got {
		if tm > 3.9 && tm < 4.1 {
			sawFour = true
		}
	}
	if !sawFour {
		t.Errorf("windowed Index = %v, expected to include the keyframe at ~4", got)
	}
}

// TestIndexWindowReachesItsEnd is the regression for the relative
// "START%+DURATION" form, which ffprobe counts from the keyframe it seeks
// back to: a window starting 1s past a keyframe ended 1s early and missed
// a keyframe just before its end.
func TestIndexWindowReachesItsEnd(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	src := filepath.Join(t.TempDir(), "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=10",
		"-force_key_frames", "0,2,5.2,8",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	// Window 3..5.5: ffprobe seeks back to 2, and the old form read only
	// to 2+2.5 = 4.5, short of the keyframe at 5.2.
	got, err := Index(context.Background(), src, NewWindow(3, 2.5))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	var saw bool
	for _, tm := range got {
		saw = saw || (tm > 5.1 && tm < 5.3)
	}
	if !saw {
		t.Errorf("windowed Index = %v, want the keyframe at 5.2 inside the 3..5.5 window", got)
	}
}

// TestParseLeadingStart uses a real open-GOP pattern (our own libx265
// output): the keyframe at 8.333 is followed in decode order by three
// pictures shown before it.
func TestParseLeadingStart(t *testing.T) {
	out := []byte("8.200000,___\n8.333333,K__\n8.300000,___\n8.233333,___\n8.266667,___\n8.466667,___\n8.400000,___\n")
	if got := parseLeadingStart(out, 8.333333); got != 8.233333 {
		t.Errorf("leading start = %v, want 8.233333", got)
	}
	closed := []byte("49.066667,K__\n49.200000,___\n49.133333,___\n")
	if got := parseLeadingStart(closed, 49.066667); got != 49.066667 {
		t.Errorf("no leading pictures: got %v, want the keyframe itself", got)
	}
}
