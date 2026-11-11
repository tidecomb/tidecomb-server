package db

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
)

func TestShuffleKey(t *testing.T) {
	const id = "0123456789abcdef01234567"

	// Same inputs, same key — the property every other guarantee rests on.
	if a, b := ShuffleKey(id, 42), ShuffleKey(id, 42); a != b {
		t.Fatalf("not deterministic: %d != %d", a, b)
	}
	// The seed has to actually move the key, or every session would share
	// one order.
	if ShuffleKey(id, 42) == ShuffleKey(id, 43) {
		t.Error("seed 42 and 43 produced the same key")
	}
	// So does the id, or the whole ordering collapses to ties.
	if ShuffleKey(id, 42) == ShuffleKey("fedcba9876543210fedcba98", 42) {
		t.Error("two ids produced the same key under one seed")
	}
}

// shuffleOrder reads the ids of every file, ordered by the SQL function
// under the given seed — the same expression search.OrderBy renders.
func shuffleOrder(t *testing.T, s *Store, seedVal int64, limit, offset int) []string {
	t.Helper()
	order := ShuffleFunc + "(id, " + strconv.FormatInt(seedVal, 10) + "), library, path"
	files, err := s.SearchFiles(context.Background(), "", nil, order, limit, offset)
	if err != nil {
		t.Fatalf("shuffled search: %v", err)
	}
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	return ids
}

func seedShuffleFixture(t *testing.T, n int) *Store {
	t.Helper()
	s := openTest(t)
	files := make([]File, n)
	for i := range files {
		files[i] = File{
			ID:      fmt.Sprintf("%024x", i+1),
			Library: "clips",
			Path:    fmt.Sprintf("a/%03d.mp4", i),
			Type:    "video",
		}
	}
	seed(t, s, files)
	return s
}

// TestShuffleSQLMatchesGo pins the one property the two implementations
// must share: /api/search orders in SQL, collection membership is
// ordered in Go by the same key, and a client must not be able to tell
// which one produced a given order.
func TestShuffleSQLMatchesGo(t *testing.T) {
	s := seedShuffleFixture(t, 40)
	const seedVal = 20260807

	got := shuffleOrder(t, s, seedVal, 0, 0)
	want := slices.Clone(got)
	slices.SortFunc(want, func(a, b string) int {
		if d := ShuffleKey(a, seedVal) - ShuffleKey(b, seedVal); d != 0 {
			return int(min(max(d, -1), 1))
		}
		return 0
	})
	if !slices.Equal(got, want) {
		t.Errorf("SQL order differs from Go order\n sql: %v\n  go: %v", got, want)
	}
}

// TestShuffleStableAcrossPages is why the seed exists at all: page two
// has to continue page one rather than reshuffle, or a playback session
// silently repeats and skips items as it pages.
func TestShuffleStableAcrossPages(t *testing.T) {
	s := seedShuffleFixture(t, 40)
	const seedVal = 7

	all := shuffleOrder(t, s, seedVal, 0, 0)
	if len(all) != 40 {
		t.Fatalf("got %d files, want 40", len(all))
	}
	var paged []string
	for offset := 0; offset < len(all); offset += 7 {
		paged = append(paged, shuffleOrder(t, s, seedVal, 7, offset)...)
	}
	if !slices.Equal(all, paged) {
		t.Errorf("paged order differs from whole order\nwhole: %v\npaged: %v", all, paged)
	}
	// And re-running the same seed reproduces it, so a session survives a
	// reload.
	if !slices.Equal(all, shuffleOrder(t, s, seedVal, 0, 0)) {
		t.Error("the same seed produced two different orders")
	}
}

func TestShuffleSeedChangesOrder(t *testing.T) {
	s := seedShuffleFixture(t, 40)
	base := shuffleOrder(t, s, 1, 0, 0)
	if other := shuffleOrder(t, s, 2, 0, 0); slices.Equal(base, other) {
		t.Error("seeds 1 and 2 produced the same order over 40 files")
	}
	// A shuffle must not just be the natural order: with 40 files the
	// odds of coinciding are nil, so this is a real check that the
	// ordering expression is applied.
	natural, err := s.SearchFiles(context.Background(), "", nil, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(natural))
	for i, f := range natural {
		ids[i] = f.ID
	}
	if slices.Equal(base, ids) {
		t.Error("shuffled order matched library/path order")
	}
}

func TestCountFilesByKind(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	seed(t, s, []File{
		{Library: "roll", Path: "a.mp4", Type: "video"},
		{Library: "roll", Path: "b.mp4", Type: "video"},
		{Library: "roll", Path: "c.jpg", Type: "photo"},
		{Library: "music", Path: "d.m4a", Type: "audio"},
		// Written before per-file kinds: counted, but of no kind.
		{Library: "roll", Path: "e.mp4"},
	})

	kinds, total, err := s.CountFilesByKind(ctx, "library = ?", []any{"roll"})
	if err != nil {
		t.Fatalf("count by kind: %v", err)
	}
	if total != 4 {
		t.Errorf("total = %d, want 4 (including the untyped record)", total)
	}
	if kinds["video"] != 2 || kinds["photo"] != 1 {
		t.Errorf("kinds = %v, want video:2 photo:1", kinds)
	}
	// Absent, not zero — presence in the map is the question callers ask.
	if _, ok := kinds["audio"]; ok {
		t.Errorf("kinds = %v, want no audio entry for this library", kinds)
	}
	if _, ok := kinds[""]; ok {
		t.Errorf("kinds = %v, want no entry for the untyped record", kinds)
	}
}
