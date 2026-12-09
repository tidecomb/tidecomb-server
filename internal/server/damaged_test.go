package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// The damaged-files overview (TC-0231) merges the per-library diagnostics'
// damage findings, under the same per-library gate: library admin.
func TestDamagedFilesOverview(t *testing.T) {
	s, h, _, _ := newTestServer(t)
	ctx := context.Background()

	// "clips" (from newTestServer, mounted) plus an offline library and one
	// with diagnostics off.
	for _, lib := range []config.Library{
		{ID: "movies", Name: "Movies", Path: filepath.Join(t.TempDir(), "gone"), Type: config.MediaTypeVideo},
		{ID: "music", Name: "Music", Path: t.TempDir(), Type: config.MediaTypeAudio, Diagnostics: config.DiagnosticsOff},
	} {
		if err := s.store.CreateLibrary(ctx, &lib); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.AppendEvents(ctx, []db.LibraryEvent{
		{Library: "clips", TS: 1, Level: db.LevelWarn, Event: db.EventTrailingData, FileID: "c1", Path: "a.mp4", Detail: "16 B of stray data"},
		{Library: "clips", TS: 2, Level: db.LevelWarn, Event: db.EventEditListReplays, FileID: "c1", Path: "a.mp4"},
		{Library: "clips", TS: 3, Level: db.LevelError, Event: db.EventExtractFailed, FileID: "c2", Path: "b.mp4"},
		{Library: "movies", TS: 4, Level: db.LevelError, Event: db.EventMediaIncomplete, FileID: "m1", Path: "c.mp4", Detail: "the last 30.6 s"},
	}); err != nil {
		t.Fatal(err)
	}

	get := func(cookie *http.Cookie) damagedResponse {
		t.Helper()
		var rec *httptest.ResponseRecorder
		if cookie == nil {
			rec = adminReq(t, h, "GET", "/api/libraries/damaged", "")
		} else {
			rec = jsonReq(t, h, "GET", "/api/libraries/damaged", "", cookie)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("GET damaged: %d %s", rec.Code, rec.Body)
		}
		var resp damagedResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// The global admin sees both libraries' damage: two files, error first,
	// the offline library marked, extract_failed left out.
	resp := get(nil)
	if resp.Files != 2 || len(resp.Items) != 2 || resp.Truncated {
		t.Fatalf("admin: %+v", resp)
	}
	m, c := resp.Items[0], resp.Items[1]
	if m.FileID != "m1" || !m.Offline || m.LibraryName != "Movies" || m.Findings[0].Detail != "the last 30.6 s" {
		t.Errorf("first item = %+v, want the offline library's truncated file", m)
	}
	if c.FileID != "c1" || c.Offline || len(c.Findings) != 2 {
		t.Errorf("second item = %+v, want clips' file with both findings", c)
	}
	if len(resp.NotRecorded) != 1 || resp.NotRecorded[0].Library != "music" {
		t.Errorf("not_recorded = %+v, want music", resp.NotRecorded)
	}

	// A library admin of clips alone sees only clips.
	createUser(t, h, `{"username":"libadmin","password":"passphrase1","roles":{"clips":"admin","movies":"viewer"}}`)
	resp = get(login(t, h, "libadmin", "passphrase1"))
	if resp.Files != 1 || resp.Items[0].Library != "clips" || len(resp.NotRecorded) != 0 {
		t.Errorf("library admin: %+v", resp)
	}

	// A viewer gets an empty overview, not a 403.
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	resp = get(login(t, h, "viewer1", "passphrase1"))
	if resp.Files != 0 || len(resp.Items) != 0 || resp.Items == nil || resp.NotRecorded == nil {
		t.Errorf("viewer: %+v (items and not_recorded must be [] not null)", resp)
	}

	// The literal segment is not swallowed by /api/libraries/{id}/…, and
	// {id} routes still resolve.
	if w := adminReq(t, h, "GET", "/api/libraries/clips/events", ""); w.Code != http.StatusOK {
		t.Errorf("events route: %d", w.Code)
	}
}
