package db

import (
	"context"
	"path/filepath"
	"sort"
	"testing"
)

// fileKeywords reads the derived keyword index for one file id.
func fileKeywords(t *testing.T, s *Store, id string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT keyword FROM file_keywords WHERE file_id = ? ORDER BY keyword`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kw string
		if err := rows.Scan(&kw); err != nil {
			t.Fatal(err)
		}
		out = append(out, kw)
	}
	return out
}

// TestKeywordIndexTriggers verifies that the file_keywords junction table is
// kept in sync with doc.keywords by the insert/update/delete triggers.
func TestKeywordIndexTriggers(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	id := NewID()

	if err := s.PutFile(ctx, File{ID: id, Library: "clips", Path: "a.mp4",
		Type: "video", Keywords: []string{"game", "screenshot"}}); err != nil {
		t.Fatal(err)
	}
	if got := fileKeywords(t, s, id); !equalStrings(got, []string{"game", "screenshot"}) {
		t.Fatalf("after insert: %v", got)
	}

	// An update that rewrites the keywords array replaces the index rows.
	if err := s.ApplyPatches(ctx, []Patch{{ID: id, Set: map[string]any{"keywords": []string{"vacation"}}}}); err != nil {
		t.Fatal(err)
	}
	if got := fileKeywords(t, s, id); !equalStrings(got, []string{"vacation"}) {
		t.Fatalf("after update: %v", got)
	}

	// Clearing the array (unset) empties the index for the file.
	if err := s.ApplyPatches(ctx, []Patch{{ID: id, Unset: []string{"keywords"}}}); err != nil {
		t.Fatal(err)
	}
	if got := fileKeywords(t, s, id); len(got) != 0 {
		t.Fatalf("after clear: %v", got)
	}

	// Deleting the file removes its index rows.
	if err := s.ApplyPatches(ctx, []Patch{{ID: id, Set: map[string]any{"keywords": []string{"game"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if got := fileKeywords(t, s, id); len(got) != 0 {
		t.Fatalf("after delete: %v", got)
	}
}

// TestKeywordIndexRebuiltOnReshape covers the schemaVersion-bump path: the
// keyword index is torn down and rebuilt with the files table, so it must be
// repopulated from the carried-over documents (the triggers only maintain it
// going forward).
func TestKeywordIndexRebuiltOnReshape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bump.db")
	ctx := context.Background()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id := "keepme0000000000000000aa"
	if err := s.PutFile(ctx, File{ID: id, Library: "clips", Path: "a.mp4",
		Type: "video", Keywords: []string{"game", "screenshot"}}); err != nil {
		t.Fatal(err)
	}
	// Force the bump path on next open.
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopening after a version change: %v", err)
	}
	defer s2.Close()

	if got := fileKeywords(t, s2, id); !equalStrings(got, []string{"game", "screenshot"}) {
		t.Fatalf("keyword index not rebuilt on reshape: %v", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
