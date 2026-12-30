package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

func TestLibraryCRUD(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	lib := config.Library{ID: "clips", Name: "Clips", Path: "/media/clips", Type: config.MediaTypeVideo,
		Columns: []string{"rating", "title", "path"}, DefaultView: "grid",
		DefaultSort: "rating", DefaultSortDir: "desc", ConvertQuality: "high",
		HoverPreview: true, HoverPreviewFrames: 8, HoverPreviewWidth: 480, HoverPreviewIntervalMS: 2000,
		ChapterThumbnails: true, ChapterThumbnailOffset: 7}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	// Duplicate id is a unique violation.
	if err := s.CreateLibrary(ctx, &config.Library{ID: "clips", Name: "Dup", Path: "/x", Type: config.MediaTypeVideo}); !IsUniqueViolation(err) {
		t.Fatalf("duplicate id: got %v, want unique violation", err)
	}

	got, err := s.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Clips" || got.Path != "/media/clips" || got.Type != config.MediaTypeVideo ||
		len(got.Columns) != 3 || got.Columns[0] != "rating" || got.DefaultView != "grid" ||
		got.DefaultSort != "rating" || got.DefaultSortDir != "desc" || got.ConvertQuality != "high" ||
		!got.HoverPreview || got.HoverPreviewFrames != 8 || got.HoverPreviewWidth != 480 || got.HoverPreviewIntervalMS != 2000 ||
		!got.ChapterThumbnails || got.ChapterThumbnailOffset != 7 {
		t.Fatalf("GetLibrary: %+v", got)
	}

	// Update config; stats are managed separately.
	got.Name = "Movie Clips"
	got.Structure = "{genre}/{title}"
	got.Columns = nil       // clearing columns falls back to the per-type default
	got.DefaultView = ""    // clearing view falls back to the per-type default
	got.DefaultSort = ""    // clearing the sort falls back to the server default order
	got.DefaultSortDir = "" // and its direction
	got.ConvertQuality = "" // clearing the preset falls back to medium
	got.HoverPreview = false
	got.HoverPreviewFrames, got.HoverPreviewWidth, got.HoverPreviewIntervalMS = 0, 0, 0 // back to the built-ins
	got.ChapterThumbnails, got.ChapterThumbnailOffset = false, 0
	if err := s.SaveLibrary(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLibraryStats(ctx, Library{ID: "clips", FileCount: 7, TotalSize: 999}); err != nil {
		t.Fatal(err)
	}

	got, _ = s.GetLibrary(ctx, "clips")
	if got.Name != "Movie Clips" || got.Structure != "{genre}/{title}" || len(got.Columns) != 0 ||
		got.DefaultView != "" || got.DefaultSort != "" || got.DefaultSortDir != "" || got.ConvertQuality != "" ||
		got.HoverPreview || got.HoverPreviewFrames != 0 || got.HoverPreviewWidth != 0 || got.HoverPreviewIntervalMS != 0 ||
		got.ChapterThumbnails || got.ChapterThumbnailOffset != 0 {
		t.Fatalf("after save: %+v", got)
	}
	stats, err := s.LibraryStats(ctx)
	if err != nil || len(stats) != 1 || stats[0].FileCount != 7 || stats[0].TotalSize != 999 {
		t.Fatalf("stats: %v %+v", err, stats)
	}

	libs, err := s.ListLibraries(ctx)
	if err != nil || len(libs) != 1 || libs[0].ID != "clips" {
		t.Fatalf("ListLibraries: %v %+v", err, libs)
	}

	if _, err := s.GetLibrary(ctx, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing library: got %v, want ErrNoRows", err)
	}
}

func TestDeleteLibraryPurgesFiles(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.CreateLibrary(ctx, &config.Library{ID: "clips", Name: "Clips", Path: "/m", Type: config.MediaTypeVideo}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutFile(ctx, File{ID: NewID(), Library: "clips", Path: "a.mp4", Type: "video", Size: 1, Mtime: 1, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLibrary(ctx, "clips"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetLibrary(ctx, "clips"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("library should be gone: %v", err)
	}
	n, err := s.CountFiles(ctx, "", nil)
	if err != nil || n != 0 {
		t.Fatalf("files should be purged: %d %v", n, err)
	}
}

// TestLegacyLibrariesReconcile verifies that opening a database whose
// libraries table predates the config columns (stats-only) recreates the
// table with the new shape without disturbing users.
func TestLegacyLibrariesReconcile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Seed a user (control-plane state that must survive) and replace the
	// libraries table with the old stats-only shape holding a row.
	if err := s.CreateUser(ctx, &User{Username: "admin", PasswordHash: []byte("x"), Admin: true, CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE libraries;
		CREATE TABLE libraries (
		  id TEXT PRIMARY KEY, name TEXT NOT NULL,
		  file_count INTEGER NOT NULL DEFAULT 0,
		  total_size INTEGER NOT NULL DEFAULT 0,
		  last_scan INTEGER);
		INSERT INTO libraries(id, name, file_count) VALUES('old','Old',5);`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Reopen: reconciliation should recreate libraries with the new shape.
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	// The legacy stats row is gone (table was recreated) but a config
	// insert now succeeds against the new shape.
	if err := s2.CreateLibrary(ctx, &config.Library{ID: "new", Name: "New", Path: "/m", Type: config.MediaTypeVideo}); err != nil {
		t.Fatalf("CreateLibrary after reconcile: %v", err)
	}
	// Users survived.
	if _, err := s2.GetUserByUsername(ctx, "admin"); err != nil {
		t.Fatalf("user should survive reconcile: %v", err)
	}
}

// TestColumnsColumnAdded verifies that opening a database whose libraries
// table has the config shape but predates the `columns` column adds the
// column in place (ALTER TABLE) without dropping the existing rows.
func TestColumnsColumnAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "precolumns.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Replace libraries with the pre-columns config shape (has path, no
	// columns) and seed a row.
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE libraries;
		CREATE TABLE libraries (
		  id TEXT PRIMARY KEY, name TEXT NOT NULL,
		  path TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
		  structure TEXT NOT NULL DEFAULT '', removable INTEGER NOT NULL DEFAULT 0,
		  file_count INTEGER NOT NULL DEFAULT 0, total_size INTEGER NOT NULL DEFAULT 0,
		  last_scan INTEGER);
		INSERT INTO libraries(id, name, path, type) VALUES('clips','Clips','/m','video');`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Reopen: reconciliation should ALTER the table to add `columns`,
	// preserving the existing row.
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	got, err := s2.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatalf("row should survive column migration: %v", err)
	}
	if got.Name != "Clips" || len(got.Columns) != 0 {
		t.Fatalf("after migration: %+v", got)
	}
	// The added column is writable.
	got.Columns = []string{"rating", "path"}
	if err := s2.SaveLibrary(ctx, got); err != nil {
		t.Fatalf("SaveLibrary after migration: %v", err)
	}
	got, _ = s2.GetLibrary(ctx, "clips")
	if len(got.Columns) != 2 {
		t.Fatalf("columns not persisted after migration: %+v", got)
	}
}

// TestHoverPreviewColumnsAdded verifies that opening a database whose
// libraries table predates the four hover-preview columns adds them in
// place, and that hover_preview backfills to 1 (on) for the pre-existing
// row — matching what a newly created library gets, per the decision that
// an upgrade must not leave old and new libraries disagreeing about the
// default. The other three backfill to 0 (built-in), same as thumb_time.
func TestHoverPreviewColumnsAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prehover.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Replace libraries with the pre-hover-preview config shape (has
	// thumb_time/embed_default_thumbnail, no hover_preview*) and seed a row.
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE libraries;
		CREATE TABLE libraries (
		  id TEXT PRIMARY KEY, name TEXT NOT NULL,
		  path TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
		  structure TEXT NOT NULL DEFAULT '', columns TEXT NOT NULL DEFAULT '',
		  thumb_time REAL NOT NULL DEFAULT 0,
		  embed_default_thumbnail INTEGER NOT NULL DEFAULT 0,
		  file_count INTEGER NOT NULL DEFAULT 0, total_size INTEGER NOT NULL DEFAULT 0,
		  last_scan INTEGER);
		INSERT INTO libraries(id, name, path, type) VALUES('clips','Clips','/m','video');`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Reopen: reconciliation should ALTER the table to add the four
	// columns, preserving the existing row.
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	got, err := s2.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatalf("row should survive column migration: %v", err)
	}
	if !got.HoverPreview {
		t.Errorf("pre-existing library should backfill hover_preview to on, got %+v", got)
	}
	if got.HoverPreviewFrames != 0 || got.HoverPreviewWidth != 0 || got.HoverPreviewIntervalMS != 0 {
		t.Errorf("pre-existing library should backfill the other three to 0 (built-in), got %+v", got)
	}
	if !got.HoverPreviewEnabled() {
		t.Errorf("resolver should report enabled for a video library after migration: %+v", got)
	}
}

// TestChapterThumbnailColumnDefaults: a row that never named the chapter
// thumbnail columns reads as on with the default offset, both in a freshly
// created table and in one upgraded in place, and an offset of 0 saved
// afterwards survives a reopen rather than turning back into the default.
func TestChapterThumbnailColumnDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prechapter.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(s *Store, when string) *config.Library {
		t.Helper()
		got, err := s.GetLibrary(ctx, "clips")
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if !got.ChapterThumbnails || got.ChapterThumbnailOffset != config.DefaultChapterThumbnailOffset {
			t.Errorf("%s: got on=%v offset=%d, want on with offset %d", when,
				got.ChapterThumbnails, got.ChapterThumbnailOffset, config.DefaultChapterThumbnailOffset)
		}
		return got
	}
	if _, err := s.DB().ExecContext(ctx,
		"INSERT INTO libraries(id, name, path, type) VALUES('clips','Clips','/m','video')"); err != nil {
		t.Fatal(err)
	}
	check(s, "new database")

	// Back to the shape before the columns existed, then reopen.
	if _, err := s.DB().ExecContext(ctx, `
		ALTER TABLE libraries DROP COLUMN chapter_thumbnails;
		ALTER TABLE libraries DROP COLUMN chapter_thumbnail_offset;`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	got := check(s, "upgraded database")

	got.ChapterThumbnailOffset = 0
	if err := s.SaveLibrary(ctx, got); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err = s.GetLibrary(ctx, "clips"); err != nil || got.ChapterThumbnailOffset != 0 {
		t.Errorf("offset 0 after reopen: got %+v, %v", got, err)
	}
}

// TestLibraryColumnMigrations verifies both directions of the guarded
// libraries ALTERs against one legacy table: convert_quality is added, and
// the retired convert_mov is dropped. It matters because `libraries` is
// control-plane state — unlike the derived index it is never rebuilt from a
// version bump, so an existing deployment only ever changes shape this way,
// and getting it wrong means every scan fails on an unknown column.
func TestLibraryColumnMigrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prequality.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// The shape shipped before convert_quality: has convert_mov, not the
	// preset. Opting the row in to the retired sweep exercises the drop.
	if _, err := s.DB().ExecContext(ctx, `
		DROP TABLE libraries;
		CREATE TABLE libraries (
		  id TEXT PRIMARY KEY, name TEXT NOT NULL,
		  path TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT '',
		  structure TEXT NOT NULL DEFAULT '', columns TEXT NOT NULL DEFAULT '',
		  default_view TEXT NOT NULL DEFAULT '', convert_mov INTEGER NOT NULL DEFAULT 0,
		  file_count INTEGER NOT NULL DEFAULT 0, total_size INTEGER NOT NULL DEFAULT 0,
		  last_scan INTEGER);
		INSERT INTO libraries(id, name, path, type, convert_mov)
		  VALUES('clips','Clips','/m','video',1);`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	got, err := s2.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatalf("row should survive the column migration: %v", err)
	}
	// The retired option's column is gone rather than left behind holding a
	// stale 1, which would read as a library still opted in to a behavior
	// that no longer exists.
	if hasColumn(t, s2, "libraries", "convert_mov") {
		t.Error("convert_mov should have been dropped by the migration")
	}
	// The new column defaults empty, which means "use the default preset"
	// rather than an invalid value.
	if got.ConvertQuality != "" {
		t.Errorf("convert_quality = %q, want empty on an upgraded row", got.ConvertQuality)
	}
	got.ConvertQuality = "high"
	if err := s2.SaveLibrary(ctx, got); err != nil {
		t.Fatalf("SaveLibrary after migration: %v", err)
	}
	if got, _ = s2.GetLibrary(ctx, "clips"); got.ConvertQuality != "high" {
		t.Fatalf("convert_quality not persisted: %+v", got)
	}
}

// hasColumn reports whether a table currently has a column of that name.
func hasColumn(t *testing.T, s *Store, table, column string) bool {
	t.Helper()
	rows, err := s.DB().QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid, name, ctype string
			notNull, pk      int
			dflt             any
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return false
}

// A change made without a scan keeps the library's counts current, in both
// libraries for a cross-library move, and PutFile over an existing path
// does not count it twice.
func TestLibraryCountsFollowIndexChanges(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		lib := config.Library{ID: id, Name: id, Path: "/media/" + id, Type: config.MediaTypePhoto}
		if err := s.CreateLibrary(ctx, &lib); err != nil {
			t.Fatal(err)
		}
	}
	counts := func(id string) (int64, int64) {
		t.Helper()
		st, err := s.LibraryStats(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range st {
			if l.ID == id {
				return l.FileCount, l.TotalSize
			}
		}
		t.Fatalf("no library %s", id)
		return 0, 0
	}
	check := func(id string, files, bytes int64) {
		t.Helper()
		if f, b := counts(id); f != files || b != bytes {
			t.Fatalf("%s = %d files, %d bytes; want %d, %d", id, f, b, files, bytes)
		}
	}
	for i, size := range []int64{100, 250} {
		if err := s.PutFile(ctx, File{ID: string(rune('x' + i)), Library: "a", Path: string(rune('p'+i)) + ".jpg", Type: "photo", Size: size}); err != nil {
			t.Fatal(err)
		}
	}
	check("a", 2, 350)
	// The same path again replaces the row.
	if err := s.PutFile(ctx, File{Library: "a", Path: "p.jpg", Type: "photo", Size: 120}); err != nil {
		t.Fatal(err)
	}
	check("a", 2, 370)

	if err := s.MoveFileTo(ctx, "b", "y", "q.jpg", 250, 1); err != nil {
		t.Fatal(err)
	}
	check("a", 1, 120)
	check("b", 1, 250)

	if ok, err := s.DeleteFile(ctx, "b", "y"); err != nil || !ok {
		t.Fatalf("DeleteFile: %v %v", ok, err)
	}
	check("b", 0, 0)
}
