package db

import (
	"context"
	"testing"
)

// Deleting a collection or an account leaves no layout rows behind.
func TestCollectionLayoutCleanup(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	c := mkColl(t, s, "u1", "A", "audio")
	g := CollectionLayoutEntry{ID: NewID(), Kind: LayoutGroup, Name: "G"}
	in := []CollectionLayoutEntry{g, {ID: c.ID, Kind: LayoutCollection, ParentID: g.ID}}
	for _, u := range []string{"u1", "u2"} {
		if err := s.SetCollectionLayout(ctx, u, in); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteCollection(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"u1", "u2"} {
		if got, err := s.CollectionLayout(ctx, u); err != nil || len(got) != 1 || got[0] != g {
			t.Errorf("%s after collection delete: %+v %v, want the group only", u, got, err)
		}
	}
	if err := s.DeleteUser(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.CollectionLayout(ctx, "u1"); len(got) != 0 {
		t.Errorf("a deleted user's layout remains: %+v", got)
	}
	if got, _ := s.CollectionLayout(ctx, "u2"); len(got) != 1 {
		t.Errorf("another user's layout went too: %+v", got)
	}
}
