package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

func testSetup(t *testing.T) (*db.Store, config.Library) {
	t.Helper()
	s := mtest.Store(t)
	lib := config.Library{
		ID: "test", Name: "Test", Path: t.TempDir(),
		Type: config.MediaTypeVideo,
	}
	// Libraries live in the store; the scan updates stats on the existing
	// row (as production does — the CLI reads libraries from the store).
	if err := s.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	return s, lib
}

func addFile(t *testing.T, base, rel, content string) string {
	t.Helper()
	path := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileCount(t *testing.T, s *db.Store) int {
	t.Helper()
	n, err := s.CountFiles(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

func TestScanLifecycle(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "GENRE/Album/5/a.mp4", "aaaa")
	addFile(t, lib.Path, "GENRE/Album/5/b.MP4", "bb")     // extension case-insensitive
	addFile(t, lib.Path, "deep/1/2/3/4/5/c.mkv", "cc")    // nested
	addFile(t, lib.Path, "GENRE/notes.txt", "ignore")     // non-media
	addFile(t, lib.Path, ".Trash-1000/gone.mp4", "trash") // dot-dir skipped

	res, err := Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Found != 3 || res.Added != 3 || res.Purged != 0 {
		t.Fatalf("first scan: %+v", res)
	}
	if got := fileCount(t, s); got != 3 {
		t.Fatalf("db has %d files, want 3", got)
	}

	// Rescan with no changes.
	res, err = Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Found != 3 || res.Unchanged != 3 || res.Added != 0 {
		t.Fatalf("no-change rescan: %+v", res)
	}

	// Modify one file (content + mtime), remove another.
	p := addFile(t, lib.Path, "GENRE/Album/5/a.mp4", "aaaa-changed")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lib.Path, "deep/1/2/3/4/5/c.mkv")); err != nil {
		t.Fatal(err)
	}
	res, err = Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Found != 2 || res.Updated != 1 || res.Unchanged != 1 || res.Purged != 1 {
		t.Fatalf("modify/remove rescan: %+v", res)
	}
	if got := fileCount(t, s); got != 2 {
		t.Fatalf("db has %d files after purge, want 2", got)
	}

	// Library stats recorded.
	stats, err := s.LibraryStats(ctx)
	if err != nil || len(stats) != 1 {
		t.Fatalf("library stats: %v %+v", err, stats)
	}
	if stats[0].ID != lib.ID || stats[0].FileCount != 2 || stats[0].TotalSize == 0 {
		t.Fatalf("library stats: %+v", stats[0])
	}
}

// fileByPath returns the stored record for a library-relative path, or
// fails if it is missing.
func fileByPath(t *testing.T, s *db.Store, rel string) db.File {
	t.Helper()
	files, err := s.SearchFiles(context.Background(), "path = ?", []any{rel}, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("path %q: found %d records, want 1", rel, len(files))
	}
	return files[0]
}

func TestScanDetectsMove(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()

	// Two files; scan + metadata so each gets a stored content signature
	// (extraction fails on these non-media bytes, but the signature is
	// persisted regardless — exactly the path move detection relies on).
	addFile(t, lib.Path, "GENRE/Album/5/song.mp4", "unique-content-for-the-moved-file")
	addFile(t, lib.Path, "GENRE/Album/5/other.mp4", "a different file entirely")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 4}); err != nil {
		t.Fatal(err)
	}
	origID := fileByPath(t, s, "GENRE/Album/5/song.mp4").ID
	if origID == "" {
		t.Fatal("no id on scanned file")
	}

	// Move the file to a new folder (bytes unchanged) and rescan.
	from := filepath.Join(lib.Path, filepath.FromSlash("GENRE/Album/5/song.mp4"))
	to := filepath.Join(lib.Path, filepath.FromSlash("GENRE/Other/3/song.mp4"))
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}

	res, err := Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Moved != 1 || res.Added != 0 || res.Purged != 0 {
		t.Fatalf("move rescan: %+v (want Moved=1 Added=0 Purged=0)", res)
	}
	if got := fileCount(t, s); got != 2 {
		t.Fatalf("db has %d files after move, want 2", got)
	}
	moved := fileByPath(t, s, "GENRE/Other/3/song.mp4")
	if moved.ID != origID {
		t.Fatalf("moved file id = %q, want %q (id must survive a move)", moved.ID, origID)
	}
	// meta_mtime cleared so the metadata phase re-extracts at the new path.
	if moved.MetaMtime != nil {
		t.Fatalf("moved file meta_mtime = %v, want nil (should be pending)", *moved.MetaMtime)
	}
}

func TestScanNewFileWithDifferentContentIsNotAMove(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()

	addFile(t, lib.Path, "a/x.mp4", "original file content")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 4}); err != nil {
		t.Fatal(err)
	}

	// Remove the original and add an unrelated file elsewhere: different
	// bytes, so this is a genuine purge + add, not a move.
	if err := os.Remove(filepath.Join(lib.Path, filepath.FromSlash("a/x.mp4"))); err != nil {
		t.Fatal(err)
	}
	addFile(t, lib.Path, "b/y.mp4", "completely different content here")

	res, err := Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Moved != 0 || res.Added != 1 || res.Purged != 1 {
		t.Fatalf("unrelated add/remove: %+v (want Moved=0 Added=1 Purged=1)", res)
	}
}

func TestScanNotMounted(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()

	// Populate the index from a first scan, then take the library offline.
	addFile(t, lib.Path, "a.mp4", "aaaa")
	addFile(t, lib.Path, "b.mp4", "bbbb")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if got := fileCount(t, s); got != 2 {
		t.Fatalf("setup: got %d files, want 2", got)
	}

	// A missing base path returns ErrNotMounted and must never purge.
	lib.Path = filepath.Join(lib.Path, "nonexistent")
	if _, err := Scan(ctx, s, lib); !errors.Is(err, ErrNotMounted) {
		t.Fatalf("got %v, want ErrNotMounted", err)
	}
	if got := fileCount(t, s); got != 2 {
		t.Fatalf("offline scan must preserve records: got %d files, want 2", got)
	}
}

func TestScanPhotoExtensions(t *testing.T) {
	s, lib := testSetup(t)
	lib.Type = config.MediaTypePhoto
	addFile(t, lib.Path, "2025/IMG_1.jpg", "a")
	addFile(t, lib.Path, "2025/IMG_2.jpeg", "b")
	addFile(t, lib.Path, "2026/07 - Trip/IMG_3.HEIC", "c")
	addFile(t, lib.Path, "2026/clip.mp4", "not a photo")
	res, err := Scan(context.Background(), s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Found != 3 {
		t.Fatalf("photo scan found %d, want 3 (mp4 excluded): %+v", res.Found, res)
	}
}

func TestKindForExt(t *testing.T) {
	cases := []struct {
		name  string
		want  config.MediaType
		known bool
	}{
		{"a.mp4", config.MediaTypeVideo, true},
		{"a.MOV", config.MediaTypeVideo, true}, // case-insensitive
		{"a.m4v", config.MediaTypeVideo, true},
		{"a.heic", config.MediaTypePhoto, true},
		{"dir/IMG_1.JPEG", config.MediaTypePhoto, true},
		{"IMG_1234.CR2", config.MediaTypePhoto, true}, // camera RAW, case-insensitive
		{"IMG_1234.cr2", config.MediaTypePhoto, true},
		// m4a/m4b are MP4 containers but are audio, unlike m4v.
		{"a.m4a", config.MediaTypeAudio, true},
		{"a.m4b", config.MediaTypeAudio, true},
		{"a.flac", config.MediaTypeAudio, true},
		{"notes.txt", "", false},
		{"noext", "", false},
	}
	for _, c := range cases {
		got, known := KindForExt(c.name)
		if got != c.want || known != c.known {
			t.Errorf("KindForExt(%q) = %q,%v; want %q,%v", c.name, got, known, c.want, c.known)
		}
	}
}

func TestIsRawPhoto(t *testing.T) {
	cases := map[string]bool{
		"IMG_1234.CR2": true, // case-insensitive
		"IMG_1234.cr2": true,
		"a.jpg":        false,
		"a.heic":       false,
		"a.mp4":        false,
		"noext":        false,
	}
	for name, want := range cases {
		if got := IsRawPhoto(name); got != want {
			t.Errorf("IsRawPhoto(%q) = %v; want %v", name, got, want)
		}
	}
}

// A mixed library indexes every kind in one place, and each file records
// its own kind rather than the library's type.
func TestScanMixedLibraryRecordsPerFileKind(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	lib.Type = config.MediaTypeMixed
	addFile(t, lib.Path, "2026/IMG_1.HEIC", "a")
	addFile(t, lib.Path, "2026/IMG_2.jpg", "bb")
	addFile(t, lib.Path, "2026/IMG_3.mp4", "ccc")
	addFile(t, lib.Path, "2026/memo.m4a", "dddd")
	addFile(t, lib.Path, "2026/notes.txt", "ignored")

	res, err := Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Found != 4 {
		t.Fatalf("found %d, want 4 (txt excluded): %+v", res.Found, res)
	}

	files, err := s.SearchFiles(ctx, "", nil, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string, len(files))
	for _, f := range files {
		got[f.Path] = f.Type
	}
	want := map[string]string{
		"2026/IMG_1.HEIC": "photo",
		"2026/IMG_2.jpg":  "photo",
		"2026/IMG_3.mp4":  "video",
		"2026/memo.m4a":   "audio",
	}
	for path, wantKind := range want {
		if got[path] != wantKind {
			t.Errorf("%s type = %q, want %q", path, got[path], wantKind)
		}
	}
}

// Narrowing a mixed library to a single-kind type purges what the walk no
// longer admits — the documented consequence of changing a library's type.
func TestScanNarrowingTypePurgesOtherKinds(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	lib.Type = config.MediaTypeMixed
	addFile(t, lib.Path, "IMG_1.jpg", "a")
	addFile(t, lib.Path, "IMG_2.mp4", "bb")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	if n := fileCount(t, s); n != 2 {
		t.Fatalf("mixed scan indexed %d files, want 2", n)
	}

	lib.Type = config.MediaTypeVideo
	res, err := Scan(ctx, s, lib)
	if err != nil {
		t.Fatal(err)
	}
	if res.Purged != 1 || fileCount(t, s) != 1 {
		t.Fatalf("after narrowing: purged %d, %d files remain; want 1 and 1", res.Purged, fileCount(t, s))
	}
}

func TestScanRelPathsUseSlashes(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "Mixed Case - Dir_x!/file name.mp4", "x")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	files, err := s.SearchFiles(ctx, "", nil, "", 0, 0)
	if err != nil || len(files) != 1 {
		t.Fatalf("search: %v len=%d", err, len(files))
	}
	if files[0].Path != "Mixed Case - Dir_x!/file name.mp4" {
		t.Fatalf("path = %q", files[0].Path)
	}
}
