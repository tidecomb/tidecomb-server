package db

import (
	"context"
	"path/filepath"
	"testing"
)

// The has_chapters/has_subtitles columns and their indexes, on a database
// that predates both — TestOpenUpgradesGeoColumnsAndIndex's shape, applied
// to the 2026-09-04 presence-filter addition. oldFilesSchemaSQL already
// predates gps_lat/gps_lon too, so it is reused as-is: no newer "old"
// fixture is needed just because these columns arrived after GPS did.
func TestOpenUpgradesSubtitleColumnsAndIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TRIGGER IF EXISTS files_ai", "DROP TRIGGER IF EXISTS files_ad",
		"DROP TRIGGER IF EXISTS files_au", "DROP TABLE IF EXISTS files_fts",
		"DROP INDEX IF EXISTS idx_files_has_chapters",
		"DROP INDEX IF EXISTS idx_files_has_subtitles",
		"DROP TABLE IF EXISTS files", oldFilesSchemaSQL,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "files"); cols["has_chapters"] || cols["has_subtitles"] {
		t.Fatal("precondition: the old schema must not have the new columns")
	}
	// Written before the columns existed: one file with a chapter list, one
	// with a subtitle track (audio side, to prove has_subtitles checks both
	// doc.video and doc.audio), one with neither. The whole point of a
	// generated column is that all three light up for free on next open.
	for id, doc := range map[string]string{
		"chaptered": `{"library":"vids","path":"movie.mp4","type":"video",
			"video":{"chapters":[{"start":0},{"start":120,"title":"Part 2"}]}}`,
		"subtitled": `{"library":"vids","path":"lecture.m4a","type":"audio",
			"audio":{"subtitles":[{"index":0,"language":"eng","ours":true}]}}`,
		"plain": `{"library":"vids","path":"clip.mp4","type":"video"}`,
	} {
		if _, err := s.db.ExecContext(ctx,
			"INSERT INTO files(id, doc) VALUES(?, json(?))", id, doc); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	cols := columnSet(t, s2, "files")
	for _, want := range []string{"has_chapters", "has_subtitles"} {
		if !cols[want] {
			t.Errorf("column %q missing after upgrade", want)
		}
	}

	cases := []struct {
		id                          string
		wantChapters, wantSubtitles bool
	}{
		{"chaptered", true, false},
		{"subtitled", false, true},
		{"plain", false, false},
	}
	for _, c := range cases {
		var hc, hs int
		if err := s2.db.QueryRowContext(ctx,
			"SELECT has_chapters, has_subtitles FROM files WHERE id = ?", c.id).Scan(&hc, &hs); err != nil {
			t.Fatalf("%s: reading promoted columns: %v", c.id, err)
		}
		if (hc == 1) != c.wantChapters {
			t.Errorf("%s: has_chapters = %d, want %v", c.id, hc, c.wantChapters)
		}
		if (hs == 1) != c.wantSubtitles {
			t.Errorf("%s: has_subtitles = %d, want %v", c.id, hs, c.wantSubtitles)
		}
	}

	assertUsesIndex(t, s2, "idx_files_has_chapters",
		"SELECT id FROM files WHERE library = ? AND has_chapters = 1", "vids")
	assertUsesIndex(t, s2, "idx_files_has_subtitles",
		"SELECT id FROM files WHERE library = ? AND has_subtitles = 1", "vids")

	// Idempotent: a third open must not try to re-add either.
	s2.Close()
	s3, err := Open(path)
	if err != nil {
		t.Fatalf("third open: %v", err)
	}
	s3.Close()
}
