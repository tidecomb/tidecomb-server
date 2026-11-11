package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/chapterwrite"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/photowrite"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func ffmpegOrSkip(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg %v: %v: %s", args, err, out)
	}
}

// indexed loads a file's stored document.
func indexed(t *testing.T, srv *Server, id string) db.File {
	t.Helper()
	raw, err := srv.store.GetFileDoc(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var f db.File
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// restoreFixture builds an indexed, tagged, chaptered 6s video in the clips
// library, as a user would have it before an outside tool touched it.
func restoreFixture(t *testing.T) (*Server, http.Handler, config.Library, string, string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil || !mediainfo.Available() {
		t.Skip("ffmpeg/ffprobe not available")
	}
	if !tagwrite.Available() {
		t.Skip("kid3-cli not available")
	}
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "clip.mp4")
	ffmpegOrSkip(t, "-f", "lavfi", "-i", "testsrc=duration=6:size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-c:a", "aac", "-shortest", abs)
	if err := chapterwrite.Write(abs, []chapterwrite.Chapter{
		{Start: 0, Title: "Opening"}, {Start: 3, Title: "Second half"},
	}, 6, nil); err != nil {
		t.Fatal(err)
	}
	title, rating, kw := "A clip", 4, []string{"beach", "summer"}
	if _, err := writeTagsFor(config.MediaTypeVideo, abs,
		tagPatch{Title: &title, Rating: &rating, Keywords: &kw}, tagwrite.WhenResizing); err != nil {
		t.Fatal(err)
	}
	id := db.NewID()
	if err := srv.store.PutFile(ctx, db.File{ID: id, Library: "clips", Path: "clip.mp4", Type: "video", LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(ctx, srv.store, *lib, id); err != nil {
		t.Fatal(err)
	}
	if f := indexed(t, srv, id); f.Title != "A clip" || f.Video == nil || len(f.Video.Chapters) != 2 {
		t.Fatalf("fixture not indexed as expected: %+v", f)
	}
	return srv, h, *lib, abs, id
}

// strip replaces abs with a copy of src that carries no tags and no chapters,
// the way an outside re-encode typically comes back.
func strip(t *testing.T, src, abs string, extra ...string) {
	t.Helper()
	tmp := abs + ".stripped.mp4"
	args := append([]string{"-i", src}, extra...)
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-c", "copy", tmp)
	ffmpegOrSkip(t, args...)
	if err := os.Rename(tmp, abs); err != nil {
		t.Fatal(err)
	}
}

func postRestore(t *testing.T, h http.Handler, id string) restoreMetaResp {
	t.Helper()
	w := postJSON(t, h, "/api/files/"+id+"/restore-metadata", "secret", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("restore code %d: %s", w.Code, w.Body)
	}
	var resp restoreMetaResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// TestRestoreMetadataPutsTagsAndChaptersBack is the case the action exists
// for, and checks the record ends consistent with the file with no scan.
func TestRestoreMetadataPutsTagsAndChaptersBack(t *testing.T) {
	srv, h, lib, abs, id := restoreFixture(t)
	ctx := context.Background()

	orig := abs + ".orig.mp4"
	if err := os.Rename(abs, orig); err != nil {
		t.Fatal(err)
	}
	strip(t, orig, abs)
	if tags, err := mp4tags.ParseFile(abs); err == nil && tags.Title != "" {
		t.Fatalf("premise: stripped file still has title %q", tags.Title)
	}

	resp := postRestore(t, h, id)
	var fields []string
	for _, w := range resp.Written {
		fields = append(fields, w.Field)
	}
	for _, want := range []string{"title", "rating", "keywords"} {
		if !slices.Contains(fields, want) {
			t.Errorf("written = %v, missing %s", fields, want)
		}
	}
	if len(resp.NotRetained) != 0 {
		t.Errorf("not_retained = %v, want none", resp.NotRetained)
	}
	if resp.Chapters == nil || resp.Chapters.Written != 2 {
		t.Errorf("chapters = %+v, want 2 written", resp.Chapters)
	}

	// On disk.
	tags, err := mp4tags.ParseFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if tags.Title != "A clip" {
		t.Errorf("file title = %q, want restored", tags.Title)
	}
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		t.Fatal(err)
	}
	if len(tech.Chapters) != 2 || tech.Chapters[1].Title != "Second half" {
		t.Errorf("file chapters = %+v, want the two restored", tech.Chapters)
	}

	// The record agrees with the file, with no scan in between.
	f := indexed(t, srv, id)
	st, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := scan.ContentSignature(abs)
	if err != nil {
		t.Fatal(err)
	}
	if f.Csig != sig {
		t.Errorf("csig %q, want the rewritten file's %q", f.Csig, sig)
	}
	if f.Size != st.Size() || f.Mtime != st.ModTime().Unix() ||
		f.MetaSize == nil || *f.MetaSize != f.Size || f.MetaMtime == nil || *f.MetaMtime != f.Mtime {
		t.Errorf("stat/witness out of step: size=%d mtime=%d meta=(%v,%v) disk=(%d,%d)",
			f.Size, f.Mtime, f.MetaSize, f.MetaMtime, st.Size(), st.ModTime().Unix())
	}
	pending, err := srv.store.PendingFiles(ctx, lib.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	// Only this file: the fixture server carries other, never-extracted rows.
	for _, p := range pending {
		if p.ID == id {
			t.Errorf("restored file is still pending: %+v", p)
		}
	}
	if f.Rating == nil || *f.Rating != 4 || !slices.Equal(f.Keywords, []string{"beach", "summer"}) {
		t.Errorf("record rating=%v keywords=%v, want restored", f.Rating, f.Keywords)
	}
	res, _, err := search.Run(ctx, srv.store, search.Query{Keyword: "beach"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != id {
		t.Errorf("keyword search = %+v, want the restored file under its original id", res)
	}
}

// TestRestoreMetadataSkipsChaptersWhenLengthChanged: a trimmed file keeps its
// tags back but not chapters recorded against the old length.
func TestRestoreMetadataSkipsChaptersWhenLengthChanged(t *testing.T) {
	srv, h, _, abs, id := restoreFixture(t)
	orig := abs + ".orig.mp4"
	if err := os.Rename(abs, orig); err != nil {
		t.Fatal(err)
	}
	strip(t, orig, abs, "-t", "3")

	resp := postRestore(t, h, id)
	if resp.Chapters == nil || resp.Chapters.Written != 0 || resp.Chapters.Skipped == "" {
		t.Fatalf("chapters = %+v, want skipped with a reason", resp.Chapters)
	}
	if f := indexed(t, srv, id); f.Title != "A clip" {
		t.Errorf("title = %q, want restored even though chapters were skipped", f.Title)
	}
}

// TestRestoreMetadataLeavesUnrecordedTagsAlone: a tag the new file carries
// that the index never had is not cleared — this restores, it does not copy.
func TestRestoreMetadataLeavesUnrecordedTagsAlone(t *testing.T) {
	srv, h, _, abs, id := restoreFixture(t)
	orig := abs + ".orig.mp4"
	if err := os.Rename(abs, orig); err != nil {
		t.Fatal(err)
	}
	strip(t, orig, abs)
	genre := "Documentary"
	if _, err := writeTagsFor(config.MediaTypeVideo, abs, tagPatch{Genre: &genre}, tagwrite.WhenResizing); err != nil {
		t.Fatal(err)
	}

	postRestore(t, h, id)
	f := indexed(t, srv, id)
	if f.Genre != "Documentary" || f.Title != "A clip" {
		t.Errorf("genre=%q title=%q, want the file's genre kept and the title restored", f.Genre, f.Title)
	}
}

// TestRestoreMetadataNothingRecorded: a record with no tags writes nothing,
// leaves the file alone, and does not re-read it — so the note has to point
// at the refresh a replaced file still needs.
func TestRestoreMetadataNothingRecorded(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil || !mediainfo.Available() {
		t.Skip("ffmpeg/ffprobe not available")
	}
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "bare.mp4")
	ffmpegOrSkip(t, "-f", "lavfi", "-i", "testsrc=duration=2:size=160x120:rate=10",
		"-c:v", "libx264", "-map_metadata", "-1", abs)
	id := db.NewID()
	if err := srv.store.PutFile(ctx, db.File{ID: id, Library: "clips", Path: "bare.mp4", Type: "video", LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(ctx, srv.store, *lib, id); err != nil {
		t.Fatal(err)
	}
	stored := indexed(t, srv, id)
	// Replaced on disk by a longer, still untagged copy.
	ffmpegOrSkip(t, "-f", "lavfi", "-i", "testsrc=duration=4:size=160x120:rate=10",
		"-c:v", "libx264", "-map_metadata", "-1", abs)
	before, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}

	resp := postRestore(t, h, id)
	if len(resp.Written) != 0 || len(resp.Notes) != 1 ||
		!strings.Contains(resp.Notes[0], "Refresh metadata from file") {
		t.Errorf("resp = %+v, want nothing written and a note pointing at the refresh", resp)
	}
	after, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Error("the file was rewritten, want it untouched")
	}
	if f := indexed(t, srv, id); f.Size != stored.Size || f.Csig != stored.Csig {
		t.Errorf("record re-derived (size %d→%d), want it left as it was", stored.Size, f.Size)
	}
}

// TestRestoreMetadataPhoto: the same restore through exiftool.
func TestRestoreMetadataPhoto(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if !photowrite.Available() {
		t.Skip("exiftool not available")
	}
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib := config.Library{ID: "pics", Name: "Pics", Path: t.TempDir(), Type: config.MediaTypePhoto}
	if err := srv.store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "p.jpg")
	ffmpegOrSkip(t, "-f", "lavfi", "-i", "color=c=blue:s=64x48", "-frames:v", "1", abs)
	title, rating, kw, date := "Blue", 4, []string{"sky"}, "2019-06-01 10:00:00"
	if _, err := writeTagsFor(config.MediaTypePhoto, abs,
		tagPatch{Title: &title, Rating: &rating, Keywords: &kw, Date: &date}, tagwrite.WhenResizing); err != nil {
		t.Fatal(err)
	}
	id := db.NewID()
	if err := srv.store.PutFile(ctx, db.File{ID: id, Library: "pics", Path: "p.jpg", Type: "photo", LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scan.RefreshFile(ctx, srv.store, lib, id); err != nil {
		t.Fatal(err)
	}

	// An editor that exports without metadata.
	if out, err := exec.Command("exiftool", "-q", "-all=", "-overwrite_original", abs).CombinedOutput(); err != nil {
		t.Fatalf("stripping: %v: %s", err, out)
	}

	resp := postRestore(t, h, id)
	if len(resp.NotRetained) != 0 {
		t.Errorf("not_retained = %v", resp.NotRetained)
	}
	f := indexed(t, srv, id)
	if f.Title != "Blue" || f.Rating == nil || *f.Rating != 4 || !slices.Equal(f.Keywords, []string{"sky"}) ||
		f.Date != "2019-06-01 10:00:00" {
		t.Errorf("record after restore: title=%q rating=%v keywords=%v date=%q", f.Title, f.Rating, f.Keywords, f.Date)
	}
}
