package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// libFixture returns a valid create body whose path exists (t.TempDir).
func libCreateBody(t *testing.T, id string) string {
	t.Helper()
	return `{"id":"` + id + `","name":"` + id + `","path":"` + t.TempDir() +
		`","type":"video","structure":""}`
}

func TestLibraryCreateUpdateDelete(t *testing.T) {
	h, _, _ := testServer(t)

	// Create.
	body := libCreateBody(t, "music")
	if w := adminReq(t, h, "POST", "/api/libraries", body); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	// It shows up in the listing.
	w := adminReq(t, h, "GET", "/api/libraries", "")
	var libs []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &libs); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range libs {
		if l["id"] == "music" {
			found = true
		}
	}
	if !found {
		t.Fatalf("created library not listed: %s", w.Body)
	}

	// Duplicate id → 409.
	if w := adminReq(t, h, "POST", "/api/libraries", body); w.Code != http.StatusConflict {
		t.Errorf("duplicate: got %d, want 409", w.Code)
	}

	// Invalid path → 400.
	bad := `{"id":"x","name":"x","path":"/no/such/dir","type":"video"}`
	if w := adminReq(t, h, "POST", "/api/libraries", bad); w.Code != http.StatusBadRequest {
		t.Errorf("bad path: got %d, want 400", w.Code)
	}

	// Invalid id → 400.
	badID := `{"id":"Bad ID","name":"x","path":"` + t.TempDir() + `","type":"video"}`
	if w := adminReq(t, h, "POST", "/api/libraries", badID); w.Code != http.StatusBadRequest {
		t.Errorf("bad id: got %d, want 400", w.Code)
	}

	// Update the name.
	if w := adminReq(t, h, "PATCH", "/api/libraries/music", `{"name":"My Music"}`); w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}

	// Set a valid column selection.
	if w := adminReq(t, h, "PATCH", "/api/libraries/music", `{"columns":["rating","title","path"]}`); w.Code != http.StatusOK {
		t.Fatalf("update columns: %d %s", w.Code, w.Body)
	}
	// A column invalid for the type (chapters is video-only; music is a video
	// library here, so use an unknown key instead) → 400.
	if w := adminReq(t, h, "PATCH", "/api/libraries/music", `{"columns":["not_a_column"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("bad columns: got %d, want 400", w.Code)
	}

	// Updating to a not-yet-mounted path succeeds: an offline library is a
	// normal state and must stay editable (repoint a moved path, adjust
	// columns) — only create requires the path to exist.
	if w := adminReq(t, h, "PATCH", "/api/libraries/music", `{"path":"/no/such/dir/yet"}`); w.Code != http.StatusOK {
		t.Fatalf("offline path update: %d %s", w.Code, w.Body)
	}

	// Delete.
	if w := adminReq(t, h, "DELETE", "/api/libraries/music", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w := adminReq(t, h, "PATCH", "/api/libraries/music", `{"name":"z"}`); w.Code != http.StatusNotFound {
		t.Errorf("update after delete: got %d, want 404", w.Code)
	}
}

// TestLibraryUpdateThumbTime covers the per-library video-thumbnail-offset
// default: settable, clearable back to the built-in default via 0, and
// bounds-checked like every other numeric library setting.
func TestLibraryUpdateThumbTime(t *testing.T) {
	// testServer seeds a "clips" video library already; no need to create one.
	h, _, _ := testServer(t)

	// handleLibraryUpdate echoes the saved record in its response, so the
	// PATCH result itself is what's asserted against — there is no GET for a
	// single library, only the list.
	w := adminReq(t, h, "PATCH", "/api/libraries/clips", `{"thumb_time":12.5}`)
	if w.Code != http.StatusOK {
		t.Fatalf("set thumb_time: %d %s", w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["thumb_time"] != 12.5 {
		t.Errorf("thumb_time = %v, want 12.5", got["thumb_time"])
	}

	// 0 clears it back to the built-in default rather than storing a
	// literal 0 — a client never needs to know what the default currently is.
	// omitempty then drops the field entirely, so the response is unmarshaled
	// into a *fresh* map — reusing the old one would leave its stale 12.5
	// sitting under a key the new response never touched.
	w = adminReq(t, h, "PATCH", "/api/libraries/clips", `{"thumb_time":0}`)
	if w.Code != http.StatusOK {
		t.Fatalf("clear thumb_time: %d %s", w.Code, w.Body)
	}
	got = map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if v, ok := got["thumb_time"]; ok && v != nil && v != float64(0) {
		t.Errorf("thumb_time after clear = %v, want absent/0", v)
	}

	if w := adminReq(t, h, "PATCH", "/api/libraries/clips", `{"thumb_time":-1}`); w.Code != http.StatusBadRequest {
		t.Errorf("negative thumb_time: got %d, want 400", w.Code)
	}
}

// TestLibraryUpdateEmbedDefaultThumbnail covers the opt-in scan-time
// thumbnail-embed setting: off by default, settable, clearable.
func TestLibraryUpdateEmbedDefaultThumbnail(t *testing.T) {
	h, _, _ := testServer(t)

	w := adminReq(t, h, "GET", "/api/libraries", "")
	var libs []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &libs); err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if l["id"] == "clips" {
			if v, ok := l["embed_default_thumbnail"]; ok && v != nil && v != false {
				t.Errorf("embed_default_thumbnail default = %v, want false/absent", v)
			}
		}
	}

	w = adminReq(t, h, "PATCH", "/api/libraries/clips", `{"embed_default_thumbnail":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("set embed_default_thumbnail: %d %s", w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["embed_default_thumbnail"] != true {
		t.Errorf("embed_default_thumbnail = %v, want true", got["embed_default_thumbnail"])
	}

	w = adminReq(t, h, "PATCH", "/api/libraries/clips", `{"embed_default_thumbnail":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("clear embed_default_thumbnail: %d %s", w.Code, w.Body)
	}
	got = map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if v, ok := got["embed_default_thumbnail"]; ok && v != nil && v != false {
		t.Errorf("embed_default_thumbnail after clear = %v, want false/absent", v)
	}
}

// TestLibraryChapterThumbnails covers the two chapter thumbnail settings
// through the API: defaults when create omits them, 0 as a real offset,
// partial updates, refusal out of range, and off for a type without video
// while the stored choice survives.
func TestLibraryChapterThumbnails(t *testing.T) {
	h, _, _ := testServer(t)

	type settings struct {
		ID     string `json:"id"`
		On     *bool  `json:"chapter_thumbnails"`
		Offset *int   `json:"chapter_thumbnail_offset"`
	}
	expect := func(when string, got settings, on bool, offset int) {
		t.Helper()
		if got.On == nil || got.Offset == nil {
			t.Errorf("%s: a setting is missing from the response: %+v", when, got)
			return
		}
		if *got.On != on || *got.Offset != offset {
			t.Errorf("%s: got on=%v offset=%d, want on=%v offset=%d", when, *got.On, *got.Offset, on, offset)
		}
	}
	// send mutates, then checks both the response and the listing.
	send := func(method, path, id, body string, on bool, offset int) {
		t.Helper()
		w := adminReq(t, h, method, path, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, body, w.Code, w.Body)
		}
		var one settings
		if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil {
			t.Fatal(err)
		}
		expect("response to "+body, one, on, offset)
		var libs []settings
		if err := json.Unmarshal(adminReq(t, h, "GET", "/api/libraries", "").Body.Bytes(), &libs); err != nil {
			t.Fatal(err)
		}
		for _, l := range libs {
			if l.ID == id {
				expect("listing after "+body, l, on, offset)
				return
			}
		}
		t.Fatalf("library %s not listed", id)
	}
	const videos = "/api/libraries/videos"

	send("POST", "/api/libraries", "videos", libCreateBody(t, "videos"), true, 2)
	send("PATCH", videos, "videos", `{"chapter_thumbnail_offset":0}`, true, 0)
	send("PATCH", videos, "videos", `{"chapter_thumbnail_offset":60}`, true, 60)
	send("PATCH", videos, "videos", `{"chapter_thumbnails":false}`, false, 60)
	send("PATCH", videos, "videos", `{"chapter_thumbnails":true}`, true, 60)

	for _, bad := range []string{"-1", "61", "2.5"} {
		if w := adminReq(t, h, "PATCH", videos, `{"chapter_thumbnail_offset":`+bad+`}`); w.Code != http.StatusBadRequest {
			t.Errorf("update with offset %s: got %d, want 400", bad, w.Code)
		}
		create := `{"id":"refused","path":"` + t.TempDir() + `","type":"video","chapter_thumbnail_offset":` + bad + `}`
		if w := adminReq(t, h, "POST", "/api/libraries", create); w.Code != http.StatusBadRequest {
			t.Errorf("create with offset %s: got %d, want 400", bad, w.Code)
		}
	}
	send("PATCH", videos, "videos", `{"name":"Videos"}`, true, 60) // refusals changed nothing

	send("PATCH", videos, "videos", `{"type":"audio"}`, false, 60)
	send("PATCH", videos, "videos", `{"type":"mixed"}`, true, 60)

	send("POST", "/api/libraries", "photos",
		`{"id":"photos","path":"`+t.TempDir()+`","type":"photo","chapter_thumbnails":true}`, false, 2)
	send("POST", "/api/libraries", "movies",
		`{"id":"movies","path":"`+t.TempDir()+`","type":"video","chapter_thumbnails":false,"chapter_thumbnail_offset":0}`, false, 0)
}

func TestLibraryMutationsAdminOnly(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")

	body := libCreateBody(t, "music")
	if w := jsonReq(t, h, "POST", "/api/libraries", body, viewer); w.Code != http.StatusForbidden {
		t.Errorf("non-admin create: got %d, want 403", w.Code)
	}
	if w := jsonReq(t, h, "DELETE", "/api/libraries/clips", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("non-admin delete: got %d, want 403", w.Code)
	}
}

// awaitScan polls the status endpoint until the library's job goes idle,
// returning the finished job. Scans are detached, so a test that asserts on
// results has to wait for one rather than read the POST response.
func awaitScan(t *testing.T, h http.Handler, library string) scanJob {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w := adminReq(t, h, "GET", "/api/libraries/"+library+"/scan", "")
		if w.Code != http.StatusOK {
			t.Fatalf("scan status: %d %s", w.Code, w.Body)
		}
		var job scanJob
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if job.State == scanStateIdle {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("scan of %q did not finish within the deadline", library)
	return scanJob{}
}

func TestLibraryScan(t *testing.T) {
	h, _, _ := testServer(t)
	// The seeded "clips" library points at a real temp dir with one media
	// file; a scan should succeed and report it. The POST only starts the
	// job, so it answers 202 with the job rather than the summary.
	w := adminReq(t, h, "POST", "/api/libraries/clips/scan", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", w.Code, w.Body)
	}
	var started scanJob
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.State != scanStateRunning || started.Mode != "pending" {
		t.Errorf("started job = %+v, want a running pending-mode job", started)
	}

	job := awaitScan(t, h, "clips")
	if job.Error != "" {
		t.Fatalf("scan failed: %s", job.Error)
	}
	if job.Result == nil {
		t.Fatal("finished job carries no result")
	}
	if job.Result.Found != 1 {
		t.Errorf("scan found %d files, want 1", job.Result.Found)
	}

	// Scanning an unknown library → 404.
	if w := adminReq(t, h, "POST", "/api/libraries/nope/scan", ""); w.Code != http.StatusNotFound {
		t.Errorf("scan unknown: got %d, want 404", w.Code)
	}
	// An unknown scan mode is rejected before anything starts.
	if w := adminReq(t, h, "POST", "/api/libraries/clips/scan", `{"mode":"bogus"}`); w.Code != http.StatusBadRequest {
		t.Errorf("bogus mode: got %d, want 400", w.Code)
	}
}

// TestLibraryScanModes checks each tier is reachable over the API and is
// echoed back in the job, so the dashboard menu cannot silently run the
// wrong one.
func TestLibraryScanModes(t *testing.T) {
	h, _, _ := testServer(t)
	for _, mode := range []string{"pending", "verify", "all"} {
		w := adminReq(t, h, "POST", "/api/libraries/clips/scan", `{"mode":"`+mode+`"}`)
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", mode, w.Code, w.Body)
		}
		var job scanJob
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if job.Mode != mode {
			t.Errorf("mode %q echoed as %q", mode, job.Mode)
		}
		if done := awaitScan(t, h, "clips"); done.Error != "" {
			t.Errorf("%s scan failed: %s", mode, done.Error)
		}
	}
}

// TestLibraryScanStatusBeforeAnyScan: a library never scanned in this
// process reports idle rather than 404, so the client needs no special case.
func TestLibraryScanStatusBeforeAnyScan(t *testing.T) {
	h, _, _ := testServer(t)
	w := adminReq(t, h, "GET", "/api/libraries/clips/scan", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	var job scanJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.State != scanStateIdle || job.Result != nil {
		t.Errorf("job = %+v, want idle with no result", job)
	}
}

// TestLibraryDeleteBlockedDuringScan: deleting a library out from under a
// running scan would let the scan rewrite rows for a library that no longer
// exists.
func TestLibraryDeleteBlockedDuringScan(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("could not claim the scan slot")
	}
	if w := adminReq(t, h, "DELETE", "/api/libraries/clips", ""); w.Code != http.StatusConflict {
		t.Errorf("delete during scan: got %d, want 409", w.Code)
	}
	// A second scan is refused for the same reason.
	if w := adminReq(t, h, "POST", "/api/libraries/clips/scan", ""); w.Code != http.StatusConflict {
		t.Errorf("concurrent scan: got %d, want 409", w.Code)
	}
	srv.scans.finish("clips", &scanResult{}, nil)
	if w := adminReq(t, h, "POST", "/api/libraries/clips/scan", ""); w.Code != http.StatusAccepted {
		t.Errorf("scan after the first finished: got %d, want 202", w.Code)
	}
	awaitScan(t, h, "clips")
}

func TestLibraryScanForbiddenForViewer(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")
	if w := jsonReq(t, h, "POST", "/api/libraries/clips/scan", "", viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer scan: got %d, want 403", w.Code)
	}
}
