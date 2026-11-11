package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

func decodeDedupe(t *testing.T, body []byte) dedupeResp {
	t.Helper()
	var got dedupeResp
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	return got
}

// The seeded fixture stores files without a csig, so the probe should
// find nothing until one is stamped.
func TestDedupeReportsOnlyKnownSignatures(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	ctx := t.Context()
	if err := srv.store.ApplyPatches(ctx, []db.Patch{{ID: alphaID,
		Set: map[string]any{"csig": "known-signature"}}}); err != nil {
		t.Fatal(err)
	}

	w := postJSON(t, h, "/api/files/dedupe", "secret", dedupeReq{
		Library: "clips",
		Csigs:   []string{"known-signature", "never-seen"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	got := decodeDedupe(t, w.Body.Bytes())
	if len(got.Known) != 1 || got.Known[0] != "known-signature" {
		t.Fatalf("known = %v, want [known-signature]", got.Known)
	}
	if got.Checked != 2 {
		t.Errorf("checked = %d, want 2", got.Checked)
	}
}

// An empty answer must encode as [] rather than null, so a client can
// iterate it without special-casing.
func TestDedupeEmptyAnswerIsAnArray(t *testing.T) {
	h, _, _ := testServer(t)
	w := postJSON(t, h, "/api/files/dedupe", "secret", dedupeReq{
		Library: "clips", Csigs: []string{"nothing-here"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["known"]) != "[]" {
		t.Errorf("known = %s, want []", raw["known"])
	}
}

// A typo in the library name must not read as "you have none of these",
// which would make a client re-upload an entire camera roll.
func TestDedupeUnknownLibraryIs404(t *testing.T) {
	h, _, _ := testServer(t)
	w := postJSON(t, h, "/api/files/dedupe", "secret", dedupeReq{
		Library: "typo", Csigs: []string{"x"},
	})
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404: %s", w.Code, w.Body.String())
	}
}

func TestDedupeRequiresLibrary(t *testing.T) {
	h, _, _ := testServer(t)
	w := postJSON(t, h, "/api/files/dedupe", "secret", dedupeReq{Csigs: []string{"x"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", w.Code)
	}
}

func TestDedupeRejectsOversizedBatch(t *testing.T) {
	h, _, _ := testServer(t)
	csigs := make([]string, maxDedupeProbe+1)
	for i := range csigs {
		csigs[i] = "sig"
	}
	w := postJSON(t, h, "/api/files/dedupe", "secret", dedupeReq{Library: "clips", Csigs: csigs})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", w.Code)
	}
}

func TestDedupeRequiresAuth(t *testing.T) {
	h, _, _ := testServer(t)
	w := postJSON(t, h, "/api/files/dedupe", "", dedupeReq{Library: "clips"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", w.Code)
	}
}

// The capability must be advertised, or a client has no way to know the
// probe exists.
func TestDedupeCapabilityAdvertised(t *testing.T) {
	h, _, _ := testServer(t)
	w := request(t, h, "GET", "/api/version", "secret")
	var info versionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	for _, c := range info.Capabilities {
		if c == "files.dedupe" {
			return
		}
	}
	t.Errorf("files.dedupe not advertised: %v", info.Capabilities)
}
