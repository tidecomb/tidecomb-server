package mtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// FaststartClip writes a real h264+aac MP4 of the given length with its
// moov ahead of the media (-movflags +faststart), the layout every
// truncated file in a real library had — a cut there leaves the sample
// tables intact and pointing past the end. Skips without ffmpeg.
func FaststartClip(t *testing.T, dir, name string, seconds int) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(dir, name)
	d := strconv.Itoa(seconds)
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+d,
		"-c:v", "libx264", "-g", "10", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-shortest", "-movflags", "+faststart", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	return path
}

// Truncate cuts n bytes off the end of path, as an interrupted copy does.
func Truncate(t *testing.T, path string, n int64) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, st.Size()-n); err != nil {
		t.Fatal(err)
	}
}

// AppendJunk appends data after the end of path, as the tools behind the
// "trailing data" findings did (text fragments, a stray XMP packet).
func AppendJunk(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
}
