package subwrite

import (
	"context"
	"testing"
	"time"
)

// TestIsOurs: only this server's transcript name marks a track as ours;
// ffmpeg's default and anything else do not.
func TestIsOurs(t *testing.T) {
	for h, want := range map[string]bool{
		HandlerName:       true,
		"SubtitleHandler": false,
		"":                false,
	} {
		if IsOurs(h) != want {
			t.Errorf("IsOurs(%q) = %v, want %v", h, !want, want)
		}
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
