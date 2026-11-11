package db

import (
	"context"
	"testing"
)

// PutFile upserts on (library, path), which is not the primary key. The
// row's id column cannot change, so the document it stores must adopt that
// id rather than carrying the caller's — otherwise doc.id and the column
// disagree, and every collection membership, event row and cache key is
// keyed on the column.
//
// This is reachable now that ingest calls PutFile: a scan that indexes a
// just-placed upload before the commit writes its own record is exactly the
// second write. The ingest gate makes that race rare; this makes it benign.
func TestPutFileConflictKeepsRowID(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	first := File{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", Library: "clips", Path: "x.mp4",
		Type: "video", Size: 1, Mtime: 1, LastSeen: 1}
	if err := s.PutFile(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := File{ID: "bbbbbbbbbbbbbbbbbbbbbbbb", Library: "clips", Path: "x.mp4",
		Type: "video", Size: 2, Mtime: 2, LastSeen: 2}
	if err := s.PutFile(ctx, second); err != nil {
		t.Fatal(err)
	}
	var col, inDoc string
	if err := s.db.QueryRowContext(ctx,
		`SELECT id, doc->>'id' FROM files WHERE library = 'clips' AND path = 'x.mp4'`).
		Scan(&col, &inDoc); err != nil {
		t.Fatal(err)
	}
	if col != first.ID {
		t.Errorf("id column = %s, want the original %s", col, first.ID)
	}
	if inDoc != col {
		t.Errorf("doc.id = %s but id column = %s; they must be one value", inDoc, col)
	}
	// The rest of the document is still the new one.
	var size int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT size FROM files WHERE id = ?`, col).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if size != 2 {
		t.Errorf("size = %d, want the updated 2", size)
	}
}
