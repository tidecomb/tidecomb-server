package db

import (
	"context"
	"errors"
	"testing"
)

func mkColl(t *testing.T, s *Store, owner, name, typ string) *Collection {
	t.Helper()
	c := &Collection{OwnerID: owner, Name: name, Type: typ, CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateCollection(context.Background(), c); err != nil {
		t.Fatalf("create collection %q: %v", name, err)
	}
	return c
}

func TestCollectionCRUD(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	c := mkColl(t, s, "u1", "Roadtrip", "audio")
	if c.ID == "" {
		t.Fatal("expected a minted id")
	}
	got, err := s.GetCollection(ctx, c.ID)
	if err != nil || got.Name != "Roadtrip" || got.Type != "audio" {
		t.Fatalf("get: %v %+v", err, got)
	}

	got.Name = "Road Trip"
	got.Ordered = true
	got.SyncMaxBitrate = "128k"
	got.DefaultView = "table"
	got.Columns = []string{"rating", "title", "artist"}
	got.UpdatedAt = 2
	if err := s.SaveCollection(ctx, got); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, _ = s.GetCollection(ctx, c.ID)
	if got.Name != "Road Trip" || !got.Ordered || got.SyncMaxBitrate != "128k" || got.DefaultView != "table" || got.UpdatedAt != 2 ||
		len(got.Columns) != 3 || got.Columns[0] != "rating" || got.Columns[1] != "title" || got.Columns[2] != "artist" {
		t.Fatalf("after save: %+v", got)
	}

	if err := s.DeleteCollection(ctx, c.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetCollection(ctx, c.ID); err == nil {
		t.Fatal("expected collection gone after delete")
	}
}

func TestCollectionNameUniquePerOwner(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	mkColl(t, s, "u1", "Favorites", "photo")

	// Same owner, same name -> ErrDuplicateName.
	dup := &Collection{OwnerID: "u1", Name: "Favorites", Type: "photo", CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateCollection(ctx, dup); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("dup name: got %v, want ErrDuplicateName", err)
	}
	// Different owner, same name -> allowed (names are per-owner).
	if err := s.CreateCollection(ctx,
		&Collection{OwnerID: "u2", Name: "Favorites", Type: "photo", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatalf("second owner same name should succeed: %v", err)
	}
	// Rename collision -> ErrDuplicateName.
	other := mkColl(t, s, "u1", "Other", "photo")
	other.Name = "Favorites"
	if err := s.SaveCollection(ctx, other); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("rename collision: got %v, want ErrDuplicateName", err)
	}
}

func TestCollectionItems(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{ID: "f1", Library: "music", Path: "a.m4a", Type: "audio", Size: 100},
		{ID: "f2", Library: "music", Path: "b.m4a", Type: "audio", Size: 200},
		{ID: "f3", Library: "music", Path: "c.m4a", Type: "audio", Size: 300},
	})
	c := mkColl(t, s, "u1", "Mix", "audio")

	// Add with a duplicate in the batch; f1 should not be doubled.
	if err := s.AddCollectionItems(ctx, c.ID, []string{"f1", "f2", "f1", "f3"}); err != nil {
		t.Fatalf("add: %v", err)
	}
	items, _ := s.ListCollectionItems(ctx, c.ID)
	if len(items) != 3 {
		t.Fatalf("want 3 items, got %d: %+v", len(items), items)
	}
	if items[0].FileID != "f1" || items[1].FileID != "f2" || items[2].FileID != "f3" {
		t.Fatalf("append order wrong: %+v", items)
	}
	if items[0].Position != 0 || items[1].Position != 1 || items[2].Position != 2 {
		t.Fatalf("positions not contiguous (dupes must not waste positions): %+v", items)
	}

	// Re-adding an existing id is a no-op.
	if err := s.AddCollectionItems(ctx, c.ID, []string{"f2"}); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if items, _ := s.ListCollectionItems(ctx, c.ID); len(items) != 3 {
		t.Fatalf("re-add changed count: %d", len(items))
	}

	// Reorder.
	if err := s.ReorderCollectionItems(ctx, c.ID, []string{"f3", "f1", "f2"}); err != nil {
		t.Fatalf("reorder: %v", err)
	}
	items, _ = s.ListCollectionItems(ctx, c.ID)
	if items[0].FileID != "f3" || items[1].FileID != "f1" || items[2].FileID != "f2" {
		t.Fatalf("after reorder: %+v", items)
	}

	// Count + total size over resolvable members.
	n, size, err := s.CountCollectionItems(ctx, c.ID)
	if err != nil || n != 3 || size != 600 {
		t.Fatalf("count: n=%d size=%d err=%v (want 3, 600)", n, size, err)
	}

	// Remove one.
	if err := s.RemoveCollectionItem(ctx, c.ID, "f1"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if items, _ := s.ListCollectionItems(ctx, c.ID); len(items) != 2 {
		t.Fatalf("after remove: %d", len(items))
	}
}

func TestCollectionItemsToleratesDanglingFile(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{{ID: "f1", Library: "music", Path: "a.m4a", Type: "audio", Size: 100}})
	c := mkColl(t, s, "u1", "Mix", "audio")

	// f9 has no corresponding files row (e.g. purged).
	if err := s.AddCollectionItems(ctx, c.ID, []string{"f1", "f9"}); err != nil {
		t.Fatalf("add: %v", err)
	}
	// The membership row is kept, but count/size only reflect resolvable files.
	if items, _ := s.ListCollectionItems(ctx, c.ID); len(items) != 2 {
		t.Fatalf("membership rows: %d (want 2)", len(items))
	}
	n, size, err := s.CountCollectionItems(ctx, c.ID)
	if err != nil || n != 1 || size != 100 {
		t.Fatalf("count with dangling: n=%d size=%d err=%v (want 1, 100)", n, size, err)
	}
}

func TestCollectionGrantsAndVisibility(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	c := mkColl(t, s, "owner", "Shared", "video")

	// Owner sees it; a stranger does not.
	if got, _ := s.ListCollectionsVisibleTo(ctx, "owner", false); len(got) != 1 {
		t.Fatalf("owner visibility: %d", len(got))
	}
	if got, _ := s.ListCollectionsVisibleTo(ctx, "stranger", false); len(got) != 0 {
		t.Fatalf("stranger should see none: %d", len(got))
	}

	// Grant viewer to u2; now u2 sees it.
	if err := s.SetGrant(ctx, c.ID, "u2", RoleViewer); err != nil {
		t.Fatalf("set grant: %v", err)
	}
	if got, _ := s.ListCollectionsVisibleTo(ctx, "u2", false); len(got) != 1 {
		t.Fatalf("grantee visibility: %d", len(got))
	}
	role, ok, _ := s.GetGrant(ctx, c.ID, "u2")
	if !ok || role != RoleViewer {
		t.Fatalf("grant role: %q ok=%v", role, ok)
	}

	// Upgrade to admin.
	if err := s.SetGrant(ctx, c.ID, "u2", RoleAdmin); err != nil {
		t.Fatalf("upgrade grant: %v", err)
	}
	if role, _, _ := s.GetGrant(ctx, c.ID, "u2"); role != RoleAdmin {
		t.Fatalf("after upgrade: %q", role)
	}
	if grants, _ := s.ListGrants(ctx, c.ID); len(grants) != 1 {
		t.Fatalf("list grants: %d", len(grants))
	}

	// An admin sees every collection regardless of grants.
	if got, _ := s.ListCollectionsVisibleTo(ctx, "someadmin", true); len(got) != 1 {
		t.Fatalf("admin visibility: %d", len(got))
	}

	// Revoke.
	if err := s.DeleteGrant(ctx, c.ID, "u2"); err != nil {
		t.Fatalf("delete grant: %v", err)
	}
	if _, ok, _ := s.GetGrant(ctx, c.ID, "u2"); ok {
		t.Fatal("grant should be gone")
	}

	// Delete cascades to grants.
	if err := s.SetGrant(ctx, c.ID, "u3", RoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCollection(ctx, c.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if grants, _ := s.ListGrants(ctx, c.ID); len(grants) != 0 {
		t.Fatalf("grants should be gone after collection delete: %d", len(grants))
	}
}
