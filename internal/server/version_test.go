package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/discovery"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

var hexID24 = regexp.MustCompile(`^[0-9a-f]{24}$`)

// TestVersionServerIdentity covers the property everything downstream in the
// tracker item is built on: server_id is an opaque id minted once and stable
// across repeated calls (a fresh mint every request would defeat the whole
// point — a client keying per-server state on it would file a new entry on
// every handshake), and server_name falls back to the host name — the same
// discovery.InstanceName the mDNS instance name comes from — when the
// operator has stored no override. GET /api/version is unauthenticated, so
// no token is sent.
func TestVersionServerIdentity(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	read := func() versionInfo {
		t.Helper()
		w := request(t, h, "GET", "/api/version", "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/version = %d, body %s", w.Code, w.Body)
		}
		var v versionInfo
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	first := read()
	if !hexID24.MatchString(first.ServerID) {
		t.Errorf("server_id = %q, want 24 lowercase hex characters", first.ServerID)
	}

	second := read()
	if second.ServerID != first.ServerID {
		t.Errorf("server_id changed between calls: %q then %q, want stable", first.ServerID, second.ServerID)
	}

	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	wantName := discovery.InstanceName(host)
	if first.ServerName != wantName {
		t.Errorf("server_name (no override stored) = %q, want the host name %q", first.ServerName, wantName)
	}
}

// TestVersionServerNameOverride covers the operator's override reaching the
// unauthenticated handshake, and clearing it returning to the host-name
// default rather than to an empty string.
func TestVersionServerNameOverride(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	patchSettings := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	readVersion := func() versionInfo {
		t.Helper()
		var v versionInfo
		if err := json.Unmarshal(request(t, h, "GET", "/api/version", "").Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	if w := patchSettings(`{"server_name":"Mike's Studio"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH /api/settings = %d, body %s", w.Code, w.Body)
	}
	if v := readVersion(); v.ServerName != "Mike's Studio" {
		t.Errorf("server_name after override = %q, want %q", v.ServerName, "Mike's Studio")
	}

	if w := patchSettings(`{"server_name":""}`); w.Code != http.StatusOK {
		t.Fatalf("clearing PATCH /api/settings = %d, body %s", w.Code, w.Body)
	}
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	wantName := discovery.InstanceName(host)
	if v := readVersion(); v.ServerName != wantName {
		t.Errorf("server_name after clearing = %q, want the host name %q", v.ServerName, wantName)
	}
}

// TestVersionOffersSource: the AGPL's offer of source is owed to every user, so
// /api/version (unauthenticated) carries the license and a source link, and an
// operator running a modified build can point the link at their own fork.
func TestVersionOffersSource(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := request(t, h, "GET", "/api/version", "")
	var v versionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.License != License || v.SourceURL != DefaultSourceURL {
		t.Errorf("license/source_url = %q/%q, want %q/%q", v.License, v.SourceURL, License, DefaultSourceURL)
	}

	_, h2 := newServer(Options{Store: mtest.Store(t), Token: "secret", ThumbDir: t.TempDir(), SourceURL: "https://example.test/fork"})
	var v2 versionInfo
	if err := json.Unmarshal(request(t, h2, "GET", "/api/version", "").Body.Bytes(), &v2); err != nil {
		t.Fatal(err)
	}
	if v2.SourceURL != "https://example.test/fork" {
		t.Errorf("override not honored: %q", v2.SourceURL)
	}
}
