package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// TestSettings covers the contract the settings page depends on: always-copy is
// OFF for a database that has never been told otherwise (protection against a
// torn whole-file rewrite is unconditional and has no setting — this is only
// the troubleshooting escalation), the choice survives a round trip, and only
// an admin can make it.
func TestSettings(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	read := func() settingsView {
		t.Helper()
		w := request(t, h, "GET", "/api/settings", "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/settings = %d, body %s", w.Code, w.Body)
		}
		var v settingsView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	patch := func(body, token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Unset means off: the standard path already protects media data, so a
	// fresh install must not copy every large video on every edit.
	if read().AlwaysCopyTagWrites {
		t.Error("always_copy_tag_writes must default to false")
	}

	w := patch(`{"always_copy_tag_writes":true}`, "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, body %s", w.Code, w.Body)
	}
	var got settingsView
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.AlwaysCopyTagWrites {
		t.Error("PATCH response should report the new value (true)")
	}
	if !read().AlwaysCopyTagWrites {
		t.Error("the enabled setting did not persist")
	}

	// A field the patch omits is left alone, not reset to its default.
	if w := patch(`{}`, "secret"); w.Code != http.StatusOK {
		t.Fatalf("empty PATCH = %d, body %s", w.Code, w.Body)
	}
	if !read().AlwaysCopyTagWrites {
		t.Error("an empty patch must not reset the setting to its default")
	}

	if w := patch(`{"always_copy_tag_writes":false}`, "secret"); w.Code != http.StatusOK {
		t.Fatalf("re-disable PATCH = %d, body %s", w.Code, w.Body)
	}
	if read().AlwaysCopyTagWrites {
		t.Error("the setting did not go back off")
	}

	if w := patch(`{"always_copy_tag_writes":true}`, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated PATCH = %d, want 401", w.Code)
	}
	if w := patch(`not json`, "secret"); w.Code != http.StatusBadRequest {
		t.Errorf("malformed PATCH = %d, want 400", w.Code)
	}
}

// TestLogLevelSetting covers the one setting that is deliberately both a flag
// and a stored value: the stored one overrides, takes effect without a
// restart, and clearing it returns to what the flag asked for.
func TestLogLevelSetting(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	if _, err := telemetry.Init(telemetry.Options{
		Level: slog.LevelWarn, File: telemetry.FileOff, Stderr: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}

	read := func() settingsView {
		t.Helper()
		w := request(t, h, "GET", "/api/settings", "secret")
		var v settingsView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	patch := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Unset: no override, and the effective level is the flag's.
	if v := read(); v.LogLevel != "" || v.LogLevelEffective != "WARN" {
		t.Errorf("unset: log_level=%q effective=%q, want \"\" and WARN", v.LogLevel, v.LogLevelEffective)
	}

	if w := patch(`{"log_level":"debug"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, body %s", w.Code, w.Body)
	}
	if telemetry.Level() != slog.LevelDebug {
		t.Error("the stored level was not applied to the running server")
	}
	if v := read(); v.LogLevel != "debug" || v.LogLevelEffective != "DEBUG" {
		t.Errorf("after set: %+v", v)
	}

	// A typo must be rejected rather than stored to fail on every future start.
	if w := patch(`{"log_level":"verbose"}`); w.Code != http.StatusBadRequest {
		t.Errorf("bad level = %d, want 400", w.Code)
	}
	if telemetry.Level() != slog.LevelDebug {
		t.Error("a rejected level must not change the running level")
	}

	// Clearing returns to the flag's level, not to wherever the override left it.
	if w := patch(`{"log_level":""}`); w.Code != http.StatusOK {
		t.Fatalf("clear = %d, body %s", w.Code, w.Body)
	}
	if telemetry.Level() != slog.LevelWarn {
		t.Errorf("after clearing, level = %v, want the flag's WARN", telemetry.Level())
	}
	if v := read(); v.LogLevel != "" {
		t.Errorf("after clearing, log_level = %q, want empty", v.LogLevel)
	}
}

// TestAnnounceSetting covers the mDNS toggle: it defaults to on, the choice
// round-trips, and — the point of the narrow-only design — the availability
// ceiling from AnnounceOptions is reported independently of the stored
// choice and does not change when the setting is patched. newTestServer
// builds its Options with a zero-value Announce (Available: false), which
// this test relies on to stay hermetic: applyAnnounce must never open a real
// mDNS socket when the deployment ceiling forbids it, whatever the setting
// says.
func TestAnnounceSetting(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	read := func() settingsView {
		t.Helper()
		w := request(t, h, "GET", "/api/settings", "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/settings = %d, body %s", w.Code, w.Body)
		}
		var v settingsView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	patch := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Unset means on: the flag/loopback heuristic decides whether
	// advertising is possible at all, and this setting only takes it away.
	if v := read(); !v.AnnounceEnabled {
		t.Error("announce_enabled must default to true")
	}
	if v := read(); v.AnnounceAvailable {
		t.Error("announce_available should reflect the test server's zero-value Announce (false)")
	}
	if v := read(); v.AnnounceExternal {
		t.Error("announce_external should reflect the test server's zero-value Announce (false)")
	}

	if w := patch(`{"announce_enabled":false}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, body %s", w.Code, w.Body)
	}
	if v := read(); v.AnnounceEnabled {
		t.Error("the disabled setting did not persist")
	}
	// Turning the setting off must not touch the ceiling.
	if v := read(); v.AnnounceAvailable {
		t.Error("announce_available must not change when the setting is patched")
	}

	if w := patch(`{"announce_enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("re-enable PATCH = %d, body %s", w.Code, w.Body)
	}
	if v := read(); !v.AnnounceEnabled {
		t.Error("the setting did not go back on")
	}
}

// TestServerNameSetting covers the one writable field on an otherwise
// read-only page: it defaults to the host name, the override round-trips
// through GET, and it survives alongside every other field an empty PATCH
// must leave untouched.
func TestServerNameSetting(t *testing.T) {
	srv, h, _, _ := newTestServer(t)

	read := func() settingsView {
		t.Helper()
		w := request(t, h, "GET", "/api/settings", "secret")
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/settings = %d, body %s", w.Code, w.Body)
		}
		var v settingsView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	patch := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Unset: the effective name is this test server's resolved host name,
	// never empty.
	if v := read(); v.ServerName == "" || v.ServerName != srv.hostName {
		t.Errorf("server_name (unset) = %q, want the host name %q", v.ServerName, srv.hostName)
	}

	if w := patch(`{"server_name":"Sam's Studio"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, body %s", w.Code, w.Body)
	}
	if v := read(); v.ServerName != "Sam's Studio" {
		t.Errorf("server_name after override = %q, want %q", v.ServerName, "Sam's Studio")
	}

	// An empty PATCH leaves the override alone.
	if w := patch(`{}`); w.Code != http.StatusOK {
		t.Fatalf("empty PATCH = %d, body %s", w.Code, w.Body)
	}
	if v := read(); v.ServerName != "Sam's Studio" {
		t.Error("an empty patch must not reset server_name")
	}

	// Clearing returns to the host-name default, not to an empty string.
	if w := patch(`{"server_name":""}`); w.Code != http.StatusOK {
		t.Fatalf("clear PATCH = %d, body %s", w.Code, w.Body)
	}
	if v := read(); v.ServerName != srv.hostName {
		t.Errorf("server_name after clearing = %q, want the host name %q", v.ServerName, srv.hostName)
	}
}

// TestAnnounceStatusReportsFailure covers the gap the macOS "not advertised"
// bug came from: announce_enabled/announce_available only say advertising is
// *permitted*, and discovery.Advertise can still fail — a firewall, or (a
// plausible but as yet untested Windows failure mode) another process
// already holding UDP 5353. announce_active/announce_error must reflect that
// failure rather than let a client assume success from availability alone.
//
// Available: true with Port: 0 forces discovery.Advertise's own port check
// to fail deterministically, with no real socket involved — see
// discovery.Advertise's "invalid port" guard — which is what keeps this
// hermetic like every other test here.
func TestAnnounceStatusReportsFailure(t *testing.T) {
	store := mtest.Store(t)
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(),
		Announce: AnnounceOptions{Available: true, Instance: "test", Port: 0}})

	w := request(t, h, "GET", "/api/settings", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d, body %s", w.Code, w.Body)
	}
	var v settingsView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if !v.AnnounceAvailable {
		t.Error("announce_available should reflect Announce.Available (true)")
	}
	if v.AnnounceActive {
		t.Error("announce_active must be false when discovery.Advertise failed")
	}
	if v.AnnounceError == "" {
		t.Error("announce_error must carry the failure, not just log it")
	}
}

// TestHomeScreenSetting: an unset home screen reads as "newest" (a first
// visit shows media, not an empty page), "blank" round-trips, and anything
// else is refused without being stored.
func TestHomeScreenSetting(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	read := func() string {
		t.Helper()
		w := request(t, h, "GET", "/api/settings", "secret")
		var v settingsView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v.HomeScreen
	}
	patch := func(body string) int {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	if got := read(); got != "newest" {
		t.Errorf("default home_screen = %q, want newest", got)
	}
	if code := patch(`{"home_screen":"blank"}`); code != http.StatusOK {
		t.Fatalf("PATCH blank = %d", code)
	}
	if got := read(); got != "blank" {
		t.Errorf("home_screen = %q after setting blank", got)
	}
	if code := patch(`{"home_screen":"oldest"}`); code != http.StatusBadRequest {
		t.Errorf("PATCH oldest = %d, want 400", code)
	}
	if got := read(); got != "blank" {
		t.Errorf("a refused value changed the setting to %q", got)
	}
}

// TestLanguageSetting: an unset language reads as "en", "en" round-trips,
// and a language nothing is translated into is refused without being
// stored, so the setting never claims more than the dashboard has.
func TestLanguageSetting(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	read := func() string {
		t.Helper()
		w := request(t, h, "GET", "/api/settings", "secret")
		var v settingsView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v.Language
	}
	patch := func(body string) int {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	if got := read(); got != "en" {
		t.Errorf("default language = %q, want en", got)
	}
	// The choices are served, so clients keep no copy of their own.
	var v settingsView
	json.Unmarshal(request(t, h, "GET", "/api/settings", "secret").Body.Bytes(), &v)
	if !slices.Equal(v.Languages, db.Languages) {
		t.Errorf("languages = %v, want db.Languages %v", v.Languages, db.Languages)
	}
	if code := patch(`{"language":"en"}`); code != http.StatusOK {
		t.Fatalf("PATCH en = %d", code)
	}
	if code := patch(`{"language":"fr"}`); code != http.StatusBadRequest {
		t.Errorf("PATCH fr = %d, want 400", code)
	}
	if got := read(); got != "en" {
		t.Errorf("a refused value changed the setting to %q", got)
	}
}
