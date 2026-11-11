package mp4tags_test

import (
	"os"
	"os/exec"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// junkXMP is the shape of a real finding: a stray XMP packet after complete
// media, whose first bytes ("<x:x") read as a box length of ~1 GB.
var junkXMP = []byte(`<x:xmpmeta keyword="80929"></x:xmpmeta>`)

func TestInspectWhole(t *testing.T) {
	p := mtest.FaststartClip(t, t.TempDir(), "whole.mp4", 4)
	in, err := mp4tags.Inspect(p)
	if err != nil || !in.Whole() {
		t.Fatalf("Inspect(whole) = %+v, %v; want whole", in, err)
	}
}

func TestInspectTrailingJunk(t *testing.T) {
	p := mtest.FaststartClip(t, t.TempDir(), "junk.mp4", 4)
	mtest.AppendJunk(t, p, junkXMP)
	if n, _ := mp4tags.MissingBytes(p); n < 1<<29 {
		t.Fatalf("MissingBytes = %d; the fixture no longer reproduces the misreading", n)
	}
	in, err := mp4tags.Inspect(p)
	if err != nil {
		t.Fatal(err)
	}
	if in.Missing != 0 || in.TrailingJunk != int64(len(junkXMP)) {
		t.Errorf("Inspect = %+v; want no missing media and %d bytes of junk", in, len(junkXMP))
	}
}

func TestInspectTruncated(t *testing.T) {
	p := mtest.FaststartClip(t, t.TempDir(), "cut.mp4", 6)
	mtest.Truncate(t, p, 8000)
	in, err := mp4tags.Inspect(p)
	if err != nil {
		t.Fatal(err)
	}
	if in.Missing == 0 || in.TrailingJunk != 0 {
		t.Fatalf("Inspect = %+v; want truncation, no junk", in)
	}
	if in.MissingSeconds <= 0 || in.MissingSeconds > 6 {
		t.Errorf("MissingSeconds = %.2f; want a positive loss under the clip's 6s", in.MissingSeconds)
	}
}

// With moov at the end, a cut takes the sample tables with it: certainly
// truncated, length unknown.
func TestInspectTruncatedMoovAtEnd(t *testing.T) {
	p := mtest.FaststartClip(t, t.TempDir(), "end.mp4", 2)
	// Rewrite as moov-at-end by remuxing without faststart.
	q := p + ".tail.mp4"
	remuxNoFaststart(t, p, q)
	mtest.Truncate(t, q, 200)
	in, err := mp4tags.Inspect(q)
	if err != nil {
		t.Fatal(err)
	}
	if in.Missing == 0 || in.MissingSeconds != 0 || in.TrailingJunk != 0 {
		t.Errorf("Inspect = %+v; want truncation of unknown length", in)
	}
}

func remuxNoFaststart(t *testing.T, src, dst string) {
	t.Helper()
	if out, err := execCommand("ffmpeg", "-v", "error", "-y", "-i", src, "-c", "copy", dst); err != nil {
		t.Skipf("remux: %v: %s", err, out)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatal(err)
	}
}

func execCommand(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}
