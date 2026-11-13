package subwrite

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/cutover"
)

// TestWriteTrackRenamesPreRenameTranscript: a transcript written before the
// rename (TC-0181) is still ours, so the subtitle editor may save it without
// AllowForeign, and the save writes it under the current HandlerName. A
// user's own track keeps its name. Temporary, with internal/cutover.
func TestWriteTrackRenamesPreRenameTranscript(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")

	srt := filepath.Join(dir, "old.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:02,000\nOld.\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := path + ".tmp.mp4"
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path, "-i", srt,
		"-map", "0", "-map", "1", "-c", "copy", "-c:s", "mov_text",
		"-metadata:s:s:0", "handler_name="+cutover.LegacyHandlerName,
		"-metadata:s:s:0", "language=eng", out)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seeding a pre-rename track: %v: %s", err, o)
	}
	if err := os.Rename(out, path); err != nil {
		t.Fatal(err)
	}
	if subs := subsOf(t, path); len(subs) != 1 || subs[0].Handler != cutover.LegacyHandlerName {
		t.Fatalf("fixture: %+v", subs)
	}

	edited := []Cue{{Start: 0, End: 3 * time.Second, Text: "Re-saved."}}
	if err := WriteTrack(context.Background(), path, 0, edited, EditOptions{}); err != nil {
		t.Fatalf("saving a pre-rename transcript: %v", err)
	}
	subs := subsOf(t, path)
	if len(subs) != 1 || subs[0].Handler != HandlerName || subs[0].Language != "eng" {
		t.Fatalf("after save: %+v, want one eng track named %q", subs, HandlerName)
	}
}

// TestWriteTrackKeepsForeignNameWhenAllowed: editing a user's own track
// (opted in) keeps their name; it never becomes ours.
func TestWriteTrackKeepsForeignNameWhenAllowed(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	path := sampleMP4(t, dir, "clip.mp4")
	addForeignSubs(t, path)
	before := subsOf(t, path)[0].Handler

	edited := []Cue{{Start: 0, End: 3 * time.Second, Text: "Theirs, edited."}}
	if err := WriteTrack(context.Background(), path, 0, edited, EditOptions{AllowForeign: true}); err != nil {
		t.Fatal(err)
	}
	if got := subsOf(t, path)[0].Handler; got != before || IsOurs(got) {
		t.Fatalf("foreign track's name became %q (was %q)", got, before)
	}
}
