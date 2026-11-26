package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// trashOne deletes a seeded file through the real delete endpoint, so the
// trash under test holds what a delete actually puts there.
func trashOne(t *testing.T, h http.Handler, id string) {
	t.Helper()
	var res deleteResult
	decodeInto(t, postJSON(t, h, "/api/files/delete", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}}), &res)
	if res.Deleted != 1 {
		t.Fatalf("seeding the trash: %+v", res)
	}
}

func TestTrashListReportsWhatADeletePutThere(t *testing.T) {
	h, _, _, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])

	var got trash.Listing
	decodeInto(t, adminReq(t, h, "GET", "/api/libraries/clips/trash", ""), &got)

	if got.Count != 1 || len(got.Entries) != 1 {
		t.Fatalf("listing = %+v, want one entry", got)
	}
	if got.Entries[0].Path != "2024/beach.mp4" {
		t.Errorf("path = %q, want the library-relative path it came from", got.Entries[0].Path)
	}
	// 20 is the file on disk ("video-2024/beach.mp4"), not the 18 the
	// fixture's record claims: a trashed file has no record, so the
	// listing measures the bytes themselves.
	if got.Bytes != 20 || got.Entries[0].Size != 20 {
		t.Errorf("bytes = %d / %d, want 20", got.Bytes, got.Entries[0].Size)
	}
	if got.Truncated {
		t.Error("a complete listing is marked truncated")
	}
	if got.Entries[0].MTime == 0 {
		t.Error("entry has no timestamp")
	}
}

// An empty trash must not read as an error: it is the normal state of a
// library nobody has deleted from.
func TestTrashListEmpty(t *testing.T) {
	h, _, _, _ := deleteServer(t)
	var got trash.Listing
	decodeInto(t, adminReq(t, h, "GET", "/api/libraries/clips/trash", ""), &got)
	if got.Count != 0 || got.Bytes != 0 {
		t.Errorf("listing = %+v, want empty", got)
	}
}

func TestTrashRequiresLibraryAdmin(t *testing.T) {
	h, _, _, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])

	createUser(t, h, `{"username":"libadmin","password":"passphrase1","roles":{"clips":"admin"}}`)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)

	libadmin := login(t, h, "libadmin", "passphrase1")
	if w := jsonReq(t, h, "GET", "/api/libraries/clips/trash", "", libadmin); w.Code != http.StatusOK {
		t.Errorf("library admin list: %d %s", w.Code, w.Body)
	}

	// A viewer can do none of it — these destroy files, and the paths name
	// content they may not otherwise browse.
	viewer := login(t, h, "viewer1", "passphrase1")
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/libraries/clips/trash", ""},
		{"POST", "/api/libraries/clips/trash/delete", `{"paths":["2024/beach.mp4"]}`},
		{"DELETE", "/api/libraries/clips/trash", ""},
	} {
		if w := jsonReq(t, h, c.method, c.path, c.body, viewer); w.Code != http.StatusForbidden {
			t.Errorf("viewer %s %s = %d, want 403", c.method, c.path, w.Code)
		}
	}
	// And nothing was destroyed on the way to those 403s.
	var got trash.Listing
	decodeInto(t, adminReq(t, h, "GET", "/api/libraries/clips/trash", ""), &got)
	if got.Count != 1 {
		t.Errorf("a refused request still emptied the trash: %+v", got)
	}
}

func TestTrashUnknownLibrary(t *testing.T) {
	h, _, _, _ := deleteServer(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/libraries/nope/trash"},
		{"POST", "/api/libraries/nope/trash/delete"},
		{"DELETE", "/api/libraries/nope/trash"},
	} {
		if w := adminReq(t, h, c.method, c.path, `{"paths":["x"]}`); w.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", c.method, c.path, w.Code)
		}
	}
}

// An offline library refuses every trash operation, for the reason a
// permanent delete refuses one: an unreachable trash is indistinguishable
// from an empty one, so "emptied" would be a lie about a disconnected drive.
func TestTrashOfflineLibraryRefusesEverything(t *testing.T) {
	h, _, libPath, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])
	if err := os.RemoveAll(libPath); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/libraries/clips/trash", ""},
		{"POST", "/api/libraries/clips/trash/delete", `{"paths":["2024/beach.mp4"]}`},
		{"DELETE", "/api/libraries/clips/trash", ""},
	} {
		if w := adminReq(t, h, c.method, c.path, c.body); w.Code != http.StatusConflict {
			t.Errorf("offline %s %s = %d, want 409", c.method, c.path, w.Code)
		}
	}
}

// A read-only mount can still be inspected — only the destroying half needs
// write access.
func TestTrashReadOnlyMountListsButDoesNotDestroy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	h, _, libPath, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])
	if err := os.Chmod(libPath, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(libPath, 0o755) })

	if w := adminReq(t, h, "GET", "/api/libraries/clips/trash", ""); w.Code != http.StatusOK {
		t.Errorf("list on a read-only mount = %d, want 200", w.Code)
	}
	if w := adminReq(t, h, "DELETE", "/api/libraries/clips/trash", ""); w.Code != http.StatusConflict {
		t.Errorf("empty on a read-only mount = %d, want 409", w.Code)
	}
}

// The batch convention: one bad path is reported, not fatal.
func TestTrashDeleteTally(t *testing.T) {
	h, _, libPath, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])
	trashOne(t, h, ids["hike"])

	var res trashDeleteResp
	decodeInto(t, postJSON(t, h, "/api/libraries/clips/trash/delete", "secret",
		map[string]any{"paths": []string{"2024/beach.mp4", "2024/gone.mp4"}}), &res)

	if res.Requested != 2 || res.Deleted != 1 {
		t.Errorf("tally = %+v, want 2 requested / 1 deleted", res)
	}
	if res.Bytes != 20 {
		t.Errorf("freed %d bytes, want 20", res.Bytes)
	}
	if len(res.Failed) != 1 || res.Failed[0].Path != "2024/gone.mp4" {
		t.Errorf("failed = %+v, want the missing path", res.Failed)
	}
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir, "2024", "hike.mp4")); err != nil {
		t.Errorf("a file that was not selected went too: %v", err)
	}
}

// The containment guarantee, at the HTTP boundary: a crafted path cannot
// reach out of the trash into the live library.
func TestTrashDeleteRefusesEscapingPaths(t *testing.T) {
	h, _, libPath, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])

	var res trashDeleteResp
	decodeInto(t, postJSON(t, h, "/api/libraries/clips/trash/delete", "secret",
		map[string]any{"paths": []string{"../2024/hike.mp4"}}), &res)

	if res.Deleted != 0 || len(res.Failed) != 1 {
		t.Fatalf("tally = %+v, want the escape refused", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2024", "hike.mp4")); err != nil {
		t.Errorf("a live library file was destroyed through the trash API: %v", err)
	}
}

func TestTrashDeleteRejectsAnEmptySelection(t *testing.T) {
	h, _, _, _ := deleteServer(t)
	if w := postJSON(t, h, "/api/libraries/clips/trash/delete", "secret",
		map[string]any{"paths": []string{}}); w.Code != http.StatusBadRequest {
		t.Errorf("empty selection = %d, want 400", w.Code)
	}
}

func TestTrashEmpty(t *testing.T) {
	h, _, libPath, ids := deleteServer(t)
	trashOne(t, h, ids["beach"])
	trashOne(t, h, ids["hike"])

	var res trashEmptyResp
	decodeInto(t, adminReq(t, h, "DELETE", "/api/libraries/clips/trash", ""), &res)
	if !res.OK || res.Deleted != 2 || res.Bytes != 39 {
		t.Errorf("empty reported %+v, want 2 files / 39 bytes", res)
	}
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir)); !os.IsNotExist(err) {
		t.Error("the trash directory survived")
	}

	var got trash.Listing
	decodeInto(t, adminReq(t, h, "GET", "/api/libraries/clips/trash", ""), &got)
	if got.Count != 0 {
		t.Errorf("listing after empty = %+v", got)
	}
}

// trashStats reads the library's cached trash figures — what the Libraries
// page's Trash section shows before anyone opens the list.
func trashStats(t *testing.T, s *db.Store) (bytes, files int64) {
	t.Helper()
	libs, err := s.LibraryStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if l.ID == "clips" {
			return l.TrashBytes, l.TrashFiles
		}
	}
	t.Fatal("library clips not found")
	return 0, 0
}

// The cached figures used to move only on a scan, so a delete left the
// Trash section reading "empty" — with no Show link — until the next one.
// Every server path that changes the trash now re-measures it.
func TestTrashStatsFollowEveryChange(t *testing.T) {
	h, s, _, ids := deleteServer(t)
	want := func(step string, bytes, files int64) {
		t.Helper()
		if b, f := trashStats(t, s); b != bytes || f != files {
			t.Errorf("after %s: cached trash = %d bytes / %d files, want %d / %d",
				step, b, f, bytes, files)
		}
	}
	want("nothing", 0, 0)

	trashOne(t, h, ids["beach"])
	want("a batch delete", 20, 1)

	if w := adminReq(t, h, "DELETE", "/api/files/"+ids["hike"], ""); w.Code != http.StatusOK {
		t.Fatalf("single delete: %d %s", w.Code, w.Body)
	}
	want("a single delete", 39, 2)

	postJSON(t, h, "/api/libraries/clips/trash/delete", "secret",
		map[string]any{"paths": []string{"2024/beach.mp4"}})
	want("a trash delete", 19, 1)

	// Listing re-records what it measured, which is what corrects the cache
	// after a convert or cut retires a file outside these handlers.
	if err := s.UpdateTrashStats(context.Background(), "clips", 0, 0, 1); err != nil {
		t.Fatal(err)
	}
	adminReq(t, h, "GET", "/api/libraries/clips/trash", "")
	want("a listing", 19, 1)

	adminReq(t, h, "DELETE", "/api/libraries/clips/trash", "")
	want("an empty", 0, 0)
}
