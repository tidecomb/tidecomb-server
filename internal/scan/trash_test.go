package scan

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// TestScanIgnoresTrashedFile is the invariant the delete action rests on:
// a file moved into the library's own trash is not indexed again.
//
// The second assertion is the one that earns its keep. A trashed file keeps
// its old csig, so if the walk ever saw it, reconcileMoves would match it
// against its own replacement and rewrite that record onto the trash path —
// the record would survive rather than being purged, and point at
// .mm-trash. Counting files alone would not catch that.
func TestScanIgnoresTrashedFile(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "clips/a.mp4", "aaaa")

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if n := fileCount(t, s); n != 1 {
		t.Fatalf("after first scan: %d files, want 1", n)
	}

	if _, err := trash.Retire(lib.Path, filepath.Join(lib.Path, "clips", "a.mp4")); err != nil {
		t.Fatalf("retire: %v", err)
	}

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if n := fileCount(t, s); n != 0 {
		t.Errorf("after trashing: %d files, want 0", n)
	}
	for _, f := range allFiles(t, s) {
		if strings.HasPrefix(f.Path, trash.Dir) {
			t.Errorf("a record was rewritten onto the trash path: %s", f.Path)
		}
	}
}

// TestScanIgnoresPreexistingTrash covers the plain case: trash contents are
// never picked up, even by a first scan that has no prior records.
func TestScanIgnoresPreexistingTrash(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "clips/keep.mp4", "keep")
	addFile(t, lib.Path, trash.Dir+"/clips/gone.mp4", "gone")

	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := fileCount(t, s); n != 1 {
		t.Errorf("%d files indexed, want only the one outside the trash", n)
	}
}

func allFiles(t *testing.T, s *db.Store) []db.File {
	t.Helper()
	files, err := s.SearchFiles(context.Background(), "", nil, "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	return files
}
