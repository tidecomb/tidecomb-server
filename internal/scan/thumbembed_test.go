package scan

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/thumbembed"
)

// TestRefreshMetadataEmbedsDefaultThumbnail is the end-to-end check that
// the embed_default_thumbnail library setting, resolved by
// extractOptionsFor and applied inside extractAV, actually reaches a
// scanned video: one with no embedded cover gets one written at the
// library's thumb_time, and a second pass neither re-extracts it nor
// embeds a second cover.
func TestRefreshMetadataEmbedsDefaultThumbnail(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !thumbembed.Available() {
		t.Skip("ffmpeg not available for thumbembed")
	}
	s, lib := testSetup(t)
	ctx := context.Background()
	path := lib.Path + "/clip.mp4"
	synthBackfillVideo(t, path)
	lib.EmbedDefaultThumbnail = true
	if err := s.SaveLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	meta, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Embedded != 1 {
		t.Errorf("Embedded = %d, want 1", meta.Embedded)
	}
	f := oneFile(t, s)
	if f.Video == nil || f.Video.CoverStream == nil {
		t.Fatalf("expected the record to carry a cover_stream after embedding, got %+v", f.Video)
	}

	// Second pass: the embed changed the file's size (a new stream), and
	// extractAV re-stamped the witness to match before returning, so the
	// file must not still be pending, and no second embed should happen.
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	meta, err = RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Pending != 0 {
		t.Errorf("second pass pending = %d, want 0 (file should not need re-extraction)", meta.Pending)
	}
	if meta.Embedded != 0 {
		t.Errorf("second pass embedded = %d, want 0 (already has a cover)", meta.Embedded)
	}
}

// TestRefreshMetadataSkipsEmbedWhenOptedOut confirms the opt-in gate: off
// by default, a scan must never rewrite the file.
func TestRefreshMetadataSkipsEmbedWhenOptedOut(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	s, lib := testSetup(t)
	ctx := context.Background()
	path := lib.Path + "/clip.mp4"
	synthBackfillVideo(t, path)
	// EmbedDefaultThumbnail left false (the default) — no SaveLibrary call.

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	meta, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Embedded != 0 {
		t.Errorf("Embedded = %d, want 0 (opted out by default)", meta.Embedded)
	}
	f := oneFile(t, s)
	if f.Video != nil && f.Video.CoverStream != nil {
		t.Error("a cover stream was embedded despite the library not opting in")
	}
}

// videoStreams counts a file's video-type streams, cover art included.
func videoStreams(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v", "-show_entries", "stream=index",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// containerFormat reports ffprobe's format_name for path — the check that
// catches a remux to a different container under the same filename.
func containerFormat(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "format=format_name", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestRefreshMetadataNeverEmbedsIntoMatroska is the regression for the
// corruption this setting used to cause, checked where a user would meet
// it — across scans of a library, not inside one call.
//
// remux.MuxFormat returns "mp4" for every extension except .mov, so
// turning on embed_default_thumbnail for a library holding .mkv files
// silently rewrote each one as an **MP4 still named .mkv**: format_name
// "matroska,webm" -> "mov,mp4,m4a,3gp,3g2,mj2", 2,562 -> 4,522 bytes on
// this fixture, with no error anywhere. It reported success, so nothing
// downstream had any reason to look.
//
// Three passes rather than one, because the scan is where a silent write
// gets repeated and the point is that it never starts.
func TestRefreshMetadataNeverEmbedsIntoMatroska(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !thumbembed.Available() {
		t.Skip("ffmpeg not available for thumbembed")
	}
	s, lib := testSetup(t)
	ctx := context.Background()
	path := lib.Path + "/clip.mkv"
	synthBackfillVideo(t, path)
	lib.EmbedDefaultThumbnail = true
	if err := s.SaveLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	sizeBefore, streamsBefore := st.Size(), videoStreams(t, path)

	for pass := 1; pass <= 3; pass++ {
		if _, err := Scan(ctx, s, lib); err != nil {
			t.Fatalf("pass %d scan: %v", pass, err)
		}
		meta, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
		if err != nil {
			t.Fatalf("pass %d metadata: %v", pass, err)
		}
		if meta.Embedded != 0 {
			t.Errorf("pass %d: Embedded = %d, want 0 — Matroska cannot take a cover", pass, meta.Embedded)
		}
		// Silently skipped, not attempted-and-failed: the condition is
		// permanent, so reporting it every scan forever is noise, and the
		// embed-failure counter is for things worth retrying.
		if meta.EmbedFailed != 0 {
			t.Errorf("pass %d: EmbedFailed = %d, want 0 — an .mkv should be skipped, not reported every scan", pass, meta.EmbedFailed)
		}

		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() != sizeBefore {
			t.Fatalf("pass %d: the file changed size %d -> %d bytes; nothing may write to an .mkv",
				pass, sizeBefore, st.Size())
		}
		if n := videoStreams(t, path); n != streamsBefore {
			t.Fatalf("pass %d: video streams %d -> %d; a stream was appended",
				pass, streamsBefore, n)
		}
		if fn := containerFormat(t, path); !strings.Contains(fn, "matroska") {
			t.Fatalf("pass %d: container is now %q — the .mkv was remuxed to MP4 under its own name", pass, fn)
		}
	}
}
