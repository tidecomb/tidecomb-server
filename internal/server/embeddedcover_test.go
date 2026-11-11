package server

import (
	"bytes"
	"context"
	"image"
	_ "image/jpeg"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// synthVideoWithEmbeddedCover builds a real MP4 with two video streams: an
// ordinary 640x480 testsrc track, and a 200x200 still-image "cover" flagged
// disposition attached_pic — the standard embedding technique
// (ffmpeg -disposition:v:1 attached_pic), so ffprobe reports it exactly as
// a real embedded cover would. 200px is deliberately between the two thumb
// tiers this test exercises (160, big enough; 640, not) so the two
// requests take different code paths.
func synthVideoWithEmbeddedCover(t *testing.T, dir, name string) string {
	t.Helper()
	base := filepath.Join(dir, "base.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=640x480:rate=15:duration=2",
		"-c:v", "libx264", "-y", base).CombinedOutput(); err != nil {
		t.Skipf("synthesizing base clip: %v: %s", err, out)
	}
	cover := filepath.Join(dir, "cover.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=200x200", "-frames:v", "1",
		"-y", cover).CombinedOutput(); err != nil {
		t.Skipf("synthesizing cover image: %v: %s", err, out)
	}
	out := filepath.Join(dir, name)
	if o, err := exec.Command("ffmpeg", "-v", "error",
		"-i", base, "-i", cover,
		"-map", "0", "-map", "1", "-c", "copy", "-c:v:1", "mjpeg",
		"-disposition:v:1", "attached_pic", "-y", out).CombinedOutput(); err != nil {
		t.Skipf("embedding cover: %v: %s", err, o)
	}
	return out
}

// TestEmbeddedCoverPreferredOverTimeBasedFrame is the end-to-end proof for
// the whole feature: a real scan detects the embedded cover (ffprobe
// disposition), and serveImage prefers it for a tier it's big enough for
// while falling back to a real decoded frame for a tier it isn't —
// verified by the two thumbnails coming back with different, distinctive
// dimensions rather than by guessing at byte content.
func TestEmbeddedCoverPreferredOverTimeBasedFrame(t *testing.T) {
	requireFFmpeg(t)
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	lib := config.Library{ID: "trip", Name: "Trip", Path: libPath, Type: config.MediaTypeVideo}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	name := "clip.mp4"
	synthVideoWithEmbeddedCover(t, libPath, name)

	f := db.File{ID: db.NewID(), Library: "trip", Path: name, Type: "video", LastSeen: 1}
	if err := s.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetLibrary(ctx, "trip")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(ctx, s, *got, f.ID); err != nil {
		t.Fatalf("extracting: %v", err)
	}

	handler, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	dims := func(url string) (w, h int) {
		t.Helper()
		rec := adminReq(t, handler, "GET", url, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", url, rec.Code, rec.Body)
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("decoding thumbnail: %v", err)
		}
		return cfg.Width, cfg.Height
	}

	// 160px tier: the embedded cover (long edge 200) is big enough, so the
	// thumbnail comes back square (the cover's own 1:1 aspect), not 4:3
	// like the real video.
	w, h := dims("/api/files/" + f.ID + "/thumb?w=160")
	if w != h {
		t.Errorf("160px tier: got %dx%d, want a square image (the embedded cover) — did it fall back to a video frame?", w, h)
	}
	if w > 200 || h > 200 {
		t.Errorf("160px tier: got %dx%d, larger than the cover's own 200x200 — upscaled?", w, h)
	}

	// 640px tier: the cover (200) is too small, so this must fall back to
	// a real decoded frame — 4:3, matching the synthesized video, not the
	// cover's square aspect.
	w, h = dims("/api/files/" + f.ID + "/thumb?w=640")
	if w == h {
		t.Errorf("640px tier: got %dx%d (square) — should have fallen back to a real video frame (4:3), not stayed on the too-small cover", w, h)
	}
	if w != 640 {
		t.Errorf("640px tier: width = %d, want 640 (the video's own native width)", w)
	}
}
