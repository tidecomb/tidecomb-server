package tagwrite

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

const (
	testMBID   = "0f3c9a1e-1b2c-4d5e-8f90-123456789abc"
	testMBID2  = "11111111-2222-4333-8444-555555555555"
	testITunes = "1440650428"
	threeLines = "line one\nline two\nline three"
)

// probeTags returns ffprobe's format tags with their keys exactly as the file
// spells them (internal/mediainfo lower-cases them; this test must not, since
// the spelling of the key is the thing under test).
func probeTags(t *testing.T, path string) map[string]string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags",
		"-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var p struct {
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatal(err)
	}
	if p.Format.Tags == nil {
		return map[string]string{}
	}
	return p.Format.Tags
}

func lowerKeys(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

// decodedMD5 is the md5 of the decoded audio: a tag write must not change it.
func decodedMD5(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0:a", "-f", "md5", "-").Output()
	if err != nil {
		t.Fatalf("ffmpeg md5: %v", err)
	}
	return string(bytes.TrimSpace(out))
}

// TestCatalogIDRoundTrip pins, per format, the kid3 frame name that yields
// each id's conventional key (catalogid.Frame): Picard's key for the
// MusicBrainz id, TIDECOMB_ITUNES_COLLECTION_ID for the iTunes id. It writes,
// reads back with ffprobe (raw key spelling) and, for m4a, mp4tags; replaces;
// removes; and checks every other tag, the three-line comment included, and
// the decoded audio are untouched throughout.
//
// The flac row is the one that matters most: handed Picard's name, kid3
// writes "MUSICBRAINZ RELEASE GROUP ID" with spaces into a Vorbis comment
// (measured 2026-12-07), which Picard does not read.
func TestCatalogIDRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}
	for _, tc := range []struct {
		name   string
		mbKey  string // the key the file must carry
		badKey string // a key it must not
	}{
		{"a.mp3", "MusicBrainz Release Group Id", "MUSICBRAINZ_RELEASEGROUPID"},
		{"a.m4a", "MusicBrainz Release Group Id", "MUSICBRAINZ_RELEASEGROUPID"},
		{"a.flac", "MUSICBRAINZ_RELEASEGROUPID", "MUSICBRAINZ RELEASE GROUP ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name)
			if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
				"-metadata", "title=Autumn Leaves", "-metadata", "comment="+threeLines, path).CombinedOutput(); err != nil {
				t.Skipf("cannot synthesize %s: %v: %s", tc.name, err, out)
			}
			// kid3 may add its own housekeeping on a first write; let it,
			// then take the baseline, so "untouched" compares like with like.
			if err := Write(path, Fields{Title: strPtr("Autumn Leaves")}); err != nil {
				t.Fatal(err)
			}
			// Keys compared case-insensitively: Vorbis keys are, and TagLib
			// re-spells a flac's (title -> TITLE) whenever a write really
			// changes its comment block. The values are what must not move.
			before := lowerKeys(probeTags(t, path))
			audio := decodedMD5(t, path)
			if before["comment"] != threeLines {
				t.Fatalf("fixture comment not written as three lines: %q", before)
			}

			others := func(t *testing.T) {
				t.Helper()
				after := lowerKeys(probeTags(t, path))
				for k, v := range before {
					if after[k] != v {
						t.Errorf("tag %q changed: %q -> %q", k, v, after[k])
					}
				}
				if got := decodedMD5(t, path); got != audio {
					t.Errorf("decoded audio changed")
				}
			}
			ids := func(t *testing.T, mb, it string) {
				t.Helper()
				after := probeTags(t, path)
				if after[tc.mbKey] != mb {
					t.Errorf("%s = %q, want %q (all: %q)", tc.mbKey, after[tc.mbKey], mb, after)
				}
				if v, ok := after[tc.badKey]; ok {
					t.Errorf("unwanted key %q = %q", tc.badKey, v)
				}
				if after["TIDECOMB_ITUNES_COLLECTION_ID"] != it {
					t.Errorf("TIDECOMB_ITUNES_COLLECTION_ID = %q, want %q", after["TIDECOMB_ITUNES_COLLECTION_ID"], it)
				}
				if mp4tags.IsContainer(path) {
					tags, err := mp4tags.ParseFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if tags.Freeform["MUSICBRAINZ RELEASE GROUP ID"] != mb || tags.Freeform["TIDECOMB_ITUNES_COLLECTION_ID"] != it {
						t.Errorf("mp4tags freeform = %q", tags.Freeform)
					}
				}
			}

			// Write both.
			if _, err := WriteSafe(path, Fields{MusicBrainzReleaseGroupID: strPtr(testMBID),
				ITunesCollectionID: strPtr(testITunes)}, WhenResizing); err != nil {
				t.Fatalf("write ids: %v", err)
			}
			ids(t, testMBID, testITunes)
			others(t)

			// Replace one: a single key with the new value, the other kept.
			if _, err := WriteSafe(path, Fields{MusicBrainzReleaseGroupID: strPtr(testMBID2)}, WhenResizing); err != nil {
				t.Fatalf("replace id: %v", err)
			}
			ids(t, testMBID2, testITunes)
			others(t)

			// Invalid values are refused before kid3 runs: bytes unchanged.
			raw, _ := os.ReadFile(path)
			for _, f := range []Fields{
				{MusicBrainzReleaseGroupID: strPtr(testMBID + `" "x`)},
				{MusicBrainzReleaseGroupID: strPtr("0F3C9A1E-1B2C-4D5E-8F90-123456789ABC")},
				{ITunesCollectionID: strPtr("12a")},
				{Title: strPtr("changed"), ITunesCollectionID: strPtr("-1")},
			} {
				if _, err := WriteSafe(path, f, WhenResizing); !errors.Is(err, ErrCatalogID) {
					t.Errorf("write %+v: err = %v, want ErrCatalogID", f, err)
				}
			}
			if now, _ := os.ReadFile(path); !bytes.Equal(now, raw) {
				t.Error("a refused write changed the file")
			}

			// Remove both.
			if _, err := WriteSafe(path, Fields{MusicBrainzReleaseGroupID: strPtr(""),
				ITunesCollectionID: strPtr("")}, WhenResizing); err != nil {
				t.Fatalf("remove ids: %v", err)
			}
			ids(t, "", "")
			if after := probeTags(t, path); len(after) != len(before) {
				t.Errorf("after removal %d tags, before %d: %q", len(after), len(before), after)
			}
			others(t)
		})
	}
}

// TestCatalogIDUnsupportedFormat: ids are written only where the key mapping
// was measured; anything else is refused without touching the file.
func TestCatalogIDUnsupportedFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.ogg")
	if err := os.WriteFile(path, []byte("not audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, Fields{ITunesCollectionID: strPtr(testITunes)}); !errors.Is(err, ErrCatalogID) {
		t.Fatalf("Write ogg: err = %v, want ErrCatalogID", err)
	}
	if _, err := WriteSafe(path, Fields{MusicBrainzReleaseGroupID: strPtr("")}, WhenResizing); !errors.Is(err, ErrCatalogID) {
		t.Fatalf("WriteSafe ogg remove: err = %v, want ErrCatalogID", err)
	}
}

// TestCatalogIDCommands pins the command strings per format.
func TestCatalogIDCommands(t *testing.T) {
	f := Fields{MusicBrainzReleaseGroupID: strPtr(testMBID), ITunesCollectionID: strPtr(testITunes)}
	for path, want := range map[string][]string{
		"a.mp3":  {`set "MusicBrainz Release Group Id" "` + testMBID + `"`, `set "TIDECOMB_ITUNES_COLLECTION_ID" "` + testITunes + `"`},
		"a.m4b":  {`set "MusicBrainz Release Group Id" "` + testMBID + `"`, `set "TIDECOMB_ITUNES_COLLECTION_ID" "` + testITunes + `"`},
		"a.flac": {`set "MUSICBRAINZ_RELEASEGROUPID" "` + testMBID + `"`, `set "TIDECOMB_ITUNES_COLLECTION_ID" "` + testITunes + `"`},
	} {
		got := f.commands(path)
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("%s: commands = %q, want %q", path, got, want)
		}
	}
	if f.Empty() {
		t.Error("Fields with ids reports Empty")
	}
}
