package tagwrite

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
)

// synthID3v1 makes track an MP3 tagged in ID3v1 only, written byte by byte so
// the title is Latin-1 as the old rippers left it.
func synthID3v1(t *testing.T, track string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=1",
		"-id3v2_version", "0", "-y", track).CombinedOutput(); err != nil {
		t.Skipf("synthesizing track: %v: %s", err, out)
	}
	tag := make([]byte, 128)
	copy(tag, "TAG")
	copy(tag[3:], "Caf\xe9 Song")
	copy(tag[33:], "Test Artist")
	copy(tag[63:], "Test Album")
	copy(tag[93:], "2001")
	tag[126] = 3  // track (ID3v1.1)
	tag[127] = 13 // Pop
	f, err := os.OpenFile(track, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(tag); err != nil {
		t.Fatal(err)
	}
}

func probeAllTags(t *testing.T, path string) map[string]string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatal(err)
	}
	return p.Format.Tags
}

func wantTags(t *testing.T, path string, want map[string]string) {
	t.Helper()
	got := probeAllTags(t, path)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// TestWriteKeepsID3v1Values: the first write to an ID3v1-only MP3 must not
// hide the title, year and track number from ffprobe.
func TestWriteKeepsID3v1Values(t *testing.T) {
	track, img := synthCoverFixture(t)
	kept := map[string]string{"title": "Café Song", "artist": "Test Artist", "album": "Test Album",
		"date": "2001", "track": "3"}

	t.Run("tag edit", func(t *testing.T) {
		synthID3v1(t, track)
		genre := "Rock"
		if _, err := WriteSafe(track, Fields{Genre: &genre}, WhenResizing); err != nil {
			t.Fatal(err)
		}
		wantTags(t, track, kept)
		wantTags(t, track, map[string]string{"genre": "Rock"})
		if carry, err := NeedsID3v1Carry(track); err != nil || carry {
			t.Errorf("still needs the carry: %v %v", carry, err)
		}
	})
	t.Run("picture", func(t *testing.T) {
		synthID3v1(t, track)
		if _, err := WriteCover(track, img, nil); err != nil {
			t.Fatal(err)
		}
		wantTags(t, track, kept)
	})
	// What an earlier build left behind: ID3v2 holding only an id, ID3v1
	// still whole.
	t.Run("repairs a hidden ID3v1", func(t *testing.T) {
		synthID3v1(t, track)
		if out, err := exec.Command("kid3-cli", "-c", `set "TIDECOMB_ITUNES_COLLECTION_ID" "1"`, track).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if _, err := CarryID3v1(track); err != nil {
			t.Fatal(err)
		}
		wantTags(t, track, kept)
		wantTags(t, track, map[string]string{"TIDECOMB_ITUNES_COLLECTION_ID": "1", "genre": "Pop"})
	})
	t.Run("ID3v2 values win", func(t *testing.T) {
		synthID3v1(t, track)
		if out, err := exec.Command("kid3-cli", "-c", `set title "Newer Title" 2`, track).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		genre := "Rock"
		if _, err := WriteSafe(track, Fields{Genre: &genre}, WhenResizing); err != nil {
			t.Fatal(err)
		}
		wantTags(t, track, map[string]string{"title": "Newer Title", "genre": "Rock"})
	})
}
