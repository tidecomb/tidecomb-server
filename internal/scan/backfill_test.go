package scan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/dateset"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func synthBackfillVideo(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi",
		"-i", "testsrc=duration=1:size=64x64:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize video with this ffmpeg: %v: %s", err, out)
	}
}

// TestRefreshMetadataBackfillsDateFromMtime is the end-to-end check that
// the global backfill_date_from_mtime setting, resolved by
// extractOptionsFor and applied inside extractAV, actually reaches a
// scanned file: a video with no date tag gets one derived from its mtime,
// and a second pass neither re-extracts it nor overwrites it again.
func TestRefreshMetadataBackfillsDateFromMtime(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	s, lib := testSetup(t)
	ctx := context.Background()
	path := filepath.Join(lib.Path, "clip.mp4")
	synthBackfillVideo(t, path)
	backdated := time.Date(2005, 4, 1, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(path, backdated, backdated); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackfillDateFromMtime(ctx, true); err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	want := dateset.FromMtime(backdated.Unix())
	if f.Date != want {
		t.Fatalf("date = %q, want %q", f.Date, want)
	}

	// Second pass: the backfill write advanced mtime (mtime is no longer
	// preserved — see internal/fsattr), and extractAV re-stamped the
	// witness to match before returning, so the file must not still be
	// pending, and RefreshMetadata must not report it Pending again.
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	meta, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Pending != 0 {
		t.Errorf("second pass pending = %d, want 0 (file should not need re-extraction)", meta.Pending)
	}
}

// TestRefreshMetadataBackfillSkipsAudioByDefault confirms the per-kind
// protection: an audio file gets no mtime-derived date even with the
// global setting on, because its date tag is conventionally year-only.
func TestRefreshMetadataBackfillSkipsAudioByDefault(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	s, lib := testSetup(t)
	lib.Type = config.MediaTypeAudio
	ctx := context.Background()
	path := filepath.Join(lib.Path, "song.m4a")
	synthAudio(t, path, "aac")
	if err := s.SetBackfillDateFromMtime(ctx, true); err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	if f.Date != "" {
		t.Errorf("date = %q, want empty (audio must not be guessed from mtime by default)", f.Date)
	}
}

// TestRefreshMetadataBackfillLibraryOverride confirms a library's explicit
// "always" override opts its audio in anyway, and applies regardless of
// the global setting.
func TestRefreshMetadataBackfillLibraryOverride(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	s, lib := testSetup(t)
	lib.Type = config.MediaTypeAudio
	lib.BackfillDate = config.BackfillDateAlways
	ctx := context.Background()
	if err := s.SaveLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(lib.Path, "song.m4a")
	synthAudio(t, path, "aac")
	backdated := time.Date(1975, 11, 5, 0, 0, 0, 0, time.Local)
	if err := os.Chtimes(path, backdated, backdated); err != nil {
		t.Fatal(err)
	}
	// Global stays off — the library override alone must be enough.

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
		t.Fatal(err)
	}
	f := oneFile(t, s)
	want := dateset.FromMtime(backdated.Unix())
	if f.Date != want {
		t.Errorf("date = %q, want %q (library override should force it on)", f.Date, want)
	}
}
