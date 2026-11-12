package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// The legacy single-registry endpoints (GET/DELETE /api/files/encode,
// GET /api/files/convert, GET/DELETE /api/files/transcribe) follow the Jobs
// API's rules (TC-0182 findings 5 and 6): a pass in a library the caller
// cannot read reads as idle and is left alone; one they can see but cannot
// write is 403 to cancel.

const hiddenPath = "Hidden/Path/item.mp4" // synthetic; must never reach the viewer

func addOtherLibrary(t *testing.T, srv *Server) {
	t.Helper()
	lib := config.Library{ID: "other", Name: "Other", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := srv.store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
}

// injectRunning puts a running pass scoped to libs into all three
// registries, each with a result naming hiddenPath, and returns a func
// reporting which of them were cancelled.
func injectRunning(srv *Server, libs []string) func() (encode, transcribe bool) {
	var encCancelled, trCancelled bool
	item := []batchItem{{Path: hiddenPath, Reason: "x"}}
	srv.encodeApply.mu.Lock()
	srv.encodeApply.job = &encodeApplyJob{State: encodeApplyStateRunning, Total: 1, Libraries: libs,
		Result: &encodeApplyResult{Skipped: item, NewPath: hiddenPath},
		cancel: func() { encCancelled = true }}
	srv.encodeApply.mu.Unlock()
	srv.transcribeBatch.mu.Lock()
	srv.transcribeBatch.job = &transcribeBatchJob{State: transBatchStateRunning, Total: 1, Libraries: libs,
		Result: &transcribeBatchResult{Skipped: item},
		cancel: func() { trCancelled = true }}
	srv.transcribeBatch.mu.Unlock()
	srv.converts.mu.Lock()
	srv.converts.job = &convertJob{State: convStateRunning, Total: 1, Libraries: libs,
		Result: &convertResult{Skipped: item}, cancel: func() {}}
	srv.converts.mu.Unlock()
	return func() (bool, bool) { return encCancelled, trCancelled }
}

func TestLegacyJobsHiddenFromViewerOfAnotherLibrary(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	addOtherLibrary(t, srv)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")
	cancelled := injectRunning(srv, []string{"other"})

	for _, path := range []string{"/api/files/encode", "/api/files/convert", "/api/files/transcribe"} {
		w := jsonReq(t, h, "GET", path, "", viewer)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"idle"`) {
			t.Errorf("GET %s: got %d %s, want the idle shape", path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), hiddenPath) {
			t.Errorf("GET %s leaked a path from a library the caller cannot read", path)
		}
	}
	for _, path := range []string{"/api/files/encode", "/api/files/transcribe"} {
		w := jsonReq(t, h, "DELETE", path, "", viewer)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), hiddenPath) {
			t.Errorf("DELETE %s: got %d %s, want idle without paths", path, w.Code, w.Body)
		}
	}
	if enc, tr := cancelled(); enc || tr {
		t.Fatalf("viewer of another library cancelled a pass: encode=%v transcribe=%v", enc, tr)
	}
	// The admin still sees it.
	if w := adminReq(t, h, "GET", "/api/files/encode", ""); !strings.Contains(w.Body.String(), `"state":"running"`) {
		t.Fatalf("admin: %s", w.Body)
	}
}

func TestLegacyJobsViewerCannotCancelWriterCan(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	createUser(t, h, `{"username":"libadmin","password":"passphrase1","roles":{"clips":"admin"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")
	libAdmin := login(t, h, "libadmin", "passphrase1")
	cancelled := injectRunning(srv, []string{"clips"})

	// Visible to a reader of the library...
	if w := jsonReq(t, h, "GET", "/api/files/encode", "", viewer); !strings.Contains(w.Body.String(), `"state":"running"`) {
		t.Fatalf("viewer of the job's library should see it: %s", w.Body)
	}
	// ...but not cancellable without write access.
	for _, path := range []string{"/api/files/encode", "/api/files/transcribe"} {
		if w := jsonReq(t, h, "DELETE", path, "", viewer); w.Code != http.StatusForbidden {
			t.Errorf("viewer DELETE %s: got %d, want 403", path, w.Code)
		}
	}
	if enc, tr := cancelled(); enc || tr {
		t.Fatalf("viewer cancelled: encode=%v transcribe=%v", enc, tr)
	}
	for _, path := range []string{"/api/files/encode", "/api/files/transcribe"} {
		if w := jsonReq(t, h, "DELETE", path, "", libAdmin); w.Code != http.StatusOK {
			t.Errorf("library admin DELETE %s: got %d %s", path, w.Code, w.Body)
		}
	}
	if enc, tr := cancelled(); !enc || !tr {
		t.Fatalf("library admin could not cancel: encode=%v transcribe=%v", enc, tr)
	}
}
