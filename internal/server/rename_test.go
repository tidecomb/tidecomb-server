package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// renameServer seeds a video library with two files (one carrying an extra
// space in its name and a rating, plus a collection membership so a rename can
// be proven to preserve them) and returns the handler, store, base path and
// ids by key.
func renameServer(t *testing.T) (http.Handler, *db.Store, string, map[string]string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()

	write := func(rel string) {
		p := filepath.Join(libPath, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("video-"+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("2024/beach .mp4") // note the stray space before the extension
	write("2024/hike.mp4")

	lib := config.Library{ID: "clips", Name: "Clips", Path: libPath, Type: config.MediaTypeVideo}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	four := 4
	beach := db.File{ID: db.NewID(), Library: "clips", Path: "2024/beach .mp4", Type: "video",
		Size: 19, Mtime: 1, LastSeen: 1, Title: "Beach", Rating: &four}
	hike := db.File{ID: db.NewID(), Library: "clips", Path: "2024/hike.mp4", Type: "video",
		Size: 17, Mtime: 1, LastSeen: 1, Title: "Hike"}
	for _, f := range []db.File{beach, hike} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	coll := &db.Collection{OwnerID: "u1", Name: "Summer", Type: "video", CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateCollection(ctx, coll); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCollectionItems(ctx, coll.ID, []string{beach.ID}); err != nil {
		t.Fatal(err)
	}

	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath, map[string]string{"beach": beach.ID, "hike": hike.ID, "coll": coll.ID}
}

func rename(t *testing.T, h http.Handler, id, name, token string) *httptest.ResponseRecorder {
	t.Helper()
	return postJSON(t, h, "/api/files/"+id+"/rename", token, map[string]any{"name": name})
}

func TestRenamePreservesRecord(t *testing.T) {
	h, s, libPath, ids := renameServer(t)
	ctx := context.Background()

	var got db.File
	decodeInto(t, rename(t, h, ids["beach"], "beach.mp4", "secret"), &got)

	if got.ID != ids["beach"] {
		t.Errorf("record id changed: %q -> %q", ids["beach"], got.ID)
	}
	if got.Path != "2024/beach.mp4" {
		t.Errorf("path = %q, want 2024/beach.mp4", got.Path)
	}
	if got.Rating == nil || *got.Rating != 4 {
		t.Errorf("rating not preserved: got %v, want 4", got.Rating)
	}

	// Bytes moved on disk, old name gone.
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach .mp4")); !os.IsNotExist(err) {
		t.Error("the old filename still exists")
	}
	body, err := os.ReadFile(filepath.Join(libPath, "2024", "beach.mp4"))
	if err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}
	if string(body) != "video-2024/beach .mp4" {
		t.Errorf("renamed file holds %q", body)
	}

	// Same record id still in the collection.
	items, _ := s.ListCollectionItems(ctx, ids["coll"])
	if len(items) != 1 || items[0].FileID != ids["beach"] {
		t.Errorf("collection membership = %+v, want the same file id", items)
	}
}

func TestRenameNoOp(t *testing.T) {
	h, _, _, ids := renameServer(t)
	var got db.File
	decodeInto(t, rename(t, h, ids["hike"], "hike.mp4", "secret"), &got)
	if got.Path != "2024/hike.mp4" {
		t.Errorf("no-op rename changed path to %q", got.Path)
	}
}

func TestRenameCollision(t *testing.T) {
	h, _, libPath, ids := renameServer(t)
	// beach -> hike.mp4 collides with the existing sibling.
	w := rename(t, h, ids["beach"], "hike.mp4", "secret")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", w.Code, w.Body.String())
	}
	// Neither file was touched.
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach .mp4")); err != nil {
		t.Error("the source was moved despite the collision")
	}
	if b, _ := os.ReadFile(filepath.Join(libPath, "2024", "hike.mp4")); string(b) != "video-2024/hike.mp4" {
		t.Error("the collision target was clobbered")
	}
}

func TestRenameRejectsBadNames(t *testing.T) {
	h, _, _, ids := renameServer(t)
	for _, name := range []string{"", "  ", "sub/beach.mp4", "../beach.mp4", ".beach.mp4"} {
		w := rename(t, h, ids["beach"], name, "secret")
		if w.Code != http.StatusBadRequest {
			t.Errorf("rename to %q = %d, want 400", name, w.Code)
		}
	}
}

func TestRenameUnknownExtension(t *testing.T) {
	h, _, _, ids := renameServer(t)
	w := rename(t, h, ids["beach"], "beach.xyz", "secret")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
	}
}

func TestRenameWrongKindForLibrary(t *testing.T) {
	h, _, _, ids := renameServer(t)
	// A video library cannot hold a .jpg (photo kind).
	w := rename(t, h, ids["beach"], "beach.jpg", "secret")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422: %s", w.Code, w.Body.String())
	}
}

func TestRenameForbidden(t *testing.T) {
	h, s, libPath, ids := renameServer(t)
	ctx := context.Background()
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")

	w := jsonReq(t, h, "POST", "/api/files/"+ids["beach"]+"/rename", `{"name":"beach.mp4"}`, cookie)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach .mp4")); err != nil {
		t.Error("a forbidden rename moved the file")
	}
	if rel, _, _, err := s.FileIdentity(ctx, ids["beach"]); err != nil || rel != "2024/beach .mp4" {
		t.Errorf("a forbidden rename changed the record: rel=%q err=%v", rel, err)
	}
}

func TestRenameOffline(t *testing.T) {
	h, _, libPath, ids := renameServer(t)
	if err := os.RemoveAll(libPath); err != nil {
		t.Fatal(err)
	}
	w := rename(t, h, ids["beach"], "beach.mp4", "secret")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", w.Code, w.Body.String())
	}
}

func TestRenameUnknownID(t *testing.T) {
	h, _, _, _ := renameServer(t)
	w := rename(t, h, db.NewID(), "beach.mp4", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", w.Code, w.Body.String())
	}
}

// TestCleanBaseName is a hermetic unit test of the pure validation helper.
func TestCleanBaseName(t *testing.T) {
	ok := []string{"beach.mp4", "My Clip (2).mkv", "a.b.mp4"}
	for _, n := range ok {
		if got, err := cleanBaseName(n); err != nil || got != n {
			t.Errorf("cleanBaseName(%q) = %q, %v; want it accepted", n, got, err)
		}
	}
	if got, err := cleanBaseName("  beach.mp4  "); err != nil || got != "beach.mp4" {
		t.Errorf("cleanBaseName trims: got %q, %v", got, err)
	}
	bad := []string{"", "   ", "sub/beach.mp4", "../beach.mp4", "..", ".", ".hidden.mp4"}
	for _, n := range bad {
		if got, err := cleanBaseName(n); err == nil {
			t.Errorf("cleanBaseName(%q) = %q, want an error", n, got)
		}
	}
}
