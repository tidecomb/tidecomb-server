package subwrite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TestAddTrackToFileWithNone: a file with no subtitles gains one track,
// marked as ours, in the requested language.
func TestAddTrackToFileWithNone(t *testing.T) {
	requireFFmpeg(t)
	path := sampleMP4(t, t.TempDir(), "plain.mp4")

	if err := AddTrack(context.Background(), path, twoCues(), "en", false); err != nil {
		t.Fatal(err)
	}
	subs := subsOf(t, path)
	if len(subs) != 1 {
		t.Fatalf("got %d subtitle tracks, want 1", len(subs))
	}
	if !IsOurs(subs[0].Handler) || subs[0].Language != "eng" || subs[0].Codec != "mov_text" {
		t.Errorf("new track = %+v, want ours, eng, mov_text", subs[0])
	}
}

// TestAddTrackKeepsEveryExistingTrack: appending never drops, reorders or
// renames a sibling. Foreign tracks stay foreign and the new one is last.
func TestAddTrackKeepsEveryExistingTrack(t *testing.T) {
	requireFFmpeg(t)
	path := sampleMP4(t, t.TempDir(), "multi.mp4")
	addFourForeignTracks(t, path)
	before := subsOf(t, path)

	if err := AddTrack(context.Background(), path, twoCues(), "", false); err != nil {
		t.Fatal(err)
	}
	after := subsOf(t, path)
	if len(after) != len(before)+1 {
		t.Fatalf("got %d subtitle tracks, want %d", len(after), len(before)+1)
	}
	for i, b := range before {
		a := after[i]
		if a.Language != b.Language || a.Handler != b.Handler || IsOurs(a.Handler) {
			t.Errorf("track %d changed: %+v -> %+v", i, b, a)
		}
	}
	last := after[len(after)-1]
	if !IsOurs(last.Handler) || last.Language != UnknownLanguage {
		t.Errorf("new track = %+v, want ours, %s", last, UnknownLanguage)
	}
}

// TestAddTrackRefusals: an empty cue list and a non-MP4 container are
// refused before anything is touched.
func TestAddTrackRefusals(t *testing.T) {
	if err := AddTrack(context.Background(), filepath.Join(t.TempDir(), "x.mkv"), twoCues(), "en", false); !errors.Is(err, ErrUnsupportedContainer) {
		t.Errorf("mkv: err = %v, want ErrUnsupportedContainer", err)
	}
	if err := AddTrack(context.Background(), "x.mp4", nil, "en", false); !errors.Is(err, ErrNoCues) {
		t.Errorf("no cues: err = %v, want ErrNoCues", err)
	}
	if err := AddTrack(context.Background(), "x.mp4", []Cue{{Text: "  "}}, "en", false); !errors.Is(err, ErrNoCues) {
		t.Errorf("blank cues: err = %v, want ErrNoCues", err)
	}
}

func TestAddTrackPreservesRating(t *testing.T) {
	requireFFmpeg(t)
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	path := sampleMP4(t, t.TempDir(), "rated.mp4")

	five := 5
	if err := tagwrite.Write(path, tagwrite.Fields{Rating: &five}); err != nil {
		t.Fatalf("setting the rating: %v", err)
	}
	before := ratingOf(t, path)
	if before == 0 {
		t.Skip("could not establish a rating to preserve")
	}

	if err := AddTrack(context.Background(), path, twoCues(), "en", false); err != nil {
		t.Fatalf("AddTrack: %v", err)
	}
	if got := ratingOf(t, path); got != before {
		t.Errorf("rating = %d after adding a subtitle track, want %d — the Fixup did not run", got, before)
	}
}
