package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// addLibrary seeds another library beside the fixture's "clips". path ""
// is a fresh empty directory; anything else is used as given (a path that
// does not exist makes the library offline).
func addLibrary(t *testing.T, s *Server, id, path string) {
	t.Helper()
	if path == "" {
		path = t.TempDir()
	}
	lib := config.Library{ID: id, Name: id, Path: path, Type: config.MediaTypeVideo}
	if err := s.store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
}

// awaitScanAll waits for the run to finish and returns its final status.
func awaitScanAll(t *testing.T, h http.Handler) scanAllJob {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w := adminReq(t, h, "GET", "/api/libraries/scan", "")
		if w.Code != http.StatusOK {
			t.Fatalf("scan-all status: %d %s", w.Code, w.Body)
		}
		var job scanAllJob
		decodeInto(t, w, &job)
		if job.State == scanStateIdle {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scan-all did not finish within the deadline")
	return scanAllJob{}
}

// Every library is scanned, in the order asked, as an ordinary scan; an
// offline one is skipped rather than failing the run, and the run leaves
// one scanall history row beside each library's own scan row.
func TestScanAllRunsEachLibraryInOrder(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	addLibrary(t, srv, "more", "")
	addLibrary(t, srv, "gone", filepath.Join(t.TempDir(), "unplugged"))

	w := adminReq(t, h, "POST", "/api/libraries/scan", `{"mode":"verify","libraries":["more","gone","clips","more"]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("scan-all: %d %s", w.Code, w.Body)
	}
	var started scanAllJob
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.State != scanStateRunning || started.Mode != "verify" || len(started.Libraries) != 3 {
		t.Errorf("started = %+v, want a running verify run over 3 libraries (duplicate dropped)", started)
	}

	job := awaitScanAll(t, h)
	want := []struct{ lib, state string }{
		{"more", scanAllCompleted}, {"gone", scanAllSkipped}, {"clips", scanAllCompleted},
	}
	if len(job.Outcomes) != len(want) {
		t.Fatalf("outcomes = %+v", job.Outcomes)
	}
	for i, w := range want {
		o := job.Outcomes[i]
		if o.Library != w.lib || o.State != w.state {
			t.Errorf("outcome %d = %+v, want %s %s", i, o, w.lib, w.state)
		}
	}
	if job.Outcomes[1].Reason != "offline" {
		t.Errorf("offline reason = %q", job.Outcomes[1].Reason)
	}
	if r := job.Outcomes[2].Result; r == nil || r.Found != 1 {
		t.Errorf("clips result = %+v, want 1 file found", r)
	}
	if j, _ := srv.scans.status("clips"); j.Mode != "verify" {
		t.Errorf("clips scanned at %q, want verify", j.Mode)
	}

	kinds := map[string]int{}
	// The run's own row is the last one written.
	for _, row := range awaitHistory(t, h, nil, "scanall").History {
		kinds[row.Kind]++
		if row.Kind == "scanall" && (row.State != "completed" || row.Total != 3 || row.Done != 3) {
			t.Errorf("scanall row = %+v", row)
		}
	}
	if kinds["scanall"] != 1 || kinds["scan"] != 2 {
		t.Errorf("history kinds = %v, want 1 scanall and 2 scan", kinds)
	}
}

// No list means every library the caller can write.
func TestScanAllDefaultsToWritableLibraries(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	addLibrary(t, srv, "more", "")
	if w := adminReq(t, h, "POST", "/api/libraries/scan", ""); w.Code != http.StatusAccepted {
		t.Fatalf("scan-all: %d %s", w.Code, w.Body)
	}
	if job := awaitScanAll(t, h); len(job.Outcomes) != 2 {
		t.Errorf("outcomes = %+v, want both libraries", job.Outcomes)
	}
}

func TestScanAllRejectsBadRequests(t *testing.T) {
	h, _, _ := testServer(t)
	if w := adminReq(t, h, "POST", "/api/libraries/scan", `{"mode":"bogus"}`); w.Code != http.StatusBadRequest {
		t.Errorf("bogus mode: got %d, want 400", w.Code)
	}
	if w := adminReq(t, h, "POST", "/api/libraries/scan", `{"libraries":["nope"]}`); w.Code != http.StatusNotFound {
		t.Errorf("unknown library: got %d, want 404", w.Code)
	}

	createUser(t, h, `{"username":"viewer2","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer2", "passphrase1")
	if w := jsonReq(t, h, "POST", "/api/libraries/scan", `{"libraries":["clips"]}`, viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer: got %d, want 403", w.Code)
	}
	// Nothing writable at all is a 400, not an empty run.
	if w := jsonReq(t, h, "POST", "/api/libraries/scan", "", viewer); w.Code != http.StatusBadRequest {
		t.Errorf("viewer with no list: got %d, want 400", w.Code)
	}
}

// The run waits out a scan already in progress rather than adding a second
// walk, refuses a second run meanwhile, and Stop ends it before the next
// library — reporting the libraries it never reached as skipped.
func TestScanAllWaitsAndStops(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.scanAll.poll = 5 * time.Millisecond
	addLibrary(t, srv, "more", "")
	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("could not claim the clips scan slot")
	}

	if w := adminReq(t, h, "POST", "/api/libraries/scan", `{"libraries":["more"]}`); w.Code != http.StatusAccepted {
		t.Fatalf("scan-all: %d %s", w.Code, w.Body)
	}
	time.Sleep(50 * time.Millisecond)
	job, _ := srv.scanAll.status()
	if job.Phase != scanAllWaiting || len(job.Outcomes) != 0 || srv.scans.running("more") {
		t.Fatalf("job = %+v, want it waiting on the clips scan", job)
	}
	if w := adminReq(t, h, "POST", "/api/libraries/scan", ""); w.Code != http.StatusConflict {
		t.Errorf("second run: got %d, want 409", w.Code)
	}

	if w := adminReq(t, h, "DELETE", "/api/jobs/scanall:global", ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	done := awaitScanAll(t, h)
	if !done.Cancelled || len(done.Outcomes) != 1 || done.Outcomes[0].Reason != "stopped" {
		t.Errorf("done = %+v, want cancelled with more skipped as stopped", done)
	}
	srv.scans.finish("clips", &scanResult{}, nil)
}

// Once the other scan finishes, the waiting run proceeds.
func TestScanAllResumesAfterOtherScan(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.scanAll.poll = 5 * time.Millisecond
	addLibrary(t, srv, "more", "")
	srv.scans.begin("clips", scan.SelectPending, jobActor{})
	if w := adminReq(t, h, "POST", "/api/libraries/scan", `{"libraries":["more"]}`); w.Code != http.StatusAccepted {
		t.Fatalf("scan-all: %d %s", w.Code, w.Body)
	}
	time.Sleep(20 * time.Millisecond)
	srv.scans.finish("clips", &scanResult{}, nil)
	if job := awaitScanAll(t, h); len(job.Outcomes) != 1 || job.Outcomes[0].State != scanAllCompleted {
		t.Errorf("job = %+v, want more completed", job)
	}
}

// The scheduler defers its scans to a running scan-all; they stay due.
func TestScheduledScanDefersToScanAll(t *testing.T) {
	srv, _, _, _ := newTestServer(t)
	if _, ok := srv.scanAll.begin(scan.SelectPending, []string{"clips"}, jobActor{}); !ok {
		t.Fatal("could not claim the scan-all slot")
	}
	lib, err := srv.library(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	m := testMaintenance(srv, time.Now())
	if err := m.runScan(context.Background(), *lib); !errors.Is(err, errJobSkipped) {
		t.Errorf("runScan during scan-all = %v, want errJobSkipped", err)
	}
	srv.scanAll.finish()
}
