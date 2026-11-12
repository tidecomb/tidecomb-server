package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// csigOf pulls the per-file signatures out of a search-shaped response,
// keyed by file id. It decodes into a map so an ABSENT csig key is
// distinguishable from an empty one — the distinction a sync planner
// depends on.
func csigOf(t *testing.T, w interface{ Bytes() []byte }) map[string]any {
	t.Helper()
	var resp struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(w.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := map[string]any{}
	for _, r := range resp.Results {
		id, _ := r["id"].(string)
		out[id] = r["csig"] // nil when the key is absent
	}
	return out
}

// TestSearchEnvelopeCarriesCsig pins the wire contract both offline sync
// planners are built on. A synced file diverges from the server the
// moment a rating, chapter or convert edit rewrites it, and the only
// cheap way for a client to notice is to compare the signature it stored
// against the one in the listing it already fetches. So the signature has
// to be in BOTH responses a planner reads: /api/search, and a
// collection's /items — which is the request Apple's sync pass makes.
//
// Before this, csig was reachable only through GET /files/{id}/raw, one
// request per file per pass, which is exactly why Android's model layer
// says it reads /raw at all. The OpenAPI spec has documented csig on the
// MediaFile wire shape the whole time.
func TestSearchEnvelopeCarriesCsig(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	ctx := context.Background()
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	const sig = "0123456789abcdef0123456789abcdef"
	r5 := 5
	alpha := db.File{ID: alphaID, Library: "clips", Path: "CC/Album/5/a.mp4", Type: "video",
		Size: 16, Mtime: 1, LastSeen: 1, Title: "Alpha", Genre: "CC", Rating: &r5, Csig: sig}
	if err := srv.store.PutFile(ctx, alpha); err != nil {
		t.Fatal(err)
	}

	got := csigOf(t, jsonReq(t, h, "GET", "/api/search?kind=video", "", u1).Body)
	if got[alphaID] != sig {
		t.Errorf("/api/search csig = %v, want %q", got[alphaID], sig)
	}

	// A dynamic collection resolves through the same projection, so the
	// signature must survive that path too — this is the response Apple's
	// planner diffs against, and the whole reason the server change comes
	// before the client one.
	id := createColl(t, h, u1, dynBody("Five star", "video", `{"min_rating":"5"}`))
	w := jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", u1)
	if w.Code != http.StatusOK {
		t.Fatalf("items: %d %s", w.Code, w.Body)
	}
	if got := csigOf(t, w.Body); got[alphaID] != sig {
		t.Errorf("collection items csig = %v, want %q", got[alphaID], sig)
	}

	// Beta has never had its metadata extracted. Its csig key must be
	// absent rather than "", or the first pass after a client learns to
	// compare signatures re-downloads every such file at once.
	for id, v := range csigOf(t, jsonReq(t, h, "GET", "/api/search?kind=video", "", u1).Body) {
		if id != alphaID && v != nil {
			t.Errorf("unextracted file %s sent csig %v, want the key absent", id, v)
		}
	}
}
