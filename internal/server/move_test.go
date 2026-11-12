package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// writeAt writes content to base/rel, creating parent directories.
func writeAt(t *testing.T, base, rel, content string) {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newMoveServer builds a server with maintenance off (no background ticker
// that could fire a scan under the test).
func newMoveServer(t *testing.T, s *db.Store) http.Handler {
	t.Helper()
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h
}

// libDoc reads a file's current library and path from its stored document.
func libDoc(t *testing.T, s *db.Store, id string) (library, path string) {
	t.Helper()
	raw, err := s.GetFileDoc(context.Background(), id)
	if err != nil {
		t.Fatalf("GetFileDoc: %v", err)
	}
	var d struct {
		Library string `json:"library"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("unmarshal doc: %v", err)
	}
	return d.Library, d.Path
}

// photoLibServer seeds a photo library "photos" with incoming/a.png and
// returns the handler, store, base path and the file id.
func photoLibServer(t *testing.T) (http.Handler, *db.Store, string, string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	writeAt(t, libPath, "incoming/a.png", "photo-a")

	lib := config.Library{ID: "photos", Name: "Photos", Path: libPath, Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	a := db.File{ID: db.NewID(), Library: "photos", Path: "incoming/a.png", Type: "photo",
		Size: 7, Mtime: 1, LastSeen: 1, Title: "A"}
	if err := s.PutFile(ctx, a); err != nil {
		t.Fatal(err)
	}
	return newMoveServer(t, s), s, libPath, a.ID
}

func TestMoveSummaryAndApply(t *testing.T) {
	h, s, libPath, id := photoLibServer(t)
	ctx := context.Background()
	body := map[string]any{
		"selector": map[string]any{"ids": []string{id}},
		"dest_dir": "2026/screenshots",
	}

	// --- summary previews the target, moves nothing ---
	var sum moveSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/move/summary", "secret", body), &sum)
	if sum.Planned != 1 || len(sum.Moves) != 1 {
		t.Fatalf("summary planned=%d moves=%+v, want 1", sum.Planned, sum.Moves)
	}
	m := sum.Moves[0]
	if m.Status != movePlanned || m.To != "2026/screenshots/a.png" || m.ToLibrary != "photos" {
		t.Fatalf("move preview = %+v", m)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2026", "screenshots", "a.png")); err == nil {
		t.Fatal("summary must not move files on disk")
	}

	// --- apply relocates the bytes into a directory that did not exist ---
	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 1 || res.Renamed != 0 {
		t.Fatalf("apply = %+v, want moved=1 renamed=0", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2026", "screenshots", "a.png")); err != nil {
		t.Errorf("file should be at the new path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(libPath, "incoming", "a.png")); !os.IsNotExist(err) {
		t.Errorf("source should be gone, stat err = %v", err)
	}

	// --- the record kept its id at the new path ---
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		t.Fatalf("FileIdentity: %v (id must survive the move)", err)
	}
	if rel != "2026/screenshots/a.png" {
		t.Errorf("stored path = %q, want 2026/screenshots/a.png", rel)
	}

	// --- a second summary now finds it already in place ---
	decodeInto(t, postJSON(t, h, "/api/files/move/summary", "secret", body), &sum)
	if sum.Planned != 0 || sum.Moves[0].Status != moveAlreadyInPlace {
		t.Errorf("second summary = %+v, want already_in_place", sum.Moves)
	}
}

// TestMoveToLibraryRoot moves a file to "" (the library root).
func TestMoveToLibraryRoot(t *testing.T) {
	h, s, libPath, id := photoLibServer(t)
	body := map[string]any{"selector": map[string]any{"ids": []string{id}}, "dest_dir": ""}
	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 1 {
		t.Fatalf("apply = %+v, want moved=1", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "a.png")); err != nil {
		t.Errorf("file should be at the library root: %v", err)
	}
	if _, p := libDoc(t, s, id); p != "a.png" {
		t.Errorf("stored path = %q, want a.png", p)
	}
}

func TestMoveCollisionFail(t *testing.T) {
	h, _, libPath, id := photoLibServer(t)
	// A different file already occupies the target name (on disk only).
	writeAt(t, libPath, "2026/screenshots/a.png", "incumbent")
	body := map[string]any{
		"selector": map[string]any{"ids": []string{id}},
		"dest_dir": "2026/screenshots",
	}

	var sum moveSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/move/summary", "secret", body), &sum)
	if sum.Moves[0].Status != moveDestExists {
		t.Errorf("summary status = %q, want dest_exists", sum.Moves[0].Status)
	}

	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != moveDestExists {
		t.Fatalf("apply = %+v, want one dest_exists skip", res)
	}
	// The incumbent is byte-for-byte untouched, and the source stayed put.
	if b, _ := os.ReadFile(filepath.Join(libPath, "2026", "screenshots", "a.png")); string(b) != "incumbent" {
		t.Errorf("incumbent = %q, want untouched", b)
	}
	if _, err := os.Stat(filepath.Join(libPath, "incoming", "a.png")); err != nil {
		t.Errorf("source must stay put on a refused collision: %v", err)
	}
}

func TestMoveCollisionRename(t *testing.T) {
	h, s, libPath, id := photoLibServer(t)
	writeAt(t, libPath, "2026/screenshots/a.png", "incumbent")
	body := map[string]any{
		"selector":    map[string]any{"ids": []string{id}},
		"dest_dir":    "2026/screenshots",
		"on_conflict": "rename",
	}

	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 1 || res.Renamed != 1 {
		t.Fatalf("apply = %+v, want moved=1 renamed=1", res)
	}
	// The suffixed name landed; the incumbent is untouched.
	if _, err := os.Stat(filepath.Join(libPath, "2026", "screenshots", "a (2).png")); err != nil {
		t.Errorf("expected the suffixed file: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(libPath, "2026", "screenshots", "a.png")); string(b) != "incumbent" {
		t.Errorf("incumbent = %q, want untouched", b)
	}
	// The index row points at the suffixed path.
	if _, p := libDoc(t, s, id); p != "2026/screenshots/a (2).png" {
		t.Errorf("stored path = %q, want the suffixed path", p)
	}
}

func TestMoveCrossLibrary(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	srcPath, dstPath := t.TempDir(), t.TempDir()
	writeAt(t, srcPath, "incoming/a.png", "photo-a")

	for _, lib := range []config.Library{
		{ID: "photos", Name: "Photos", Path: srcPath, Type: config.MediaTypePhoto},
		{ID: "photos2", Name: "Photos 2", Path: dstPath, Type: config.MediaTypePhoto},
	} {
		l := lib
		if err := s.CreateLibrary(ctx, &l); err != nil {
			t.Fatal(err)
		}
	}
	a := db.File{ID: db.NewID(), Library: "photos", Path: "incoming/a.png", Type: "photo",
		Size: 7, Mtime: 1, LastSeen: 1, Title: "A"}
	if err := s.PutFile(ctx, a); err != nil {
		t.Fatal(err)
	}
	coll := &db.Collection{OwnerID: "u1", Name: "Album", Type: "photo", CreatedAt: 1, UpdatedAt: 1}
	if err := s.CreateCollection(ctx, coll); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCollectionItems(ctx, coll.ID, []string{a.ID}); err != nil {
		t.Fatal(err)
	}

	h := newMoveServer(t, s)
	body := map[string]any{
		"selector":   map[string]any{"ids": []string{a.ID}},
		"dest_dir":   "2026",
		"to_library": "photos2",
	}
	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 1 {
		t.Fatalf("apply = %+v, want moved=1", res)
	}
	// Bytes moved to the destination library; source is gone.
	if _, err := os.Stat(filepath.Join(dstPath, "2026", "a.png")); err != nil {
		t.Errorf("file should be in the destination library: %v", err)
	}
	if _, err := os.Stat(filepath.Join(srcPath, "incoming", "a.png")); !os.IsNotExist(err) {
		t.Errorf("source should be gone, stat err = %v", err)
	}
	// The record kept its id, flipped its library, and stayed in the collection.
	lib, p := libDoc(t, s, a.ID)
	if lib != "photos2" || p != "2026/a.png" {
		t.Errorf("doc library/path = %q/%q, want photos2/2026/a.png", lib, p)
	}
	items, err := s.ListCollectionItems(ctx, coll.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].FileID != a.ID {
		t.Errorf("collection membership = %+v, want the same file id", items)
	}
}

func TestMoveWrongKind(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	srcPath, dstPath := t.TempDir(), t.TempDir()
	writeAt(t, srcPath, "incoming/a.png", "photo-a")

	for _, lib := range []config.Library{
		{ID: "photos", Name: "Photos", Path: srcPath, Type: config.MediaTypePhoto},
		{ID: "clips", Name: "Clips", Path: dstPath, Type: config.MediaTypeVideo},
	} {
		l := lib
		if err := s.CreateLibrary(ctx, &l); err != nil {
			t.Fatal(err)
		}
	}
	a := db.File{ID: db.NewID(), Library: "photos", Path: "incoming/a.png", Type: "photo",
		Size: 7, Mtime: 1, LastSeen: 1}
	if err := s.PutFile(ctx, a); err != nil {
		t.Fatal(err)
	}

	h := newMoveServer(t, s)
	body := map[string]any{
		"selector":   map[string]any{"ids": []string{a.ID}},
		"dest_dir":   "clips",
		"to_library": "clips",
	}
	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != moveWrongKind {
		t.Fatalf("apply = %+v, want one wrong_kind skip", res)
	}
	if _, err := os.Stat(filepath.Join(srcPath, "incoming", "a.png")); err != nil {
		t.Errorf("nothing should move on wrong_kind: %v", err)
	}
}

func TestMoveForbidden(t *testing.T) {
	h, _, libPath, id := photoLibServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"photos":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")

	body := `{"selector":{"ids":["` + id + `"]},"dest_dir":"2026"}`
	w := jsonReq(t, h, "POST", "/api/files/move", body, cookie)
	var res moveResult
	decodeInto(t, w, &res)
	if res.Moved != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != moveNoAccess {
		t.Fatalf("viewer apply = %+v, want one no_access skip", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "incoming", "a.png")); err != nil {
		t.Errorf("file must stay put for a viewer: %v", err)
	}
}

func TestMoveOffline(t *testing.T) {
	h, s, libPath, id := photoLibServer(t)
	ctx := context.Background()
	if err := os.RemoveAll(libPath); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"selector": map[string]any{"ids": []string{id}}, "dest_dir": "2026"}
	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != moveOffline {
		t.Fatalf("apply = %+v, want one offline skip", res)
	}
	if _, _, _, err := s.FileIdentity(ctx, id); err != nil {
		t.Error("an offline library must keep its record")
	}
}

func TestMoveReadOnlyDest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	h, _, libPath, id := photoLibServer(t)
	if err := os.Chmod(libPath, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(libPath, 0o755) })

	body := map[string]any{"selector": map[string]any{"ids": []string{id}}, "dest_dir": "2026"}
	var res moveResult
	decodeInto(t, postJSON(t, h, "/api/files/move", "secret", body), &res)
	if res.Moved != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != moveNotWritable {
		t.Fatalf("apply = %+v, want one not_writable skip", res)
	}
}

// TestMoveRequestErrors covers the request-level (whole-request) failures.
func TestMoveRequestErrors(t *testing.T) {
	h, _, _, id := photoLibServer(t)
	sel := map[string]any{"ids": []string{id}}
	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"bad dest_dir", map[string]any{"selector": sel, "dest_dir": "../escape"}, http.StatusBadRequest},
		{"dot dest_dir", map[string]any{"selector": sel, "dest_dir": ".mm-trash/x"}, http.StatusBadRequest},
		{"bad on_conflict", map[string]any{"selector": sel, "dest_dir": "x", "on_conflict": "clobber"}, http.StatusBadRequest},
		{"unknown to_library", map[string]any{"selector": sel, "dest_dir": "x", "to_library": "nope"}, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := postJSON(t, h, "/api/files/move", "secret", c.body)
			if w.Code != c.want {
				t.Errorf("code = %d, want %d (%s)", w.Code, c.want, w.Body)
			}
		})
	}
}

// TestMoveForbiddenToLibrary is the request-level 403 for a destination
// library the caller cannot write.
func TestMoveForbiddenToLibrary(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	srcPath, dstPath := t.TempDir(), t.TempDir()
	writeAt(t, srcPath, "incoming/a.png", "photo-a")
	for _, lib := range []config.Library{
		{ID: "photos", Name: "Photos", Path: srcPath, Type: config.MediaTypePhoto},
		{ID: "photos2", Name: "Photos 2", Path: dstPath, Type: config.MediaTypePhoto},
	} {
		l := lib
		if err := s.CreateLibrary(ctx, &l); err != nil {
			t.Fatal(err)
		}
	}
	a := db.File{ID: db.NewID(), Library: "photos", Path: "incoming/a.png", Type: "photo",
		Size: 7, Mtime: 1, LastSeen: 1}
	if err := s.PutFile(ctx, a); err != nil {
		t.Fatal(err)
	}
	h := newMoveServer(t, s)
	// A user who can write the source but only read the destination.
	createUser(t, h, `{"username":"u2","password":"passphrase2","roles":{"photos":"admin","photos2":"viewer"}}`)
	cookie := login(t, h, "u2", "passphrase2")

	body := `{"selector":{"ids":["` + a.ID + `"]},"dest_dir":"2026","to_library":"photos2"}`
	w := jsonReq(t, h, "POST", "/api/files/move", body, cookie)
	if w.Code != http.StatusForbidden {
		t.Errorf("code = %d, want 403 (%s)", w.Code, w.Body)
	}
}

func TestCleanDestDir(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{".", "", false},
		{"  2026/screenshots  ", "2026/screenshots", false},
		{"a//b/./c", "a/b/c", false},
		{"..", "", true},
		{"a/../b", "", true},
		{"/etc/passwd", "", true},
		{".mm-trash", "", true},
		{".mm-trash/x", "", true},
		{"a/.hidden/b", "", true},
		{".config", "", true},
	}
	for _, c := range cases {
		got, err := cleanDestDir(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("cleanDestDir(%q) err = %v, wantErr %v", c.in, err, c.wantErr)
			continue
		}
		if err == nil && got != c.want {
			t.Errorf("cleanDestDir(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
