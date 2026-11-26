package tagwrite

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// synthCoverFixture writes an mp3 with no picture and a JPEG to embed.
func synthCoverFixture(t *testing.T) (track, image string) {
	t.Helper()
	if !Available() {
		t.Skip("kid3-cli not installed")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	track = filepath.Join(dir, "t.mp3")
	image = filepath.Join(t.TempDir(), "c.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=2",
		"-y", track).CombinedOutput(); err != nil {
		t.Skipf("synthesizing track: %v: %s", err, out)
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=green:s=300x300",
		"-frames:v", "1", "-y", image).CombinedOutput(); err != nil {
		t.Skipf("synthesizing picture: %v: %s", err, out)
	}
	return track, image
}

func hasTemp(dir string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			return true
		}
	}
	return false
}

// TestWriteCoverEmbedsThePictureViaTheProtectedRoute: always a copy, never an
// in-place overwrite, because a picture always outgrows the tag padding.
func TestWriteCoverEmbedsThePictureViaTheProtectedRoute(t *testing.T) {
	track, img := synthCoverFixture(t)
	route, err := WriteCover(track, img, nil)
	if err != nil {
		t.Fatal(err)
	}
	if route != RouteCopy {
		t.Errorf("route = %q, want %q", route, RouteCopy)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v",
		"-show_entries", "stream=codec_name", "-of", "csv=p=0", track).Output()
	if err != nil || !bytes.Contains(out, []byte("mjpeg")) {
		t.Errorf("no embedded picture after the write: %q %v", out, err)
	}
	if hasTemp(filepath.Dir(track)) {
		t.Error("a temp copy was left beside the track")
	}
}

// TestWriteCoverFailedVerifyLeavesTheOriginalUntouched: the verify runs on the
// tagged copy before it replaces the original, so a write that did not take
// effect costs nothing.
func TestWriteCoverFailedVerifyLeavesTheOriginalUntouched(t *testing.T) {
	track, img := synthCoverFixture(t)
	before, err := os.ReadFile(track)
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("verify says no")
	if _, err := WriteCover(track, img, func(string) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the verify error", err)
	}
	after, _ := os.ReadFile(track)
	if !bytes.Equal(before, after) {
		t.Error("the original changed although the verify refused the copy")
	}
	if hasTemp(filepath.Dir(track)) {
		t.Error("a temp copy was left beside the track")
	}
}

// TestWriteCoverRefusesAnImagePathKid3WouldMisread: the path lands inside
// kid3's command string, so a quote or newline in it must never get there.
func TestWriteCoverRefusesAnImagePathKid3WouldMisread(t *testing.T) {
	track, _ := synthCoverFixture(t)
	for _, bad := range []string{"/tmp/a'b.jpg", `/tmp/a"b.jpg`, `/tmp/a\b.jpg`, "/tmp/a\nb.jpg"} {
		if _, err := WriteCover(track, bad, nil); err == nil {
			t.Errorf("accepted image path %q", bad)
		}
	}
}

func TestCoverSupported(t *testing.T) {
	for path, want := range map[string]bool{
		"a.mp3": true, "a.MP3": true, "a.m4a": true, "a.m4b": true, "a.flac": true,
		"a.ogg": false, "a.opus": false, "a.wav": false, "a.wma": false, "a.aac": false, "a.mp4": false, "a": false,
	} {
		if got := CoverSupported(path); got != want {
			t.Errorf("CoverSupported(%q) = %v, want %v", path, got, want)
		}
	}
}
