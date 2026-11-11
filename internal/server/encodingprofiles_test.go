package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func jsonRequest(t *testing.T, h http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// clearSeededEncodingProfilesHTTP deletes every profile seedEncodingProfilesOnce
// wrote when the test's fresh store was opened (see db.seedEncodingProfilesOnce),
// through the same HTTP surface these tests exercise, so a test asserting
// an exact profile list is not tripped up by the four the server already
// carries — mirroring decision 5's "ordinary, deletable" stance and
// internal/db's own clearSeededEncodingProfiles test helper.
func clearSeededEncodingProfilesHTTP(t *testing.T, h http.Handler) {
	t.Helper()
	w := request(t, h, "GET", "/api/encoding-profiles", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET list = %d, body %s", w.Code, w.Body)
	}
	var listed struct {
		Profiles []encodingProfileInfo `json:"profiles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	for _, p := range listed.Profiles {
		if w := jsonRequest(t, h, "DELETE", "/api/encoding-profiles/"+p.ID, "", "secret"); w.Code != http.StatusNoContent {
			t.Fatalf("deleting seeded profile %q: %d %s", p.Name, w.Code, w.Body)
		}
	}
}

// TestEncodingProfilesCRUD exercises create/list/update/delete and the
// name-uniqueness and crf/audio_bitrate validation the HTTP layer adds on
// top of internal/db's own storage-shape test.
func TestEncodingProfilesCRUD(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	clearSeededEncodingProfilesHTTP(t, h)

	// Reading the (now empty) list needs no admin, only auth.
	w := request(t, h, "GET", "/api/encoding-profiles", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET list = %d, body %s", w.Code, w.Body)
	}
	var listed struct {
		Profiles []encodingProfileInfo `json:"profiles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Profiles) != 0 {
		t.Fatalf("expected no profiles after clearing the seeded ones, got %+v", listed.Profiles)
	}

	// Create requires the admin token. No codec given: stored (and
	// reported) empty, meaning "use the default" (h265) — the same
	// empty-means-default convention audio_bitrate still uses; crf has no
	// such convention (it is always an explicit number, decision 3 of the
	// encode UI overhaul tracker item).
	create := `{"name":"Archive","crf":22,"audio_bitrate":"256k"}`
	if w := jsonRequest(t, h, "POST", "/api/encoding-profiles", create, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create = %d, want 401", w.Code)
	}
	w = jsonRequest(t, h, "POST", "/api/encoding-profiles", create, "secret")
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, body %s", w.Code, w.Body)
	}
	var p encodingProfileInfo
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.ID == "" || p.Name != "Archive" || p.Codec != "" || p.CRF != 22 || p.AudioBitrate != "256k" {
		t.Fatalf("unexpected created profile: %+v", p)
	}
	// The wire keys must actually be lowercase, not merely decodable as
	// such: json.Unmarshal matches Go field names case-insensitively, so
	// decoding into db.EncodingProfile (which carries no json tags — see
	// encodingProfileInfo's own doc comment) would silently succeed even
	// against the capitalized "ID"/"Name"/… this endpoint used to send
	// before that struct existed. A real (strictly-cased) JS/TS client
	// would not get that grace, which is exactly how this shipped once.
	if !strings.Contains(w.Body.String(), `"id":"`) || strings.Contains(w.Body.String(), `"ID":"`) {
		t.Fatalf("wire keys are not lowercase: %s", w.Body)
	}

	// A bogus crf/audio_bitrate/codec is refused, never stored unmapped —
	// the internal/photoconvert lesson this whole feature is built around.
	bad := `{"name":"Bogus","crf":99,"audio_bitrate":"256k"}`
	if w := jsonRequest(t, h, "POST", "/api/encoding-profiles", bad, "secret"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad crf create = %d, want 400, body %s", w.Code, w.Body)
	}
	badNeg := `{"name":"Bogus3","crf":-1,"audio_bitrate":"256k"}`
	if w := jsonRequest(t, h, "POST", "/api/encoding-profiles", badNeg, "secret"); w.Code != http.StatusBadRequest {
		t.Fatalf("negative crf create = %d, want 400, body %s", w.Code, w.Body)
	}
	badCodec := `{"name":"Bogus2","codec":"vp9","crf":22}`
	if w := jsonRequest(t, h, "POST", "/api/encoding-profiles", badCodec, "secret"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad codec create = %d, want 400, body %s", w.Code, w.Body)
	}

	// A duplicate name is a 409, not a silent second row.
	if w := jsonRequest(t, h, "POST", "/api/encoding-profiles", create, "secret"); w.Code != http.StatusConflict {
		t.Fatalf("duplicate name create = %d, want 409", w.Code)
	}

	// Update, partial: only crf changes.
	w = jsonRequest(t, h, "PATCH", "/api/encoding-profiles/"+p.ID, `{"crf":32}`, "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("patch = %d, body %s", w.Code, w.Body)
	}
	var updated encodingProfileInfo
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Archive" || updated.Codec != "" || updated.CRF != 32 || updated.AudioBitrate != "256k" {
		t.Fatalf("unexpected profile after patch: %+v", updated)
	}

	// Switching codec must not touch the stored crf number — unlike the
	// retired Quality enum, a raw CRF is not re-resolved per codec; the
	// caller who wants a different number for the new codec sets it
	// explicitly.
	w = jsonRequest(t, h, "PATCH", "/api/encoding-profiles/"+p.ID, `{"codec":"h264"}`, "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("patch codec = %d, body %s", w.Code, w.Body)
	}
	var recoded encodingProfileInfo
	if err := json.Unmarshal(w.Body.Bytes(), &recoded); err != nil {
		t.Fatal(err)
	}
	if recoded.Codec != "h264" || recoded.CRF != 32 {
		t.Fatalf("unexpected profile after codec patch: %+v", recoded)
	}

	// Setting it as the server's default, then deleting it, must clear the
	// pointer rather than leave it dangling.
	if w := jsonRequest(t, h, "PATCH", "/api/settings",
		`{"default_encoding_profile":"`+p.ID+`"}`, "secret"); w.Code != http.StatusOK {
		t.Fatalf("set default = %d, body %s", w.Code, w.Body)
	}
	if w := jsonRequest(t, h, "DELETE", "/api/encoding-profiles/"+p.ID, "", "secret"); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, body %s", w.Code, w.Body)
	}
	w = request(t, h, "GET", "/api/settings", "secret")
	var settings settingsView
	if err := json.Unmarshal(w.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.DefaultEncodingProfile != "" {
		t.Fatalf("default_encoding_profile should have been cleared, got %q", settings.DefaultEncodingProfile)
	}
}

// TestSettingsRejectsUnknownDefaultEncodingProfile guards against a typo'd
// id silently reading back as "no default" everywhere else that reads it.
func TestSettingsRejectsUnknownDefaultEncodingProfile(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := jsonRequest(t, h, "PATCH", "/api/settings", `{"default_encoding_profile":"nonexistent"}`, "secret")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("patch with unknown profile id = %d, want 400, body %s", w.Code, w.Body)
	}
}
