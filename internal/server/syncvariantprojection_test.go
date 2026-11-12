package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// variantOf pulls variant_ext/variant_size out of a search-shaped response,
// keyed by file id, into a map so an ABSENT key is distinguishable from a
// present one — mirrors csigOf in csigprojection_test.go, which this test
// is modelled on (per the tracker item's own verification note).
func variantOf(t *testing.T, w interface{ Bytes() []byte }) map[string]map[string]any {
	t.Helper()
	var resp struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(w.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := map[string]map[string]any{}
	for _, r := range resp.Results {
		id, _ := r["id"].(string)
		out[id] = map[string]any{"ext": r["variant_ext"], "size": r["variant_size"]}
	}
	return out
}

// TestCollectionItemsProjectVariant pins stage 4's wire contract: a
// GET /collections/{id}/items response carries variant_ext/variant_size for
// a member whose own bitrate exceeds its collection's sync_max_bitrate cap,
// and omits both for everything else — a source already under the cap, a
// collection with no cap at all, and (since this is collection-scoped
// business, not a fact about the file itself) plain /api/search.
func TestCollectionItemsProjectVariant(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	hi := db.File{ID: db.NewID(), Library: "clips", Path: "hi.flac", Type: "audio",
		Size: 32_000_000, Mtime: 1, LastSeen: 1, Title: "High bitrate",
		Audio: &db.AudioMeta{Bitrate: 256_000}}
	lo := db.File{ID: db.NewID(), Library: "clips", Path: "lo.m4a", Type: "audio",
		Size: 4_000_000, Mtime: 1, LastSeen: 1, Title: "Already low",
		Audio: &db.AudioMeta{Bitrate: 96_000}}
	if err := srv.store.PutFile(ctx, hi); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.PutFile(ctx, lo); err != nil {
		t.Fatal(err)
	}

	capped := createColl(t, h, owner, `{"name":"Capped","type":"audio","sync_max_bitrate":"128k"}`)
	uncapped := createColl(t, h, owner, `{"name":"Uncapped","type":"audio"}`)
	for _, cid := range []string{capped, uncapped} {
		if w := jsonReq(t, h, "POST", "/api/collections/"+cid+"/items",
			`{"file_ids":["`+hi.ID+`","`+lo.ID+`"]}`, owner); w.Code != http.StatusOK {
			t.Fatalf("add items to %s: %d %s", cid, w.Code, w.Body)
		}
	}

	got := variantOf(t, jsonReq(t, h, "GET", "/api/collections/"+capped+"/items", "", owner).Body)
	if ext, _ := got[hi.ID]["ext"].(string); ext != "m4a" {
		t.Errorf("capped/hi variant_ext = %v, want %q", got[hi.ID]["ext"], "m4a")
	}
	// 32_000_000 bytes at 256k scaled to 128k -> half.
	const wantSize = float64(16_000_000)
	if size, ok := got[hi.ID]["size"].(float64); !ok || size != wantSize {
		t.Errorf("capped/hi variant_size = %v, want %v", got[hi.ID]["size"], wantSize)
	}
	// Already under the cap: no variant, sync the original.
	if got[lo.ID]["ext"] != nil || got[lo.ID]["size"] != nil {
		t.Errorf("capped/lo should carry no variant (already under cap): %+v", got[lo.ID])
	}

	// No cap on this collection at all: nothing gets a variant, even
	// though the same over-cap file is a member.
	gotUncapped := variantOf(t, jsonReq(t, h, "GET", "/api/collections/"+uncapped+"/items", "", owner).Body)
	for id, v := range gotUncapped {
		if v["ext"] != nil || v["size"] != nil {
			t.Errorf("uncapped collection stamped a variant on %s: %+v", id, v)
		}
	}

	// Plain /api/search never computes this — it has no collection (and so
	// no cap) in scope, even for the same over-cap file.
	gotSearch := variantOf(t, jsonReq(t, h, "GET", "/api/search?kind=audio", "", owner).Body)
	for id, v := range gotSearch {
		if v["ext"] != nil || v["size"] != nil {
			t.Errorf("/api/search stamped a variant on %s: %+v", id, v)
		}
	}
}
