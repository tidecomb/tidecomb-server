package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// shuffleResponse reads the envelope fields a shuffled search adds.
func shuffleResponse(t *testing.T, w *httptest.ResponseRecorder) (ids []string, seed int64, kinds map[string]int64) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("search: got %d: %s", w.Code, w.Body)
	}
	var resp struct {
		Seed    int64            `json:"seed"`
		Kinds   map[string]int64 `json:"kinds"`
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, r := range resp.Results {
		ids = append(ids, r.ID)
	}
	return ids, resp.Seed, resp.Kinds
}

// shuffleServer is a library with enough files that two orders coinciding
// by chance is not a thing that happens.
func shuffleServer(t *testing.T) http.Handler {
	t.Helper()
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	for i := range 30 {
		if err := srv.store.PutFile(ctx, db.File{
			Library: "clips", Path: fmt.Sprintf("shuffle/%03d.mp4", i), Type: "video",
			Size: 1, Mtime: 1, LastSeen: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func TestSearchRandomOrder(t *testing.T) {
	h := shuffleServer(t)
	const q = "/api/search?library=clips&sort=random&limit=100"

	// No seed supplied: the server picks one and says which, rather than
	// handing every caller the same "random" order.
	first, seed, _ := shuffleResponse(t, request(t, h, "GET", q, "secret"))
	if seed == 0 {
		t.Fatal("expected the response to carry the seed the server picked")
	}
	if len(first) != 32 {
		t.Fatalf("got %d results, want 32", len(first))
	}

	// That seed reproduces the order — this is what makes a session
	// survive a reload.
	again, echoed, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("%s&seed=%d", q, seed), "secret"))
	if echoed != seed {
		t.Errorf("echoed seed = %d, want %d", echoed, seed)
	}
	if !slices.Equal(first, again) {
		t.Error("the same seed produced two different orders")
	}

	// A different seed reorders.
	other, _, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("%s&seed=%d", q, seed+1), "secret"))
	if slices.Equal(first, other) {
		t.Error("a different seed produced the same order over 32 files")
	}

	// It is a shuffle, not the natural order.
	natural, _, _ := shuffleResponse(t, request(t, h, "GET",
		"/api/search?library=clips&limit=100", "secret"))
	if slices.Equal(first, natural) {
		t.Error("the shuffled order matched the unsorted order")
	}
}

// Paging a shuffled search must continue the order rather than reshuffle,
// or a playback session repeats and skips items as it advances.
func TestSearchRandomPaging(t *testing.T) {
	h := shuffleServer(t)
	const seed = 20260807
	whole, _, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("/api/search?library=clips&sort=random&seed=%d&limit=100", seed), "secret"))

	var paged []string
	for offset := 0; offset < len(whole); offset += 7 {
		page, _, _ := shuffleResponse(t, request(t, h, "GET",
			fmt.Sprintf("/api/search?library=clips&sort=random&seed=%d&limit=7&offset=%d", seed, offset), "secret"))
		paged = append(paged, page...)
	}
	if !slices.Equal(whole, paged) {
		t.Errorf("paged order differs from the whole order\nwhole: %v\npaged: %v", whole, paged)
	}
}

func TestSearchSeedValidation(t *testing.T) {
	h := shuffleServer(t)

	if w := request(t, h, "GET", "/api/search?sort=random&seed=nonsense", "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("non-integer seed: got %d, want 400", w.Code)
	}
	// A seed without a random sort is inert, and the response says so by
	// omitting it — otherwise a client could think it had a shuffle.
	_, seed, _ := shuffleResponse(t, request(t, h, "GET", "/api/search?library=clips&seed=42", "secret"))
	if seed != 0 {
		t.Errorf("seed = %d on a non-random sort, want it omitted", seed)
	}
}

// The kind counts exist so a client can offer per-kind actions ("play
// random videos") without fetching any files to discover what is there.
func TestSearchKindCounts(t *testing.T) {
	h, _, _ := mixedServer(t)

	_, _, kinds := shuffleResponse(t, request(t, h, "GET",
		"/api/search?library=roll&with_kinds=1", "secret"))
	if kinds["video"] != 1 || kinds["photo"] != 1 {
		t.Errorf("kinds = %v, want video:1 photo:1", kinds)
	}
	// Absent rather than zero: presence is the question being asked.
	if _, ok := kinds["audio"]; ok {
		t.Errorf("kinds = %v, want no audio entry", kinds)
	}

	// The counts describe the whole match, not the page.
	_, _, kinds = shuffleResponse(t, request(t, h, "GET",
		"/api/search?library=roll&with_kinds=1&limit=1", "secret"))
	if kinds["video"] != 1 || kinds["photo"] != 1 {
		t.Errorf("limit=1: kinds = %v, want the full-match counts", kinds)
	}

	// They also respect the filters in force, so an entry never appears
	// for a kind the current view cannot play.
	_, _, kinds = shuffleResponse(t, request(t, h, "GET",
		"/api/search?library=roll&with_kinds=1&kind=photo", "secret"))
	if _, ok := kinds["video"]; ok {
		t.Errorf("kinds = %v, want no video entry under kind=photo", kinds)
	}

	// Omitted by default — an ordinary search pays nothing for this.
	if _, _, kinds = shuffleResponse(t, request(t, h, "GET",
		"/api/search?library=roll", "secret")); kinds != nil {
		t.Errorf("kinds = %v on a plain search, want omitted", kinds)
	}
}

// collShuffleServer builds an *ordered* collection of 30 files — ordered
// because that is the case where overriding the collection's own order
// has to be a deliberate, visible act.
func collShuffleServer(t *testing.T) (http.Handler, string) {
	t.Helper()
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()

	ids := make([]string, 30)
	for i := range ids {
		ids[i] = fmt.Sprintf("%024x", i+1)
		if err := srv.store.PutFile(ctx, db.File{
			ID: ids[i], Library: "clips", Path: fmt.Sprintf("coll/%03d.mp4", i), Type: "video",
			Size: 1, Mtime: 1, LastSeen: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	c := db.Collection{Name: "Mix", Type: "video", Ordered: true}
	if err := srv.store.CreateCollection(ctx, &c); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.AddCollectionItems(ctx, c.ID, ids); err != nil {
		t.Fatal(err)
	}
	return h, c.ID
}

func TestCollectionItemsRandom(t *testing.T) {
	h, id := collShuffleServer(t)
	base := "/api/collections/" + id + "/items"

	// Position order by default: the collection is ordered, and nothing
	// about adding shuffle may change what a plain request returns.
	ordered, seed, _ := shuffleResponse(t, request(t, h, "GET", base, "secret"))
	if len(ordered) != 30 {
		t.Fatalf("got %d items, want 30", len(ordered))
	}
	if seed != 0 {
		t.Errorf("plain request echoed seed %d, want none", seed)
	}
	if !slices.IsSortedFunc(ordered, func(a, b string) int { return cmp.Compare(a, b) }) {
		t.Errorf("default order is not membership position: %v", ordered)
	}

	// Shuffling overrides the ordered flag — that is the point.
	first, picked, _ := shuffleResponse(t, request(t, h, "GET", base+"?sort=random", "secret"))
	if picked == 0 {
		t.Fatal("expected the server to pick and echo a seed")
	}
	if len(first) != 30 {
		t.Fatalf("shuffled: got %d items, want 30", len(first))
	}
	if slices.Equal(first, ordered) {
		t.Error("sort=random returned the collection in position order")
	}

	// Same seed, same order; different seed, different order.
	again, echoed, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("%s?sort=random&seed=%d", base, picked), "secret"))
	if echoed != picked || !slices.Equal(first, again) {
		t.Errorf("seed %d did not reproduce its order (echoed %d)", picked, echoed)
	}
	other, _, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("%s?sort=random&seed=%d", base, picked+1), "secret"))
	if slices.Equal(first, other) {
		t.Error("a different seed produced the same order over 30 items")
	}

	// No item is lost or duplicated by the shuffle.
	sorted := slices.Clone(first)
	slices.Sort(sorted)
	if !slices.Equal(sorted, ordered) {
		t.Error("the shuffled set differs from the membership set")
	}
}

// A collection shuffle must agree with a search shuffle: one is sorted in
// Go, the other in SQL, and a client stepping through (source, seed,
// index) must not be able to tell them apart.
func TestCollectionAndSearchShuffleAgree(t *testing.T) {
	h, id := collShuffleServer(t)
	const seed = 20260807

	viaColl, _, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("/api/collections/%s/items?sort=random&seed=%d", id, seed), "secret"))
	// The same 30 files, ordered by the SQL function instead.
	viaSearch, _, _ := shuffleResponse(t, request(t, h, "GET",
		fmt.Sprintf("/api/search?library=clips&path_prefix=coll&sort=random&seed=%d&limit=100", seed), "secret"))
	if !slices.Equal(viaColl, viaSearch) {
		t.Errorf("Go and SQL orderings disagree\ncollection: %v\n    search: %v", viaColl, viaSearch)
	}
}

func TestCollectionItemsSortValidation(t *testing.T) {
	h, id := collShuffleServer(t)
	base := "/api/collections/" + id + "/items"

	// An unsupported sort is rejected rather than silently ignored: the
	// endpoint orders by membership position and cannot honour it.
	if w := request(t, h, "GET", base+"?sort=title", "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("sort=title: got %d, want 400", w.Code)
	}
	if w := request(t, h, "GET", base+"?sort=random&seed=nonsense", "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("bad seed: got %d, want 400", w.Code)
	}
}
