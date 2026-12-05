package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestSettingsSplitByRole: a non-admin reads the fields the dashboard and
// clients use outside the Server page, and none of the operational ones
// (TC-0182 finding 9). An admin's document is unchanged. Keys are checked
// for presence, not value: absent is the contract, not zero.
func TestSettingsSplitByRole(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")

	keys := func(w *httptest.ResponseRecorder) map[string]json.RawMessage {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/settings = %d: %s", w.Code, w.Body)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	public := []string{"server_name", "always_copy_tag_writes", "backfill_date_from_mtime",
		"default_encoding_profile", "job_history_enabled", "job_history_days",
		"password_policy", "password_min_length", "home_screen", "language"}
	operational := []string{"log_level", "log_level_effective", "log_file",
		"metrics_enabled", "metrics_available", "announce_enabled", "announce_available",
		"announce_external", "announce_active", "transcode", "hover_cache_max_bytes",
		"password_policy_floor", "password_policy_stored", "network_reachable"}

	v := keys(jsonReq(t, h, "GET", "/api/settings", "", viewer))
	for _, k := range public {
		if _, ok := v[k]; !ok {
			t.Errorf("viewer: %q missing; the Libraries page or Encode dialog reads it", k)
		}
	}
	for _, k := range append(operational, "announce_error") {
		if _, ok := v[k]; ok {
			t.Errorf("viewer: operational field %q present", k)
		}
	}

	a := keys(request(t, h, "GET", "/api/settings", "secret"))
	for _, k := range append(public, operational...) {
		if _, ok := a[k]; !ok {
			t.Errorf("admin: %q missing", k)
		}
	}

	// Writing stays admin-only.
	if w := jsonReq(t, h, "PATCH", "/api/settings", `{"server_name":"x"}`, viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer PATCH = %d, want 403", w.Code)
	}
}
