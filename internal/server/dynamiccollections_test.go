package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

type dynColl struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Membership string `json:"membership"`
	Query      string `json:"query"`
	Ordered    bool   `json:"ordered"`
	ItemCount  int    `json:"item_count"`
	TotalSize  int64  `json:"total_size"`
}

// dynBody renders a create body whose query field is a JSON string
// containing JSON — the shape a saved search is stored in.
func dynBody(name, typ, query string) string {
	return fmt.Sprintf(`{"name":%s,"type":%s,"membership":"dynamic","query":%s}`,
		strconv.Quote(name), strconv.Quote(typ), strconv.Quote(query))
}

// resultIDs pulls the file ids out of a search-shaped response.
func resultIDs(t *testing.T, w interface{ Bytes() []byte }) []string {
	t.Helper()
	var resp struct {
		Total   int64 `json:"total"`
		Limit   int   `json:"limit"`
		Results []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"results"`
	}
	if err := json.Unmarshal(w.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if int(resp.Total) != len(resp.Results) {
		t.Errorf("total %d but %d results — a sync planner reads the gap as deletions",
			resp.Total, len(resp.Results))
	}
	ids := make([]string, len(resp.Results))
	for i, r := range resp.Results {
		ids[i] = r.ID
	}
	return ids
}

// TestDynamicCollectionResolvesItsQuery is the core contract: a dynamic
// collection answers /items with the current result of its saved search,
// in the same envelope a static one uses.
func TestDynamicCollectionResolvesItsQuery(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	ctx := context.Background()
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	// The fixture has two videos: Alpha (rating 5) and Beta (unrated).
	w := jsonReq(t, h, "POST", "/api/collections",
		dynBody("Five star", "video", `{"min_rating":"5"}`), u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create dynamic: %d %s", w.Code, w.Body)
	}
	var c dynColl
	decodeColl(t, w.Body, &c)
	if c.Membership != "dynamic" {
		t.Fatalf("membership = %q, want dynamic", c.Membership)
	}
	if c.ItemCount != 1 {
		t.Errorf("item_count = %d, want 1", c.ItemCount)
	}
	if c.TotalSize != 16 {
		t.Errorf("total_size = %d, want 16 (Alpha's size)", c.TotalSize)
	}

	w = jsonReq(t, h, "GET", "/api/collections/"+c.ID+"/items", "", u1)
	if w.Code != http.StatusOK {
		t.Fatalf("items: %d %s", w.Code, w.Body)
	}
	ids := resultIDs(t, w.Body)
	if len(ids) != 1 || ids[0] != alphaID {
		t.Fatalf("items = %v, want just Alpha (%s)", ids, alphaID)
	}

	// The whole point: membership follows the metadata, with no edit to
	// the collection. A newly five-starred file joins on the next read.
	// (The rating is written through the store rather than PATCH /files
	// because the fixture's media is a stub that a real tag write
	// rejects; what is under test is the resolution, not the tag writer.)
	r5 := 5
	gamma := db.File{ID: db.NewID(), Library: "clips", Path: "CC/Album/5/c.mp4",
		Type: "video", Size: 32, Mtime: 1, LastSeen: 1, Title: "Gamma", Rating: &r5}
	if err := srv.store.PutFile(ctx, gamma); err != nil {
		t.Fatal(err)
	}
	w = jsonReq(t, h, "GET", "/api/collections/"+c.ID+"/items", "", u1)
	ids = resultIDs(t, w.Body)
	if len(ids) != 2 {
		t.Errorf("after rating a third file, items = %v, want Alpha and Gamma", ids)
	}

	// ...and a file that stops matching leaves it the same way.
	r3 := 3
	demoted := gamma
	demoted.Rating = &r3
	if err := srv.store.PutFile(ctx, demoted); err != nil {
		t.Fatal(err)
	}
	w = jsonReq(t, h, "GET", "/api/collections/"+c.ID+"/items", "", u1)
	if ids := resultIDs(t, w.Body); len(ids) != 1 || ids[0] != alphaID {
		t.Errorf("after demoting Gamma, items = %v, want just Alpha", ids)
	}
}

// TestDynamicCollectionMatchesSearch pins the envelope to /api/search's.
// Every existing consumer — the play queue, both offline sync planners —
// reads this shape, so a divergence here is what would break them.
func TestDynamicCollectionMatchesSearch(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	id := createColl(t, h, u1, dynBody("Everything", "video", `{"kind":"video","sort":"title"}`))

	items := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", u1).Body)
	direct := resultIDs(t, jsonReq(t, h, "GET", "/api/search?kind=video&sort=title", "", u1).Body)
	if len(items) != 2 {
		t.Fatalf("items = %v, want both videos", items)
	}
	if fmt.Sprint(items) != fmt.Sprint(direct) {
		t.Errorf("collection items %v != equivalent search %v", items, direct)
	}
}

// TestDynamicCollectionRejectsCuration: hand-editing membership would write
// rows nothing reads, so it is refused rather than silently ignored.
func TestDynamicCollectionRejectsCuration(t *testing.T) {
	h, _, alphaID := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")
	id := createColl(t, h, u1, dynBody("Five star", "video", `{"min_rating":"5"}`))

	cases := []struct{ method, path, body string }{
		{"POST", "/api/collections/" + id + "/items", `{"file_ids":["` + alphaID + `"]}`},
		{"PATCH", "/api/collections/" + id + "/items", `{"order":["` + alphaID + `"]}`},
		{"DELETE", "/api/collections/" + id + "/items/" + alphaID, ""},
	}
	for _, tc := range cases {
		if w := jsonReq(t, h, tc.method, tc.path, tc.body, u1); w.Code != http.StatusConflict {
			t.Errorf("%s %s: got %d, want 409", tc.method, tc.path, w.Code)
		}
	}
}

func TestDynamicCollectionValidation(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	bad := []struct {
		why  string
		body string
	}{
		{"no criteria", dynBody("A", "video", "")},
		{"empty criteria object", dynBody("B", "video", `{}`)},
		{"not an object", dynBody("C", "video", `"min_rating=5"`)},
		{"unknown param", dynBody("D", "video", `{"nonsense":"1"}`)},
		{"unknown sort", dynBody("E", "video", `{"min_rating":"5","sort":"bogus"}`)},
		{"transient state", dynBody("F", "video", `{"min_rating":"5","offset":"20"}`)},
		{"both library forms", dynBody("G", "video", `{"library":"clips","libraries":"clips"}`)},
		{"query without dynamic", `{"name":"H","type":"video","query":"{}"}`},
	}
	for _, tc := range bad {
		if w := jsonReq(t, h, "POST", "/api/collections", tc.body, u1); w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.why, w.Code, w.Body)
		}
	}

	// A dynamic collection has no positions, so `ordered` is refused.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"I","type":"video","membership":"dynamic","query":"{\"min_rating\":\"5\"}","ordered":true}`,
		u1); w.Code != http.StatusOK {
		t.Fatalf("create with ordered: %d %s", w.Code, w.Body)
	} else {
		var c dynColl
		decodeColl(t, w.Body, &c)
		if c.Ordered {
			t.Error("ordered was stored on a dynamic collection; its order is the saved sort")
		}
	}

	// Criteria are mutable where type is not — editing them is the point.
	id := createColl(t, h, u1, dynBody("J", "video", `{"min_rating":"5"}`))
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+id,
		`{"query":"{\"kind\":\"video\"}"}`, u1); w.Code != http.StatusOK {
		t.Fatalf("edit criteria: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+id,
		`{"query":"{\"nonsense\":\"1\"}"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("edit to invalid criteria: got %d, want 400", w.Code)
	}
	// A static collection has no criteria to edit.
	stat := createColl(t, h, u1, `{"name":"K","type":"video"}`)
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+stat,
		`{"query":"{\"min_rating\":\"5\"}"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("query on static: got %d, want 400", w.Code)
	}
}

// TestDynamicCollectionRespectsLibraryAccess: membership is resolved with
// the *viewer's* access, not the owner's, so sharing a saved search cannot
// leak files. A viewer who can read no library sees an empty set rather
// than an unrestricted one — the trap an empty Libraries slice sets.
func TestDynamicCollectionRespectsLibraryAccess(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	strangerID := createUser(t, h, `{"username":"stranger","password":"passphrase1"}`)
	owner := login(t, h, "owner", "passphrase1")
	stranger := login(t, h, "stranger", "passphrase1")

	id := createColl(t, h, owner, dynBody("Five star", "video", `{"min_rating":"5"}`))
	if w := jsonReq(t, h, "PUT", "/api/collections/"+id+"/shares/"+strangerID,
		`{"role":"viewer"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}

	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", owner).Body); len(ids) != 1 {
		t.Errorf("owner sees %v, want 1 file", ids)
	}
	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", stranger).Body); len(ids) != 0 {
		t.Errorf("stranger with no library access sees %v, want none", ids)
	}
	var c dynColl
	decodeColl(t, jsonReq(t, h, "GET", "/api/collections/"+id, "", stranger).Body, &c)
	if c.ItemCount != 0 {
		t.Errorf("stranger's item_count = %d, want 0 — the count must match the rows", c.ItemCount)
	}
}

// TestSearchLibrariesParam covers the wire hook a multi-library saved
// search needs. The engine has had Libraries all along, but nothing on the
// wire could request an arbitrary subset — `library` names exactly one.
func TestSearchLibrariesParam(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/search?libraries=clips", "", u1).Body); len(ids) != 2 {
		t.Errorf("libraries=clips returned %v, want both files", ids)
	}
	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/search?libraries=clips,nope", "", u1).Body); len(ids) != 2 {
		t.Errorf("libraries with an unknown id returned %v, want both files", ids)
	}
	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/search?libraries=nope", "", u1).Body); len(ids) != 0 {
		t.Errorf("libraries=nope returned %v, want none", ids)
	}
	// Both forms together would AND to their intersection, which is never
	// what the caller meant by sending both.
	if w := jsonReq(t, h, "GET", "/api/search?library=clips&libraries=clips", "", u1); w.Code != http.StatusBadRequest {
		t.Errorf("library+libraries: got %d, want 400", w.Code)
	}
}

// TestGlobalPoints covers the map filter at the cross-library scope. The
// dots have to answer for the same set the list does, so the endpoint
// spans libraries, honours ?libraries= and the ordinary search filters,
// and is access-controlled the same way /api/search is.
func TestGlobalPoints(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	for _, id := range []string{"trips", "old"} {
		if err := s.CreateLibrary(ctx, &config.Library{
			ID: id, Name: id, Path: t.TempDir(), Type: config.MediaTypePhoto}); err != nil {
			t.Fatal(err)
		}
	}
	put := func(lib, path string, gps *db.GeoPoint) {
		t.Helper()
		if err := s.PutFile(ctx, db.File{ID: db.NewID(), Library: lib, Path: path,
			Type: "photo", GPS: gps, Mtime: 1, LastSeen: 1}); err != nil {
			t.Fatal(err)
		}
	}
	put("trips", "a.jpg", &db.GeoPoint{Type: "Point", Coordinates: []float64{-122.4, 37.8}})
	put("old", "b.jpg", &db.GeoPoint{Type: "Point", Coordinates: []float64{2.3, 48.9}})
	put("old", "c.jpg", nil) // not geotagged; must never appear

	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })

	count := func(t *testing.T, w interface{ Bytes() []byte }) int {
		t.Helper()
		var resp struct {
			Points []struct{ ID string } `json:"points"`
		}
		if err := json.Unmarshal(w.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return len(resp.Points)
	}

	if n := count(t, request(t, h, "GET", "/api/points", "secret").Body); n != 2 {
		t.Errorf("global points = %d, want 2 (one per library, the untagged file excluded)", n)
	}
	if n := count(t, request(t, h, "GET", "/api/points?libraries=trips", "secret").Body); n != 1 {
		t.Errorf("scoped to one library = %d, want 1", n)
	}
	// Ordinary search filters apply, so the dots track the result set.
	if n := count(t, request(t, h, "GET", "/api/points?date_from=2099", "secret").Body); n != 0 {
		t.Errorf("filtered to nothing = %d, want 0", n)
	}

	// A caller who can read no library must get nothing, not everything:
	// an empty Libraries slice compiles to no predicate at all.
	createUser(t, h, `{"username":"nobody","password":"passphrase1"}`)
	nobody := login(t, h, "nobody", "passphrase1")
	if n := count(t, jsonReq(t, h, "GET", "/api/points", "", nobody).Body); n != 0 {
		t.Errorf("caller with no readable library saw %d points, want 0", n)
	}
}
