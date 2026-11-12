package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// deleteServer seeds a video library with two files and a collection
// holding both, returning the handler, store, base path and ids by key.
func deleteServer(t *testing.T) (http.Handler, *db.Store, string, map[string]string) {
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
	write("2024/beach.mp4")
	write("2024/hike.mp4")

	lib := config.Library{ID: "clips", Name: "Clips", Path: libPath, Type: config.MediaTypeVideo}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	beach := db.File{ID: db.NewID(), Library: "clips", Path: "2024/beach.mp4", Type: "video",
		Size: 18, Mtime: 1, LastSeen: 1, Title: "Beach"}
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
	if err := s.AddCollectionItems(ctx, coll.ID, []string{beach.ID, hike.ID}); err != nil {
		t.Fatal(err)
	}

	// Maintenance off: a test must not acquire a background ticker that
	// could fire a real scan underneath it.
	h, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return h, s, libPath, map[string]string{"beach": beach.ID, "hike": hike.ID, "coll": coll.ID}
}

func decodeInto(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
}

func TestDeleteSummaryTouchesNothing(t *testing.T) {
	h, _, libPath, ids := deleteServer(t)

	var sum deleteSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/delete/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{ids["beach"], ids["hike"]}}}), &sum)

	if sum.Count != 2 || sum.Planned != 2 {
		t.Errorf("summary count/planned = %d/%d, want 2/2", sum.Count, sum.Planned)
	}
	if sum.Bytes != 35 {
		t.Errorf("summary bytes = %d, want 35", sum.Bytes)
	}
	for _, it := range sum.Items {
		if it.Status != delPlanned {
			t.Errorf("%s: status %q, want planned", it.Path, it.Status)
		}
	}
	for _, rel := range []string{"2024/beach.mp4", "2024/hike.mp4"} {
		if _, err := os.Stat(filepath.Join(libPath, filepath.FromSlash(rel))); err != nil {
			t.Errorf("the summary moved %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir)); err == nil {
		t.Error("the summary created a trash directory")
	}
}

func TestDeleteTrashesAndPurges(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()

	var res deleteResult
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{ids["beach"]}}}), &res)

	if res.Deleted != 1 || len(res.Failed) != 0 || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach.mp4")); !os.IsNotExist(err) {
		t.Error("the original is still in place")
	}
	// The trash mirrors the library-relative path, which is what records
	// where the file came from without a manifest.
	body, err := os.ReadFile(filepath.Join(libPath, trash.Dir, "2024", "beach.mp4"))
	if err != nil {
		t.Fatalf("not in the trash at the mirrored path: %v", err)
	}
	if string(body) != "video-2024/beach.mp4" {
		t.Errorf("trashed file holds %q", body)
	}

	if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err == nil {
		t.Error("the index row survived")
	}
	items, _ := s.ListCollectionItems(ctx, ids["coll"])
	if len(items) != 1 || items[0].FileID != ids["hike"] {
		t.Errorf("collection membership = %+v, want only the kept file", items)
	}
}

// TestDeleteNeverClobbers is the guarantee the old convert retire() broke:
// deleting the same relative path twice must not destroy the first file.
func TestDeleteNeverClobbers(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()

	var res deleteResult
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{ids["beach"]}}}), &res)

	// Re-create the same path with different bytes and a fresh record, as
	// a rescan after restoring by hand would.
	again := filepath.Join(libPath, "2024", "beach.mp4")
	if err := os.WriteFile(again, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := db.File{ID: db.NewID(), Library: "clips", Path: "2024/beach.mp4", Type: "video",
		Size: 6, Mtime: 2, LastSeen: 2, Title: "Beach again"}
	if err := s.PutFile(ctx, second); err != nil {
		t.Fatal(err)
	}
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{second.ID}}}), &res)
	if res.Deleted != 1 {
		t.Fatalf("second delete: %+v", res)
	}

	first, err := os.ReadFile(filepath.Join(libPath, trash.Dir, "2024", "beach.mp4"))
	if err != nil {
		t.Fatalf("the first trashed file is gone: %v", err)
	}
	if string(first) != "video-2024/beach.mp4" {
		t.Errorf("the first trashed file was clobbered: holds %q", first)
	}
	dup, err := os.ReadFile(filepath.Join(libPath, trash.Dir, "2024", "beach (2).mp4"))
	if err != nil {
		t.Fatalf("the second file was not disambiguated: %v", err)
	}
	if string(dup) != "second" {
		t.Errorf("suffixed trash file holds %q", dup)
	}
}

// TestDeleteForbidden: a viewer gets a 200 with a skip, not an error, and
// nothing is touched — the bulk-action convention.
func TestDeleteForbidden(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()

	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")

	body := fmt.Sprintf(`{"selector":{"ids":[%q]}}`, ids["beach"])
	w := jsonReq(t, h, "POST", "/api/files/delete", body, cookie)
	var res deleteResult
	decodeInto(t, w, &res)

	if res.Deleted != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != delNoAccess {
		t.Fatalf("result = %+v, want one no_access skip", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach.mp4")); err != nil {
		t.Error("a viewer's refused delete removed the file")
	}
	if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err != nil {
		t.Error("a viewer's refused delete purged the record")
	}
}

// TestDeleteOffline guards the worst failure mode: an unmounted library
// must not have its records purged, permanent delete included.
func TestDeleteOffline(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(fmt.Sprintf("permanent=%v", permanent), func(t *testing.T) {
			h, s, libPath, ids := deleteServer(t)
			ctx := context.Background()
			if err := os.RemoveAll(libPath); err != nil {
				t.Fatal(err)
			}

			var res deleteResult
			decodeInto(t, postJSON(t, h, "/api/files/delete", "secret", map[string]any{
				"selector":  map[string]any{"ids": []string{ids["beach"]}},
				"permanent": permanent,
			}), &res)

			if res.Deleted != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != delOffline {
				t.Fatalf("result = %+v, want one offline skip", res)
			}
			if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err != nil {
				t.Error("an offline library had its record purged")
			}
		})
	}
}

func TestDeleteReadOnlyMount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	h, _, libPath, ids := deleteServer(t)
	if err := os.Chmod(libPath, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(libPath, 0o755) })

	var res deleteResult
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{ids["beach"]}}}), &res)
	if res.Deleted != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != delNotWritable {
		t.Fatalf("bulk result = %+v, want one not_writable skip", res)
	}

	w := request(t, h, "DELETE", "/api/files/"+ids["beach"], "secret")
	if w.Code != http.StatusConflict {
		t.Errorf("single delete on a read-only mount = %d, want 409", w.Code)
	}
}

func TestDeletePermanentSkipsTrash(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()

	var res deleteResult
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret", map[string]any{
		"selector":  map[string]any{"ids": []string{ids["beach"]}},
		"permanent": true,
	}), &res)

	if res.Deleted != 1 || !res.Permanent {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach.mp4")); !os.IsNotExist(err) {
		t.Error("the file survived a permanent delete")
	}
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir)); err == nil {
		t.Error("a permanent delete created a trash directory")
	}
	if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err == nil {
		t.Error("the index row survived")
	}
}

// TestDeleteMissingOnDisk: a record whose file vanished out-of-band is
// still purged — that is what the user is asking for.
func TestDeleteMissingOnDisk(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()
	if err := os.Remove(filepath.Join(libPath, "2024", "beach.mp4")); err != nil {
		t.Fatal(err)
	}

	var sum deleteSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/delete/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{ids["beach"]}}}), &sum)
	if len(sum.Items) != 1 || !sum.Items[0].Missing || sum.Items[0].Status != delPlanned {
		t.Fatalf("summary items = %+v, want one planned+missing", sum.Items)
	}

	var res deleteResult
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{ids["beach"]}}}), &res)
	if res.Deleted != 1 {
		t.Fatalf("result = %+v", res)
	}
	if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err == nil {
		t.Error("the record of a missing file was not purged")
	}
}

// TestDeleteCapped: an oversized selection is refused before anything is
// destroyed, and the cap is not bypassable with permanent.
func TestDeleteCapped(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(fmt.Sprintf("permanent=%v", permanent), func(t *testing.T) {
			h, s, _, _ := deleteServer(t)
			ctx := context.Background()
			// Records only — no bytes on disk, so this stays cheap.
			var probe string
			for i := range maxBatch {
				f := db.File{ID: db.NewID(), Library: "clips", Type: "video",
					Path: fmt.Sprintf("bulk/%04d.mp4", i), Size: 1, Mtime: 1, LastSeen: 1}
				if err := s.PutFile(ctx, f); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					probe = f.ID
				}
			}

			w := postJSON(t, h, "/api/files/delete", "secret", map[string]any{
				"selector":  map[string]any{"query": map[string]any{"library": "clips"}},
				"permanent": permanent,
			})
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d, want 422: %s", w.Code, w.Body.String())
			}
			if _, _, _, err := s.FileIdentity(ctx, probe); err != nil {
				t.Error("a refused oversized delete still destroyed records")
			}
		})
	}
}

func TestDeleteSingleFile(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()

	w := request(t, h, "DELETE", "/api/files/"+ids["beach"], "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		OK      bool   `json:"ok"`
		Trashed string `json:"trashed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK || got.Trashed != trash.Dir+"/2024/beach.mp4" {
		t.Errorf("response = %+v", got)
	}
	if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err == nil {
		t.Error("the index row survived")
	}
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir, "2024", "beach.mp4")); err != nil {
		t.Errorf("not in the trash: %v", err)
	}

	if w := request(t, h, "DELETE", "/api/files/"+db.NewID(), "secret"); w.Code != http.StatusNotFound {
		t.Errorf("unknown id = %d, want 404", w.Code)
	}
}

func TestDeleteSingleFileForbidden(t *testing.T) {
	h, s, libPath, ids := deleteServer(t)
	ctx := context.Background()
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer1", "passphrase1")

	w := jsonReq(t, h, "DELETE", "/api/files/"+ids["beach"], "", cookie)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(libPath, "2024", "beach.mp4")); err != nil {
		t.Error("a forbidden delete removed the file")
	}
	if _, _, _, err := s.FileIdentity(ctx, ids["beach"]); err != nil {
		t.Error("a forbidden delete purged the record")
	}
}

func TestDeleteSingleFilePermanent(t *testing.T) {
	h, _, libPath, ids := deleteServer(t)

	w := request(t, h, "DELETE", "/api/files/"+ids["beach"]+"?permanent=1", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir)); err == nil {
		t.Error("a permanent delete created a trash directory")
	}
}

// TestSafeJoinRefusesEscapes is a hermetic unit test of the containment
// check that stands between a stored path and os.Remove.
func TestSafeJoinRefusesEscapes(t *testing.T) {
	base := "/libraries/clips"
	for _, rel := range []string{"../etc/passwd", "../../etc/passwd", "/etc/passwd", "a/../../b"} {
		if got, err := safeJoin(base, rel); err == nil {
			t.Errorf("safeJoin(%q) = %q, want an error", rel, got)
		}
	}
	got, err := safeJoin(base, "2024/beach.mp4")
	if err != nil {
		t.Fatalf("safeJoin on a normal path: %v", err)
	}
	if got != filepath.Join(base, "2024", "beach.mp4") {
		t.Errorf("safeJoin = %q", got)
	}
}
