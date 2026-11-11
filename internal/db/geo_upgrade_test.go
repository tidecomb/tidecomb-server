package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// The GPS columns and their index, on a database that predates both.
//
// This is TestOpenUpgradesDerivedColumns applied to the 2026-08-25 promotion
// of gps_lat/gps_lon. It is a separate case rather than another column added
// to that one because it also asserts the *index*, which nothing in this repo
// has ever checked — and the index is the half with a trap all of its own.
func TestOpenUpgradesGeoColumnsAndIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// The pre-upgrade shape: the historic table, which carries neither the
	// columns nor the index.
	for _, stmt := range []string{
		"DROP TRIGGER IF EXISTS files_ai", "DROP TRIGGER IF EXISTS files_ad",
		"DROP TRIGGER IF EXISTS files_au", "DROP TABLE IF EXISTS files_fts",
		"DROP INDEX IF EXISTS idx_files_gps",
		"DROP TABLE IF EXISTS files", oldFilesSchemaSQL,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the old schema (%s): %v", stmt, err)
		}
	}
	if cols := columnSet(t, s, "files"); cols["gps_lat"] || cols["gps_lon"] {
		t.Fatal("precondition: the old schema must not have the geo columns")
	}
	// A geotagged document written before the columns existed. The whole
	// point of a generated column is that this row lights up for free.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO files(id, doc) VALUES('geo1', json('{"library":"pics","path":"havana.jpg","type":"photo",`+
			`"gps":{"type":"Point","coordinates":[-82.3666,23.1136]}}'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO files(id, doc) VALUES('nogeo', json('{"library":"pics","path":"plain.jpg","type":"photo"}'))`,
	); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening an old database: %v", err)
	}
	defer s2.Close()

	cols := columnSet(t, s2, "files")
	for _, want := range []string{"gps_lat", "gps_lon"} {
		if !cols[want] {
			t.Errorf("column %q missing after upgrade", want)
		}
	}

	// Computed from the document already stored, with no rescan — which is
	// why this promotion is an ALTER rather than a schemaVersion bump.
	var lat, lon float64
	if err := s2.db.QueryRowContext(ctx,
		"SELECT gps_lat, gps_lon FROM files WHERE id = 'geo1'").Scan(&lat, &lon); err != nil {
		t.Fatalf("reading the promoted columns: %v", err)
	}
	// GeoJSON stores [lon, lat]. Transposing them would leave every query
	// working and every answer wrong, so this asserts them by name.
	if lat != 23.1136 {
		t.Errorf("gps_lat = %v, want 23.1136 (coordinates[1])", lat)
	}
	if lon != -82.3666 {
		t.Errorf("gps_lon = %v, want -82.3666 (coordinates[0])", lon)
	}

	// An un-geotagged row reads NULL, which is what makes a BETWEEN predicate
	// exclude it and what keeps it out of the partial index.
	var n int
	if err := s2.db.QueryRowContext(ctx,
		"SELECT count(*) FROM files WHERE gps_lat IS NULL").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("rows with no coordinates: %d, want 1", n)
	}

	assertUsesIndex(t, s2, "idx_files_gps",
		"SELECT id FROM files WHERE gps_lat IS NOT NULL AND gps_lon BETWEEN ? AND ? AND gps_lat BETWEEN ? AND ?",
		-83.0, -81.0, 22.0, 24.0)

	// ⚠️ The complement needs its own index and cannot borrow that one: a
	// partial index built WHERE gps_lat IS NOT NULL can never serve a query
	// asking IS NULL, because SQLite only uses a partial index when the
	// query's WHERE implies the index's predicate. This is the assertion that
	// would have caught the gap when the columns were first promoted — the
	// bounding box got faster, "which files still have no location?" did not,
	// and nothing said so. See idx_files_no_gps in schema.go.
	assertUsesIndex(t, s2, "idx_files_no_gps",
		"SELECT id FROM files WHERE library = ? AND gps_lat IS NULL", "pics")

	// Idempotent: a third open must not try to re-add either.
	s2.Close()
	s3, err := Open(path)
	if err != nil {
		t.Fatalf("third open: %v", err)
	}
	s3.Close()
}

// assertUsesIndex fails unless SQLite's query plan reaches for the named index.
//
// **Nothing in this repo checked this before**, and it is precisely the trap
// lateDerivedIndexSQL was invented for: a database predating a new generated
// column would take the ALTER and never the index, so the query it was added
// for is fast on a fresh test database and a full scan on the one that
// actually holds the user's library. A column-existence assertion cannot see
// that; only the plan can.
func assertUsesIndex(t *testing.T, s *Store, index, query string, args ...any) {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explaining %q: %v", query, err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail)
		plan.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), index) {
		t.Errorf("query did not use %s -- it is scanning.\nplan:\n%s", index, plan.String())
	}
}
