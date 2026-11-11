package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/editlist/editlisttest"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// TestRepairReplayingEditList is the whole loop the Repair file action
// exists for: Validate finds a file whose edit list plays its video twice
// and raises edit_list_replays, GET /repair offers the fix, POST applies it
// on a copy (the file then reads once, keeps its size and its record id),
// and the finding is retracted.
func TestRepairReplayingEditList(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "doubled.mp4")
	if err := os.Rename(editlisttest.Doubled(t, t.TempDir(), 3), abs); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(abs)
	sig, err := scan.ContentSignature(abs)
	if err != nil {
		t.Fatal(err)
	}
	mt, sz := st.ModTime().Unix(), st.Size()
	id := db.NewID()
	if err := srv.store.PutFile(ctx, db.File{ID: id, Library: "clips", Path: "doubled.mp4", Type: "video",
		Size: sz, Mtime: mt, MetaMtime: &mt, MetaSize: &sz, Csig: sig, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}

	sel := map[string]any{"selector": map[string]any{"ids": []string{id}}}
	w := postJSON(t, h, "/api/files/validate", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("validate code %d: %s", w.Code, w.Body)
	}
	var vres validateResult
	if err := json.Unmarshal(w.Body.Bytes(), &vres); err != nil {
		t.Fatal(err)
	}
	if len(vres.EditListReplays) != 1 || vres.EditListReplays[0].ID != id {
		t.Fatalf("validate edit_list_replays = %+v, want the file", vres.EditListReplays)
	}
	if flagged, _ := srv.store.EventFileIDs(ctx, "clips", db.EventEditListReplays); !flagged[id] {
		t.Fatal("validate raised no edit_list_replays event")
	}

	w = request(t, h, http.MethodGet, "/api/files/"+id+"/repair", "secret")
	var issues repairIssuesResp
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &issues) != nil ||
		len(issues.Issues) != 1 || issues.Issues[0].Kind != repairEditListKind {
		t.Fatalf("GET repair = %d %s, want one edit_list_replay issue", w.Code, w.Body)
	}

	w = postJSON(t, h, "/api/files/"+id+"/repair", "secret", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("POST repair code %d: %s", w.Code, w.Body)
	}
	var res repairResp
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Repaired) != 1 || res.File == nil || res.File.ID != id {
		t.Fatalf("POST repair = %s, want one repair of the same record", w.Body)
	}
	if after, _ := os.Stat(abs); after.Size() != sz {
		t.Errorf("size %d -> %d; repair must not resize the file", sz, after.Size())
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-count_packets",
		"-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", abs).Output()
	if err != nil || strings.TrimSpace(string(out)) != "30" {
		t.Errorf("repaired file reads %q video packets (%v), want 30", out, err)
	}
	if flagged, _ := srv.store.EventFileIDs(ctx, "clips", db.EventEditListReplays); flagged[id] {
		t.Error("edit_list_replays finding not retracted after repair")
	}
	if left, _ := filepath.Glob(filepath.Join(lib.Path, ".mmrepair-*")); len(left) != 0 {
		t.Errorf("repair left its work copy behind: %v", left)
	}

	w = request(t, h, http.MethodGet, "/api/files/"+id+"/repair", "secret")
	if json.Unmarshal(w.Body.Bytes(), &issues) != nil || len(issues.Issues) != 0 {
		t.Errorf("GET repair after repairing = %s, want no issues", w.Body)
	}
	w = postJSON(t, h, "/api/files/"+id+"/repair", "secret", map[string]any{})
	if json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Repaired) != 0 || len(res.Notes) == 0 {
		t.Errorf("second POST repair = %d %s, want a nothing-to-repair note", w.Code, w.Body)
	}
}

// indexFile records rel (already in the "clips" library) as a completed scan
// would leave it, and returns its id.
func indexFile(t *testing.T, srv *Server, rel string) string {
	t.Helper()
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, rel)
	st, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := scan.ContentSignature(abs)
	if err != nil {
		t.Fatal(err)
	}
	mt, sz := st.ModTime().Unix(), st.Size()
	id := db.NewID()
	if err := srv.store.PutFile(ctx, db.File{ID: id, Library: "clips", Path: rel, Type: "video",
		Size: sz, Mtime: mt, MetaMtime: &mt, MetaSize: &sz, Csig: sig, LastSeen: 1}); err != nil {
		t.Fatal(err)
	}
	return id
}

// repairLoop runs Validate, checks the finding it raised, repairs, and
// checks the finding is gone and nothing is left to repair.
func repairLoop(t *testing.T, srv *Server, h http.Handler, id, event, kind string) repairResp {
	t.Helper()
	ctx := context.Background()
	sel := map[string]any{"selector": map[string]any{"ids": []string{id}}}
	if w := postJSON(t, h, "/api/files/validate", "secret", sel); w.Code != http.StatusOK {
		t.Fatalf("validate code %d: %s", w.Code, w.Body)
	}
	if flagged, _ := srv.store.EventFileIDs(ctx, "clips", event); !flagged[id] {
		t.Fatalf("validate raised no %s event", event)
	}
	w := request(t, h, http.MethodGet, "/api/files/"+id+"/repair", "secret")
	var issues repairIssuesResp
	if json.Unmarshal(w.Body.Bytes(), &issues) != nil || len(issues.Issues) != 1 || issues.Issues[0].Kind != kind {
		t.Fatalf("GET repair = %d %s, want one %s issue", w.Code, w.Body, kind)
	}
	w = postJSON(t, h, "/api/files/"+id+"/repair", "secret", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("POST repair code %d: %s", w.Code, w.Body)
	}
	var res repairResp
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Repaired) != 1 || res.Repaired[0].Kind != kind || res.File == nil || res.File.ID != id {
		t.Fatalf("POST repair = %s; want one %s repair of the same record", w.Body, kind)
	}
	if flagged, _ := srv.store.EventFileIDs(ctx, "clips", event); flagged[id] {
		t.Errorf("%s finding not retracted after repair", event)
	}
	if flagged, _ := srv.store.EventFileIDs(ctx, "clips", db.EventMediaIncomplete); flagged[id] {
		t.Errorf("media_incomplete finding present after repair")
	}
	w = request(t, h, http.MethodGet, "/api/files/"+id+"/repair", "secret")
	if json.Unmarshal(w.Body.Bytes(), &issues) != nil || len(issues.Issues) != 0 {
		t.Errorf("GET repair after repairing = %s, want no issues", w.Body)
	}
	return res
}

// Stray data after complete media: reported as trailing_data (not
// media_incomplete), and Repair removes exactly those bytes.
func TestRepairTrailingData(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	lib, _ := srv.store.GetLibrary(context.Background(), "clips")
	abs := mtest.FaststartClip(t, lib.Path, "junk.mp4", 3)
	st, _ := os.Stat(abs)
	junk := []byte(`<x:xmpmeta keyword="80929"></x:xmpmeta>`)
	mtest.AppendJunk(t, abs, junk)
	id := indexFile(t, srv, "junk.mp4")

	repairLoop(t, srv, h, id, db.EventTrailingData, repairTrailingKind)
	if after, _ := os.Stat(abs); after.Size() != st.Size() {
		t.Errorf("size after repair %d, want the original %d (junk removed, nothing else)", after.Size(), st.Size())
	}
}

// A truncated file: reported as media_incomplete, and Repair ends it cleanly.
func TestRepairTruncated(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	lib, _ := srv.store.GetLibrary(context.Background(), "clips")
	abs := mtest.FaststartClip(t, lib.Path, "cut.mp4", 6)
	mtest.Truncate(t, abs, 8000)
	id := indexFile(t, srv, "cut.mp4")

	res := repairLoop(t, srv, h, id, db.EventMediaIncomplete, repairTruncatedKind)
	if !strings.Contains(res.Repaired[0].Detail, "cannot be recovered") {
		t.Errorf("detail %q should say the missing end is gone", res.Repaired[0].Detail)
	}
	if in, err := mp4tags.Inspect(abs); err != nil || !in.Whole() {
		t.Errorf("after repair: %+v, %v; want whole", in, err)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, ".mm-trash", "cut.mp4")); err != nil {
		t.Errorf("original not kept in the trash: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(lib.Path, ".mmrepair-*")); len(left) != 0 {
		t.Errorf("repair left its work copy behind: %v", left)
	}
}
