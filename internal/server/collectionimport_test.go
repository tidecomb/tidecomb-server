package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// importFixture seeds a second library ("videos2", alongside newTestServer's
// "clips") and a file in each rung of the priority ladder needs to find,
// then returns the server plus both library ids.
func importFixture(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()

	lib2 := config.Library{ID: "videos2", Name: "Videos 2", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := srv.store.CreateLibrary(ctx, &lib2); err != nil {
		t.Fatal(err)
	}

	put := func(f db.File) db.File {
		t.Helper()
		if f.ID == "" {
			f.ID = db.NewID()
		}
		if f.Type == "" {
			f.Type = "video"
		}
		if f.Mtime == 0 {
			f.Mtime = 1
		}
		if f.LastSeen == 0 {
			f.LastSeen = 1
		}
		if err := srv.store.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		return f
	}

	// Rung 1/3 subject: still at its exported (library, path). Two export
	// items point at this one file below — one with the current csig
	// (rung 1), one with a stale one (rung 3).
	put(db.File{Library: "clips", Path: "X/csig-owner.mp4", Size: 50, Csig: "CSIG1"})

	// Rung 2 subject: moved to a new library and path, but its csig is
	// unique server-wide.
	put(db.File{Library: "videos2", Path: "new/place.mp4", Size: 77, Csig: "CSIG2"})

	// Rung 2 ambiguous: two files sharing one csig, in different
	// libraries.
	put(db.File{Library: "clips", Path: "dup/a.mp4", Size: 99, Csig: "DUPCSIG"})
	put(db.File{Library: "videos2", Path: "dup/b.mp4", Size: 99, Csig: "DUPCSIG"})

	// Rung 4 subject: same relative path as the export claims, but under
	// a library id that no longer exists on this server (renamed/
	// re-created), with no csig in common.
	put(db.File{Library: "videos2", Path: "same/path.mp4", Size: 123, Csig: "OTHERCSIG"})

	// Rung 4 ambiguous: the same relative path exists in two libraries,
	// neither of which is the (nonexistent) library the export names.
	put(db.File{Library: "clips", Path: "shared/x.mp4", Size: 55})
	put(db.File{Library: "videos2", Path: "shared/x.mp4", Size: 66})

	// Rung 5 subject: only findable by size + an archive field.
	put(db.File{Library: "clips", Path: "weak/e.mp4", Size: 999, Title: "Weird Title"})

	// Access-control subject: unique csig, but lives in a library the
	// restricted caller (below) cannot read.
	put(db.File{Library: "videos2", Path: "secret/f.mp4", Size: 321, Csig: "SECRETCSIG"})

	return srv, h
}

func TestCollectionImportMatchLadder(t *testing.T) {
	srv, h := importFixture(t)
	_ = srv
	createUser(t, h, `{"username":"full","password":"passphrase1","roles":{"clips":"admin","videos2":"admin"}}`)
	full := login(t, h, "full", "passphrase1")

	items := []collectionExportItem{
		{Library: "clips", Path: "X/csig-owner.mp4", Size: 50, Csig: "CSIG1"},                   // rung 1
		{Library: "clips", Path: "X/csig-owner.mp4", Size: 50, Csig: "STALE"},                   // rung 3
		{Library: "clips", Path: "old/place.mp4", Size: 77, Csig: "CSIG2"},                      // rung 2
		{Library: "clips", Path: "dup/nomatch.mp4", Size: 99, Csig: "DUPCSIG"},                  // rung 2 ambiguous
		{Library: "ghost", Path: "same/path.mp4", Size: 123, Csig: "EXPIRED"},                   // rung 4
		{Library: "ghost", Path: "shared/x.mp4", Size: 0, Csig: ""},                             // rung 4 ambiguous
		{Library: "ghost", Path: "gone.mp4", Size: 999, Title: "Weird Title"},                   // rung 5
		{Library: "ghost", Path: "nowhere.mp4", Size: 1, Csig: "ZZZ", Title: "Nothing Matches"}, // missing
	}
	doc := collectionExport{Format: "tidecomb-collection-export", FormatVersion: 1, Items: items}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	w := jsonReq(t, h, "POST", "/api/collections/import/match", string(body), full)
	if w.Code != http.StatusOK {
		t.Fatalf("match: %d %s", w.Code, w.Body)
	}
	var resp importMatchResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != len(items) {
		t.Fatalf("items: got %d, want %d", len(resp.Items), len(items))
	}

	want := []struct {
		status string
		rung   int
		nCand  int
	}{
		{"matched", 1, 0},
		{"matched", 3, 0},
		{"matched", 2, 0},
		{"ambiguous", 0, 2},
		{"matched", 4, 0},
		{"ambiguous", 0, 2},
		{"matched", 5, 0},
		{"missing", 0, 0},
	}
	for i, w := range want {
		got := resp.Items[i]
		if got.Index != i {
			t.Errorf("item %d: index = %d", i, got.Index)
		}
		if got.Status != w.status {
			t.Errorf("item %d: status = %q, want %q", i, got.Status, w.status)
		}
		if got.Rung != w.rung {
			t.Errorf("item %d: rung = %d, want %d", i, got.Rung, w.rung)
		}
		if len(got.Candidates) != w.nCand {
			t.Errorf("item %d: %d candidates, want %d", i, len(got.Candidates), w.nCand)
		}
		if w.status == "matched" && got.FileID == "" {
			t.Errorf("item %d: matched with no file_id", i)
		}
	}
	if resp.Matched != 5 || resp.Ambiguous != 2 || resp.Missing != 1 {
		t.Errorf("summary: matched=%d ambiguous=%d missing=%d, want 5/2/1",
			resp.Matched, resp.Ambiguous, resp.Missing)
	}
	// The two rung-1/3 items resolve to the same underlying file.
	if resp.Items[0].FileID != resp.Items[1].FileID {
		t.Errorf("rung 1 and rung 3 items should resolve to the same file: %q vs %q",
			resp.Items[0].FileID, resp.Items[1].FileID)
	}
}

// TestCollectionImportMatchRespectsLibraryAccess is the ladder's own
// access-control contract: a file living in a library the caller cannot
// read must never surface, at any rung — reported as missing rather than
// matched or even listed as an ambiguous candidate.
func TestCollectionImportMatchRespectsLibraryAccess(t *testing.T) {
	_, h := importFixture(t)
	createUser(t, h, `{"username":"restricted","password":"passphrase1","roles":{"clips":"admin"}}`)
	restricted := login(t, h, "restricted", "passphrase1")

	// Same csig as the "secret" file seeded in videos2 (unreadable), same
	// path/library mismatch so rung 1/3 can't short-circuit it either.
	doc := collectionExport{Items: []collectionExportItem{
		{Library: "videos2", Path: "elsewhere.mp4", Size: 321, Csig: "SECRETCSIG"},
	}}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	w := jsonReq(t, h, "POST", "/api/collections/import/match", string(body), restricted)
	if w.Code != http.StatusOK {
		t.Fatalf("match: %d %s", w.Code, w.Body)
	}
	var resp importMatchResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "missing" {
		t.Errorf("restricted caller's match = %+v, want a single missing item", resp.Items)
	}
}

func TestCollectionImportMatchValidation(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	if w := jsonReq(t, h, "POST", "/api/collections/import/match", `{"items":[]}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("empty items: got %d, want 400", w.Code)
	}
	if w := jsonReq(t, h, "POST", "/api/collections/import/match", `not json`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON: got %d, want 400", w.Code)
	}
}
