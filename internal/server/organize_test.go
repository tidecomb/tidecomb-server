package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// postJSON issues an authenticated POST with a JSON body.
func postJSON(t *testing.T, h http.Handler, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", path, bytes.NewReader(buf))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// organizeServer seeds an audio library with a structure template and two
// files under incoming/, returning the handler, store, base path, and the
// files' ids by a short key.
func organizeServer(t *testing.T) (http.Handler, *db.Store, string, map[string]string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	write := func(rel string) {
		p := filepath.Join(libPath, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("audio-"+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("incoming/hello.m4a")
	write("incoming/loser.m4a")

	lib := config.Library{
		ID: "music", Name: "Music", Path: libPath,
		Type: config.MediaTypeAudio, Structure: "{album_artist}/{album}/{title}",
	}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	ids := map[string]string{}
	// hello has a full set of tags and is filed by the template; loser has
	// no album, so the template cannot say where it belongs and it is set
	// aside in the inbox instead of being filed under "Unknown Album".
	hello := db.File{ID: db.NewID(), Library: "music", Path: "incoming/hello.m4a", Type: "audio",
		Size: 10, Mtime: 1, LastSeen: 1, Title: "Hello", AlbumArtist: "Adele", Album: "25"}
	loser := db.File{ID: db.NewID(), Library: "music", Path: "incoming/loser.m4a", Type: "audio",
		Size: 10, Mtime: 1, LastSeen: 1, Title: "Loser", AlbumArtist: "Beck"}
	for _, f := range []db.File{hello, loser} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	ids["hello"] = hello.ID
	ids["loser"] = loser.ID

	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath, ids
}

func TestOrganizeSummaryAndApply(t *testing.T) {
	h, s, libPath, ids := organizeServer(t)
	ctx := context.Background()
	sel := map[string]any{"selector": map[string]any{"ids": []string{ids["hello"], ids["loser"]}}}

	// --- summary: previews targets, moves nothing ---
	w := postJSON(t, h, "/api/files/organize/summary", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("summary code %d: %s", w.Code, w.Body)
	}
	var sum organizeSummaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 2 {
		t.Fatalf("planned = %d, want 2; moves = %+v", sum.Planned, sum.Moves)
	}
	want := map[string]string{
		ids["hello"]: "Adele/25/Hello.m4a",
		// Set aside under its own current name, not renamed from a tag it
		// does not have.
		ids["loser"]: "Inbox/loser.m4a",
	}
	wantStatus := map[string]string{
		ids["hello"]: orgPlanned,
		ids["loser"]: orgToInbox,
	}
	for _, m := range sum.Moves {
		if m.Status != wantStatus[m.ID] {
			t.Errorf("%s: status %s, want %s", m.From, m.Status, wantStatus[m.ID])
		}
		if m.To != want[m.ID] {
			t.Errorf("%s: target %q, want %q", m.From, m.To, want[m.ID])
		}
	}
	if _, err := os.Stat(filepath.Join(libPath, "Adele", "25", "Hello.m4a")); err == nil {
		t.Fatal("summary must not move files on disk")
	}

	// --- apply: moves the planned files and updates the index ---
	w = postJSON(t, h, "/api/files/organize", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res organizeResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Moved != 2 {
		t.Fatalf("moved = %d, want 2; failed=%+v skipped=%+v", res.Moved, res.Failed, res.Skipped)
	}
	for _, rel := range []string{"Adele/25/Hello.m4a", "Inbox/loser.m4a"} {
		if _, err := os.Stat(filepath.Join(libPath, filepath.FromSlash(rel))); err != nil {
			t.Errorf("expected file at %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(libPath, "incoming", "hello.m4a")); !os.IsNotExist(err) {
		t.Errorf("source incoming/hello.m4a should be gone, stat err = %v", err)
	}

	// The record kept its id and now points at the new path.
	rel, _, _, err := s.FileIdentity(ctx, ids["hello"])
	if err != nil {
		t.Fatalf("FileIdentity: %v", err)
	}
	if rel != "Adele/25/Hello.m4a" {
		t.Errorf("stored path = %q, want Adele/25/Hello.m4a", rel)
	}

	// --- idempotent: a second run finds everything already in place ---
	w = postJSON(t, h, "/api/files/organize/summary", "secret", sel)
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 0 {
		t.Errorf("second summary planned = %d, want 0", sum.Planned)
	}
	for _, m := range sum.Moves {
		if m.Status != orgAlreadyInPlace {
			t.Errorf("%s: status %s, want already_in_place", m.From, m.Status)
		}
	}
}

// TestOrganizeCollision verifies two files whose metadata renders to the
// same target don't clobber each other: the first moves, the second fails
// with a dest_exists reason (never an overwrite).
func TestOrganizeCollision(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	for _, rel := range []string{"in/one.m4a", "in/two.m4a"} {
		p := filepath.Join(libPath, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib := config.Library{ID: "music", Name: "Music", Path: libPath,
		Type: config.MediaTypeAudio, Structure: "{album_artist}/{album}/{title}"}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	// Identical descriptive tags -> identical target path.
	one := db.File{ID: db.NewID(), Library: "music", Path: "in/one.m4a", Type: "audio",
		Size: 5, Mtime: 1, LastSeen: 1, Title: "Dup", AlbumArtist: "X", Album: "Y"}
	two := db.File{ID: db.NewID(), Library: "music", Path: "in/two.m4a", Type: "audio",
		Size: 5, Mtime: 1, LastSeen: 1, Title: "Dup", AlbumArtist: "X", Album: "Y"}
	for _, f := range []db.File{one, two} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	sel := map[string]any{"selector": map[string]any{"ids": []string{one.ID, two.ID}}}
	w := postJSON(t, h, "/api/files/organize", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res organizeResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Moved != 1 {
		t.Errorf("moved = %d, want 1", res.Moved)
	}
	if len(res.Failed) != 1 || res.Failed[0].Reason != orgDestExists {
		t.Errorf("want one dest_exists failure, got %+v", res.Failed)
	}
	if _, err := os.Stat(filepath.Join(libPath, "X", "Y", "Dup.m4a")); err != nil {
		t.Errorf("target should exist: %v", err)
	}
}

// TestOrganizeForbidden verifies a viewer without write access cannot
// organize files (every file reports no_access, nothing moves).
func TestOrganizeForbidden(t *testing.T) {
	h, _, libPath, ids := organizeServer(t)

	// A viewer-only user on the library (created via the admin API).
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"music":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")

	body := `{"selector":{"ids":["` + ids["hello"] + `"]}}`
	w := jsonReq(t, h, "POST", "/api/files/organize", body, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("apply code %d: %s", w.Code, w.Body)
	}
	var res organizeResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Moved != 0 {
		t.Errorf("viewer moved %d files, want 0", res.Moved)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != orgNoAccess {
		t.Errorf("want one no_access skip, got %+v", res.Skipped)
	}
	if _, err := os.Stat(filepath.Join(libPath, "incoming", "hello.m4a")); err != nil {
		t.Errorf("file must stay put for a viewer: %v", err)
	}
}
