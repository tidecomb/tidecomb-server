package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// TestSearchRelevanceOrder hits GET /api/search?q=... end-to-end and
// checks that a file matching every query word outranks one matching
// only some, with no sort param sent — relevance is the implicit
// default. The package-level mechanics (bm25 weighting, the
// resolveRelevance decision) are covered in internal/search; this only
// confirms the HTTP layer wires q/sort through to it and doesn't clobber
// the default the way an explicit sort=path would. Fixture data is
// entirely made up, not drawn from any real search or library.
func TestSearchRelevanceOrder(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	docs := []db.File{
		{Library: "clips", Path: "songs/full-match.mp4", Type: "video",
			Title: "Quartz", Artist: "River Meadow", Size: 1, Mtime: 1, LastSeen: 1},
		{Library: "clips", Path: "songs/single-word.mp4", Type: "video",
			Title: "Unrelated", Comment: "meadow somewhere else", Size: 1, Mtime: 1, LastSeen: 1},
	}
	for _, d := range docs {
		if err := srv.store.PutFile(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	w := request(t, h, "GET", "/api/search?library=clips&q=quartz+river+meadow", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("search: got %d: %s", w.Code, w.Body)
	}
	var resp struct {
		Results []struct {
			Path string `json:"path"`
		} `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(resp.Results), resp.Results)
	}
	if resp.Results[0].Path != "songs/full-match.mp4" {
		t.Errorf("first result = %q, want the file matching all 3 words first (no sort param sent, relevance is the default)", resp.Results[0].Path)
	}

	// An explicit sort still overrides the default, same as at the
	// package level.
	w = request(t, h, "GET", "/api/search?library=clips&q=quartz+river+meadow&sort=path", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("search: got %d: %s", w.Code, w.Body)
	}
	resp.Results = nil
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 2 || resp.Results[0].Path != "songs/full-match.mp4" {
		t.Fatalf("sort=path: got %+v", resp.Results)
	}
	// "full-match.mp4" < "single-word.mp4" alphabetically too, so this
	// alone doesn't distinguish the two orderings — the meaningful check
	// is the invalid-sort=relevance-with-no-q case below and the
	// package-level TestSearchRelevance, which does distinguish them.

	// sort=relevance with no q is rejected by the API too.
	w = request(t, h, "GET", "/api/search?library=clips&sort=relevance", "secret")
	if w.Code != http.StatusBadRequest {
		t.Errorf("sort=relevance with no q: got %d, want 400", w.Code)
	}
}
