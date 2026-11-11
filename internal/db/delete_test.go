package db

import (
	"context"
	"testing"
)

// TestDeleteFilePurgesEverything covers the whole point of DeleteFile: the
// index row, the derived structures behind it, and the control-plane rows
// that carry no foreign key and would otherwise be immortal.
func TestDeleteFilePurgesEverything(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	f := File{
		ID: NewID(), Library: "clips", Path: "2024/beach.mp4", Type: "video",
		Title: "Beach Sunset", Keywords: []string{"beach", "sunset"},
		Size: 100, Mtime: 1, LastSeen: 1,
	}
	keep := File{
		ID: NewID(), Library: "clips", Path: "2024/hike.mp4", Type: "video",
		Title: "Mountain Hike", Size: 200, Mtime: 1, LastSeen: 1,
	}
	for _, put := range []File{f, keep} {
		if err := s.PutFile(ctx, put); err != nil {
			t.Fatalf("put %s: %v", put.Path, err)
		}
	}

	a := mkColl(t, s, "u1", "Summer", "video")
	b := mkColl(t, s, "u1", "Favourites", "video")
	for _, c := range []*Collection{a, b} {
		if err := s.AddCollectionItems(ctx, c.ID, []string{f.ID, keep.ID}); err != nil {
			t.Fatalf("add items: %v", err)
		}
	}
	// AddCollectionItems bumps updated_at to now, and so does the delete —
	// within the same second, so pin an old value to make the bump visible.
	const stale = 1700000000
	for _, c := range []*Collection{a, b} {
		got, _ := s.GetCollection(ctx, c.ID)
		got.UpdatedAt = stale
		if err := s.SaveCollection(ctx, got); err != nil {
			t.Fatalf("pin updated_at: %v", err)
		}
	}

	if err := s.AppendEvents(ctx, []LibraryEvent{{
		Library: "clips", TS: 1700000000, Level: LevelError,
		Event: EventExtractFailed, FileID: f.ID, Path: f.Path,
		Detail: "ffprobe: Invalid data found when processing input",
	}}); err != nil {
		t.Fatalf("append event: %v", err)
	}

	gone, err := s.DeleteFile(ctx, "clips", f.ID)
	if err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if !gone {
		t.Fatal("DeleteFile reported no row removed")
	}

	if _, _, _, err := s.FileIdentity(ctx, f.ID); err == nil {
		t.Error("the index row survived the delete")
	}
	if _, _, _, err := s.FileIdentity(ctx, keep.ID); err != nil {
		t.Errorf("the delete took an unrelated file with it: %v", err)
	}

	// file_keywords and files_fts are maintained by AFTER DELETE triggers.
	var kw int
	if err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM file_keywords WHERE file_id = ?", f.ID).Scan(&kw); err != nil {
		t.Fatal(err)
	}
	if kw != 0 {
		t.Errorf("file_keywords kept %d rows for the deleted file", kw)
	}
	var hits int
	if err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM files_fts WHERE files_fts MATCH 'sunset'").Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits != 0 {
		t.Errorf("full-text search still matches the deleted file (%d hits)", hits)
	}

	for _, c := range []*Collection{a, b} {
		items, err := s.ListCollectionItems(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 || items[0].FileID != keep.ID {
			t.Errorf("collection %s membership = %v, want only the kept file", c.Name, items)
		}
		got, _ := s.GetCollection(ctx, c.ID)
		if got.UpdatedAt <= stale {
			t.Errorf("collection %s updated_at did not advance (%d)", c.Name, got.UpdatedAt)
		}
	}

	events, err := s.ListEvents(ctx, "clips", EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.FileID == f.ID {
			t.Errorf("a diagnostics row for the deleted file survived: %+v", e)
		}
	}
}

// TestDeleteFileWrongLibrary guards the library predicate: an id is only
// deletable through the library that owns it.
func TestDeleteFileWrongLibrary(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	f := File{ID: NewID(), Library: "clips", Path: "a.mp4", Type: "video", LastSeen: 1}
	if err := s.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}

	gone, err := s.DeleteFile(ctx, "music", f.ID)
	if err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if gone {
		t.Error("DeleteFile claimed to remove a row from the wrong library")
	}
	if _, _, _, err := s.FileIdentity(ctx, f.ID); err != nil {
		t.Errorf("the file was deleted through the wrong library: %v", err)
	}
}
