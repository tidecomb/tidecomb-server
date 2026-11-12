package server

import (
	"net/http"
	"testing"
)

// TestFreezeCollection is the core contract: freezing resolves the whole
// saved search, in its saved sort/order, and writes it as ordered
// collection_items — after which the collection behaves exactly like a
// hand-curated one, including accepting the writes a dynamic collection
// refuses.
func TestFreezeCollection(t *testing.T) {
	h, _, alphaID := testServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	// The fixture has two videos: Alpha (rating 5, path CC/Album/5/a.mp4)
	// and Beta (unrated, path AA/b.mp4). No sort in the saved query means
	// the default order — library then path — so Beta then Alpha.
	id := createColl(t, h, owner, dynBody("Videos", "video", `{"kind":"video"}`))

	w := jsonReq(t, h, "POST", "/api/collections/"+id+"/freeze", "", owner)
	if w.Code != http.StatusOK {
		t.Fatalf("freeze: %d %s", w.Code, w.Body)
	}
	var c dynColl
	decodeColl(t, w.Body, &c)
	if c.Membership != "static" {
		t.Fatalf("membership = %q, want static", c.Membership)
	}
	if c.ItemCount != 2 {
		t.Fatalf("item_count = %d, want 2", c.ItemCount)
	}
	if c.Query == "" {
		t.Error("query was cleared; it must remain as inert provenance")
	}

	// The materialized order follows the saved sort (default: path), not
	// creation order or an arbitrary one.
	itemsResp := jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", owner)
	ids := resultIDs(t, itemsResp.Body)
	if len(ids) != 2 || ids[1] != alphaID {
		t.Fatalf("items = %v, want Alpha last (path order)", ids)
	}

	// Now static: hand-curation that a dynamic collection refuses now
	// works, because the 409-triggering IsDynamic check is gone.
	if w := jsonReq(t, h, "DELETE", "/api/collections/"+id+"/items/"+alphaID, "", owner); w.Code != http.StatusOK {
		t.Errorf("remove after freeze: got %d, want 200 (%s)", w.Code, w.Body)
	}
	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", owner).Body); len(ids) != 1 {
		t.Errorf("after removing one, items = %v, want 1", ids)
	}
}

// TestFreezeHonoursSavedLimit: "top 1 by rating" must freeze to exactly
// one row, the highest-rated file — not the whole matching set.
func TestFreezeHonoursSavedLimit(t *testing.T) {
	h, _, alphaID := testServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	id := createColl(t, h, owner,
		dynBody("Top rated", "video", `{"kind":"video","sort":"rating","order":"desc","limit":"1"}`))

	w := jsonReq(t, h, "POST", "/api/collections/"+id+"/freeze", "", owner)
	if w.Code != http.StatusOK {
		t.Fatalf("freeze: %d %s", w.Code, w.Body)
	}
	var c dynColl
	decodeColl(t, w.Body, &c)
	if c.ItemCount != 1 {
		t.Fatalf("item_count = %d, want 1 (the saved limit)", c.ItemCount)
	}
	ids := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", owner).Body)
	if len(ids) != 1 || ids[0] != alphaID {
		t.Fatalf("frozen member = %v, want just Alpha (rating 5)", ids)
	}
}

// TestFreezeOwnerOnly: a collection-admin grantee — narrower access than
// the owner is possible, but even at equal access this is restricted to
// the owner, because dynamicQuery resolves through the CALLER's readable
// libraries and freezing anyone else's view would be silent, permanent
// data loss if that view were ever narrower.
func TestFreezeOwnerOnly(t *testing.T) {
	h, _, _ := testServer(t)
	aID := createUser(t, h, `{"username":"agrant","password":"passphrase1","roles":{"clips":"admin"}}`)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")
	agrant := login(t, h, "agrant", "passphrase1")

	id := createColl(t, h, owner, dynBody("Videos", "video", `{"kind":"video"}`))
	if w := jsonReq(t, h, "PUT", "/api/collections/"+id+"/shares/"+aID, `{"role":"admin"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share admin: %d %s", w.Code, w.Body)
	}

	if w := jsonReq(t, h, "POST", "/api/collections/"+id+"/freeze", "", agrant); w.Code != http.StatusForbidden {
		t.Errorf("admin-grantee freeze: got %d, want 403 (owner-only)", w.Code)
	}
	// Untouched: still dynamic.
	var c dynColl
	decodeColl(t, jsonReq(t, h, "GET", "/api/collections/"+id, "", owner).Body, &c)
	if c.Membership != "dynamic" {
		t.Errorf("membership after rejected freeze = %q, want unchanged dynamic", c.Membership)
	}

	if w := jsonReq(t, h, "POST", "/api/collections/"+id+"/freeze", "", owner); w.Code != http.StatusOK {
		t.Errorf("owner freeze: got %d, want 200 (%s)", w.Code, w.Body)
	}
}

// TestFreezeRejectsAlreadyStatic: freezing is one-way, so a second attempt
// (or a freeze on a collection that was never dynamic) is refused rather
// than silently re-resolving nothing.
func TestFreezeRejectsAlreadyStatic(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	id := createColl(t, h, owner, `{"name":"Static","type":"video"}`)
	if w := jsonReq(t, h, "POST", "/api/collections/"+id+"/freeze", "", owner); w.Code != http.StatusConflict {
		t.Errorf("freeze a static collection: got %d, want 409", w.Code)
	}
}
