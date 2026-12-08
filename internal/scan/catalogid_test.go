package scan

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// TestScanReadsCatalogIDs: ids written by tagwrite into mp3 (TXXX), m4a
// (freeform, read through mp4tags) and flac (Vorbis) land in the record's
// audio subdocument; a rescan of the unchanged file reads it as unchanged and
// does not touch it; a removed tag drops out of the record; an invalid value
// in the file is not recorded.
func TestScanReadsCatalogIDs(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not installed")
	}
	const mb, it = "0f3c9a1e-1b2c-4d5e-8f90-123456789abc", "1440650428"
	str := func(v string) *string { return &v }

	for _, name := range []string{"a.mp3", "a.m4a", "a.flac"} {
		t.Run(name, func(t *testing.T) {
			s, lib := testSetup(t)
			lib.Type = config.MediaTypeAudio
			ctx := context.Background()
			path := filepath.Join(lib.Path, name)
			if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
				"-metadata", "title=Autumn Leaves", path).CombinedOutput(); err != nil {
				t.Skipf("cannot synthesize %s: %v: %s", name, err, out)
			}
			if err := tagwrite.Write(path, tagwrite.Fields{MusicBrainzReleaseGroupID: str(mb), ITunesCollectionID: str(it)}); err != nil {
				t.Fatal(err)
			}

			scan := func(t *testing.T) *MetaResult {
				t.Helper()
				if _, err := Scan(ctx, s, lib); err != nil {
					t.Fatal(err)
				}
				res, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 1})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			audio := func(t *testing.T) *db.AudioMeta {
				t.Helper()
				f := oneFile(t, s)
				if f.Audio == nil {
					t.Fatal("no audio subdocument")
				}
				return f.Audio
			}

			res := scan(t)
			if res.Updated != 1 || res.Normalized+res.Backfilled+res.Embedded != 0 {
				t.Fatalf("first scan: %+v, want one update and no write", res)
			}
			if a := audio(t); a.MusicBrainzReleaseGroupID != mb || a.ITunesCollectionID != it {
				t.Fatalf("record ids = %q / %q", a.MusicBrainzReleaseGroupID, a.ITunesCollectionID)
			}

			// Rescan, file unchanged: nothing pending, nothing written.
			before, _ := os.ReadFile(path)
			st0, _ := os.Stat(path)
			res = scan(t)
			if res.Pending != 0 || res.Updated != 0 {
				t.Fatalf("rescan of an unchanged file: %+v, want nothing pending", res)
			}
			after, _ := os.ReadFile(path)
			st1, _ := os.Stat(path)
			if !bytes.Equal(before, after) || !st0.ModTime().Equal(st1.ModTime()) {
				t.Fatal("rescan rewrote an unchanged file")
			}

			// Remove the MusicBrainz id, garble the iTunes one: the record
			// drops both. kid3 writes the raw garbage because tagwrite would
			// refuse it. The sleep moves mtime past the witness's whole second.
			time1 := st1.ModTime()
			if err := tagwrite.Write(path, tagwrite.Fields{MusicBrainzReleaseGroupID: str("")}); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("kid3-cli", "-c", `set "TIDECOMB_ITUNES_COLLECTION_ID" "12ab"`, path).CombinedOutput(); err != nil {
				t.Fatalf("kid3: %v: %s", err, out)
			}
			if st, _ := os.Stat(path); st.ModTime().Unix() == time1.Unix() && st.Size() == st1.Size() {
				later := time1.Add(2e9)
				if err := os.Chtimes(path, later, later); err != nil {
					t.Fatal(err)
				}
			}
			if res = scan(t); res.Updated != 1 {
				t.Fatalf("scan after edit: %+v", res)
			}
			if a := audio(t); a.MusicBrainzReleaseGroupID != "" || a.ITunesCollectionID != "" {
				t.Fatalf("after removal record ids = %q / %q", a.MusicBrainzReleaseGroupID, a.ITunesCollectionID)
			}
		})
	}
}
