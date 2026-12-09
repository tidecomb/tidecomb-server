package db

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestArtworkLookupsOneRowPerFileAndCap(t *testing.T) {
	s := tempStore(t)
	ctx := context.Background()
	for _, id := range []string{"f1", "f2", "f3", "f4"} {
		if err := s.PutFile(ctx, File{ID: id, Library: "music", Path: id + ".mp3", Type: "audio", LastSeen: 1}); err != nil {
			t.Fatal(err)
		}
	}
	put := func(looked int64, files ...string) int64 {
		t.Helper()
		id, err := s.PutArtworkLookup(ctx, ArtworkLookup{Library: "music", GroupKey: "k", State: ArtworkStateReview,
			Applied: -1, LookedUpAt: looked, ExpiresAt: 1 << 40, FileIDs: files})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	group := put(10, "f1", "f2")
	// A newer lookup of f2 takes it out of the group row.
	single := put(20, "f2")
	rows, err := s.GetArtworkLookups(ctx, []int64{group, single}, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %v, %v", rows, err)
	}
	for _, r := range rows {
		if (r.ID == group && len(r.FileIDs) != 1) || (r.ID == single && r.FileIDs[0] != "f2") {
			t.Errorf("row %d files = %v", r.ID, r.FileIDs)
		}
	}
	// A row left with no files goes.
	put(30, "f1")
	if rows, _ := s.GetArtworkLookups(ctx, []int64{group}, 0); len(rows) != 0 {
		t.Errorf("emptied group row still there: %v", rows)
	}
	// Over the cap, the oldest rows go first.
	put(40, "f3", "f4")
	n, err := s.PruneArtworkLookups(ctx, 0, 3)
	if err != nil || n != 1 {
		t.Fatalf("prune = %d, %v; want the oldest row only", n, err)
	}
	if rows, _ := s.GetArtworkLookups(ctx, []int64{single}, 0); len(rows) != 0 {
		t.Error("the oldest row should be the one pruned")
	}
	if seen, _ := s.ArtworkLookedUp(ctx, []string{"f1", "f2", "f3"}, 0); seen["f2"].Row != 0 || seen["f1"].Row == 0 || seen["f3"].Row == 0 {
		t.Errorf("looked up = %v", seen)
	}
}

// A table from before the fill and error columns gains them in place, rows kept.
func TestArtworkLookupFillColumnAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefill.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.DB().ExecContext(ctx, `ALTER TABLE artwork_lookups DROP COLUMN fill;
		ALTER TABLE artwork_lookups DROP COLUMN error;
		INSERT INTO artwork_lookups(library, group_key, state, looked_up_at, expires_at) VALUES('music','k','review',1,2);`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var fill string
	if err := s2.DB().QueryRowContext(ctx, "SELECT fill || error FROM artwork_lookups WHERE group_key = 'k'").Scan(&fill); err != nil || fill != "" {
		t.Fatalf("fill = %q, %v", fill, err)
	}
	for _, f := range [][]string{nil, {}, {"genre", "ids"}} {
		if got := decodeRowFill(encodeRowFill(f)); !reflect.DeepEqual(got, f) {
			t.Fatalf("round trip %#v = %#v", f, got)
		}
	}
}
