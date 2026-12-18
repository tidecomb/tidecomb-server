package db

import (
	"context"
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
