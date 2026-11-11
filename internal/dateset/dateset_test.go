package dateset

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/photometa"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func TestFromMtime(t *testing.T) {
	mt := time.Date(2021, 6, 18, 14, 30, 0, 0, time.Local).Unix()
	got := FromMtime(mt)
	want := "2021-06-18 14:30:00"
	if got != want {
		t.Errorf("FromMtime(%d) = %q, want %q", mt, got, want)
	}
}

// TestShouldBackfill covers the decision table: an explicit library
// override applies regardless of kind, and left at "" (use the global
// default) an audio-kind file stays off no matter the global setting —
// including inside what would otherwise be an "always" case for
// photo/video — since an audio date tag is conventionally year-only and a
// specific mtime-derived date is more likely wrong than useful for an old
// recording.
func TestShouldBackfill(t *testing.T) {
	cases := []struct {
		name        string
		kind        config.MediaType
		libOverride string
		globalOn    bool
		want        bool
	}{
		{"photo, no override, global off", config.MediaTypePhoto, "", false, false},
		{"photo, no override, global on", config.MediaTypePhoto, "", true, true},
		{"video, no override, global on", config.MediaTypeVideo, "", true, true},
		{"audio, no override, global on", config.MediaTypeAudio, "", true, false},
		{"audio, no override, global off", config.MediaTypeAudio, "", false, false},
		{"audio, override always, global off", config.MediaTypeAudio, config.BackfillDateAlways, false, true},
		{"audio, override always, global on", config.MediaTypeAudio, config.BackfillDateAlways, true, true},
		{"photo, override never, global on", config.MediaTypePhoto, config.BackfillDateNever, true, false},
		{"video, override never, global on", config.MediaTypeVideo, config.BackfillDateNever, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ShouldBackfill(c.kind, c.libOverride, c.globalOn)
			if got != c.want {
				t.Errorf("ShouldBackfill(%s, %q, %v) = %v, want %v", c.kind, c.libOverride, c.globalOn, got, c.want)
			}
		})
	}
}

// TestApplyPhoto is the round-trip check for the photo branch: Apply must
// route through photowrite, and the tag must be readable back afterward
// (including on PNG, which the codebase treats as XMP-only — see
// photowrite's own TestWriteRoundTrip).
func TestApplyPhoto(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed")
	}
	for _, name := range []string{"p.jpg", "p.png"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			gen := exec.Command("ffmpeg", "-v", "error",
				"-f", "lavfi", "-i", "color=c=blue:s=64x64", "-frames:v", "1", path)
			if out, err := gen.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg synth %s failed: %v: %s", name, err, out)
			}
			next := FromMtime(time.Date(1994, 3, 2, 8, 0, 0, 0, time.Local).Unix())
			if _, err := Apply(config.MediaTypePhoto, path, next, tagwrite.WhenResizing); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			metas, err := photometa.Extract([]string{path})
			if err != nil || len(metas) != 1 {
				t.Fatalf("photometa.Extract: %v (n=%d)", err, len(metas))
			}
			if metas[0].Date != next {
				t.Errorf("date = %q, want %q", metas[0].Date, next)
			}
		})
	}
}

// TestApplyAV is the round-trip check for the video/audio branch: Apply
// must route through tagwriter (kid3), landing in the MP4 ©day atom.
func TestApplyAV(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.m4a")
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v: %s", err, out)
	}
	next := FromMtime(time.Date(1994, 3, 2, 8, 0, 0, 0, time.Local).Unix())
	if _, err := Apply(config.MediaTypeVideo, path, next, tagwrite.WhenResizing); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	tags, err := mp4tags.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if tags.Date != next {
		t.Errorf("date = %q, want %q", tags.Date, next)
	}
}
