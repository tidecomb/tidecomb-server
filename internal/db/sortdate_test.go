package db

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// sort_date on a database that predates it, and the value it computes.
//
// The column is the whole of the date sort's fallback (TC-0142), so what it
// holds for each shape of date is pinned here, against rows written before the
// column existed: the upgrade is a guarded ALTER, so they must light up with no
// rescan.
func TestOpenUpgradesSortDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TRIGGER IF EXISTS files_ai", "DROP TRIGGER IF EXISTS files_ad",
		"DROP TRIGGER IF EXISTS files_au", "DROP TABLE IF EXISTS files_fts",
		"DROP TABLE IF EXISTS files", oldFilesSchemaSQL,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if columnSet(t, s, "files")["sort_date"] {
		t.Fatal("precondition: the old schema must not have sort_date")
	}
	// 1700000000 is 2023-11-14 22:13:20 UTC.
	docs := map[string]string{
		"full":      `{"library":"l","path":"a","date":"2023-06-15 18:30:00","mtime":1700000000}`,
		"year":      `{"library":"l","path":"b","date":"2023","mtime":1700000000}`,
		"yearmonth": `{"library":"l","path":"c","date":"2023-06","mtime":1700000000}`,
		"undated":   `{"library":"l","path":"d","mtime":1700000000}`,
		"empty":     `{"library":"l","path":"e","date":"","mtime":1700000000}`,
		"neither":   `{"library":"l","path":"f"}`,
		"zeromtime": `{"library":"l","path":"g","mtime":0}`,
	}
	for id, doc := range docs {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO files(id, doc) VALUES(?, json(?))`, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()
	if !columnSet(t, s2, "files")["sort_date"] {
		t.Fatal("sort_date missing after upgrade")
	}

	want := map[string]string{
		"full":      "2023-06-15 18:30:00", // the tag wins, timestamp kept
		"year":      "2023-01-01",          // a year is a date: padded, never the mtime
		"yearmonth": "2023-06-01",
		"undated":   "2023-11-14 22:13:20", // only a missing tag falls back to mtime
		"empty":     "2023-11-14 22:13:20", // an empty tag is a missing one
		"neither":   "",                    // NULL: sorts last
		"zeromtime": "",                    // an unset mtime is not 1970
	}
	for id, w := range want {
		var got *string
		if err := s2.db.QueryRowContext(ctx, "SELECT sort_date FROM files WHERE id = ?", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		switch {
		case w == "" && got != nil:
			t.Errorf("%s: sort_date = %q, want NULL", id, *got)
		case w != "" && (got == nil || *got != w):
			t.Errorf("%s: sort_date = %v, want %q", id, got, w)
		}
	}
}

// The library-scoped sort index must not take the "needs location" filter's
// plan from idx_files_no_gps on a database that GAINS it, which is every
// upgrade: both match "library = ?", and with no statistics SQLite takes the
// index created later. Open therefore analyzes when it creates the index.
//
// The size matters: with two rows the planner agrees by luck. This builds an
// old database of 20,000 rows (a third of them in the library asked about),
// drops the index as an upgrade would find it, and reopens.
func TestOpenAnalyzesWhenTheSortIndexIsAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "up.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		lib := []string{"pics", "music", "vids"}[i%3]
		gps := ""
		if i%2 == 0 {
			gps = `,"gps":{"type":"Point","coordinates":[10.5,20.5]}`
		}
		doc := fmt.Sprintf(`{"library":"%s","path":"d%d/f%d.jpg","type":"photo","size":%d,"mtime":%d,"genre":"g%d","rating":%d%s}`,
			lib, i%300, i, i, 1500000000+i*60, i%40, i%6, gps)
		if _, err := tx.ExecContext(ctx, `INSERT INTO files(id, doc) VALUES(?, json(?))`, fmt.Sprintf("%024d", i), doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The pre-upgrade shape: no library sort index, and no statistics.
	for _, stmt := range []string{"DROP INDEX idx_files_lib_sortdate", "DROP TABLE IF EXISTS sqlite_stat1"} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	assertUsesIndex(t, s2, "idx_files_no_gps",
		"SELECT id FROM files WHERE library = ? AND gps_lat IS NULL", "pics")
	assertUsesIndex(t, s2, "idx_files_lib_sortdate",
		"SELECT id FROM files WHERE library IN ('pics') ORDER BY sort_date DESC NULLS LAST, mtime DESC NULLS LAST, library, path LIMIT 100")
	assertUsesIndex(t, s2, "idx_files_lib_genre",
		"SELECT id FROM files WHERE library = 'pics' AND genre = 'g3'")
	assertUsesIndex(t, s2, "idx_files_lib_rating",
		"SELECT id FROM files WHERE library = 'pics' AND rating >= 4 ORDER BY library, path LIMIT 100")
}
