package db

import (
	"context"
	"fmt"
	"testing"
)

// TestFileIDsByPaths covers the batch path→id lookup used to rejoin
// filesystem-discovered files (internal/similar) to the index: it is scoped
// to one library, absent paths are simply missing from the map rather than
// an error, and the ids match what a single-path lookup returns.
func TestFileIDsByPaths(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{Library: "photos", Path: "2024/a.jpg", Type: "photo", Mtime: 1, Size: 10},
		{Library: "photos", Path: "2024/b.jpg", Type: "photo", Mtime: 2, Size: 20},
		// Same relative path in another library: the lookup must not
		// return this one when asked about "photos".
		{Library: "mixed", Path: "2024/a.jpg", Type: "photo", Mtime: 3, Size: 30},
	})

	got, err := s.FileIDsByPaths(ctx, "photos", []string{"2024/a.jpg", "2024/b.jpg", "2024/missing.jpg"})
	if err != nil {
		t.Fatalf("FileIDsByPaths: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d ids, want 2: %v", len(got), got)
	}
	if _, ok := got["2024/missing.jpg"]; ok {
		t.Error("an unindexed path must be absent, not present with an empty id")
	}

	// Cross-check against the single-path method, and confirm the other
	// library's identically-named file was not returned.
	wantA, ok, err := s.FileIDByPath(ctx, "photos", "2024/a.jpg")
	if err != nil || !ok {
		t.Fatalf("FileIDByPath: %v (found %v)", err, ok)
	}
	if got["2024/a.jpg"] != wantA {
		t.Errorf("id = %q, want %q", got["2024/a.jpg"], wantA)
	}
	otherA, _, err := s.FileIDByPath(ctx, "mixed", "2024/a.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if got["2024/a.jpg"] == otherA {
		t.Error("returned the other library's file for the same relative path")
	}
}

func TestFileIDsByPathsEmpty(t *testing.T) {
	s := openTest(t)
	got, err := s.FileIDsByPaths(context.Background(), "photos", nil)
	if err != nil {
		t.Fatalf("FileIDsByPaths: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d ids, want 0", len(got))
	}
}

// More paths than fit in one IN (...) clause: SQLite has a compiled limit on
// bound variables, so the query is chunked. A result set spanning the chunk
// boundary must come back whole.
func TestFileIDsByPathsChunks(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	const n = pathLookupChunk*2 + 7
	files := make([]File, 0, n)
	paths := make([]string, 0, n)
	for i := range n {
		p := fmt.Sprintf("bulk/%04d.jpg", i)
		files = append(files, File{Library: "photos", Path: p, Type: "photo", Mtime: int64(i + 1), Size: 10})
		paths = append(paths, p)
	}
	seed(t, s, files)

	got, err := s.FileIDsByPaths(ctx, "photos", paths)
	if err != nil {
		t.Fatalf("FileIDsByPaths: %v", err)
	}
	if len(got) != n {
		t.Fatalf("got %d ids, want %d", len(got), n)
	}
	seen := make(map[string]bool, n)
	for p, id := range got {
		if id == "" {
			t.Fatalf("empty id for %s", p)
		}
		if seen[id] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = true
	}
}
