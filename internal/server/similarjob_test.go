package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/similar"
	"github.com/tidecomb/tidecomb-server/internal/similarreport"
)

// stubRun replaces czkawka with fn, and reports the binary as present.
func (f *similarFixture) stubRun(fn similarRunFunc) {
	f.srv.similarRuns.run = fn
	f.srv.similarRuns.available = func() bool { return true }
}

// abs is a seeded "library/path" as czkawka would report it: absolute,
// under the library's base path.
func (f *similarFixture) abs(t *testing.T, lp string) string {
	t.Helper()
	lib, path := filepath.Split(lp)
	l, err := f.store.GetLibrary(context.Background(), filepath.Clean(lib))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(l.Path, path)
}

// found is a stub result: one group per argument, each a list of seeded
// "library/path"s.
func (f *similarFixture) found(t *testing.T, groups ...[]string) []similar.Group {
	t.Helper()
	var out []similar.Group
	for i, g := range groups {
		var files []similar.Entry
		for j, lp := range g {
			files = append(files, similar.Entry{Path: f.abs(t, lp), Difference: i + j})
		}
		out = append(out, similar.Group{Files: files})
	}
	return out
}

func startSimilar(t *testing.T, h http.Handler, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	if cookie == nil {
		return adminReq(t, h, "POST", "/api/tools/similar", body)
	}
	return jsonReq(t, h, "POST", "/api/tools/similar", body, cookie)
}

// waitSimilarIdle waits for the worker to finish and record its outcome.
func waitSimilarIdle(t *testing.T, f *similarFixture) db.JobHistory {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.srv.similarRuns.runningKind() == "" {
			rows, err := f.store.ListJobHistory(context.Background(), 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.JobID == "similar:global" {
					return r
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("similar run did not finish")
	return db.JobHistory{}
}

// blockingRun is a stub that runs until released or cancelled, reporting
// through started when it has begun.
func blockingRun(started chan<- struct{}, release <-chan []similar.Group) similarRunFunc {
	return func(ctx context.Context, o similar.Options, cacheDir string) ([]similar.Group, error) {
		close(started)
		select {
		case g := <-release:
			return g, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func TestSimilarStartSavesReport(t *testing.T) {
	f := newSimilarFixture(t)
	var got similar.Options
	var gotCache string
	f.stubRun(func(ctx context.Context, o similar.Options, cacheDir string) ([]similar.Group, error) {
		got, gotCache = o, cacheDir
		return f.found(t, []string{"pics/a1.jpg", "pics/a2.jpg"}, []string{"pics/c1.jpg", "more/c2.jpg"}), nil
	})

	w := startSimilar(t, f.h, `{"kind":"photo","max_difference":8}`, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var job jobView
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.ID != "similar:global" || job.Kind != "similar" || job.Title != "Find similar images" ||
		job.Phase != "scanning" || !job.Cancellable || job.Percent != 0 {
		t.Errorf("202 job = %+v", job)
	}

	h := waitSimilarIdle(t, f)
	if h.State != db.JobStateCompleted || h.Title != "Find similar images" || h.Username != "token" {
		t.Errorf("history = %+v", h)
	}
	var sum similarSummary
	if err := json.Unmarshal([]byte(h.Summary), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Kind != "photo" || sum.Groups != 2 || sum.Files != 4 || sum.ReportAt == nil {
		t.Errorf("summary = %+v", sum)
	}

	// Every library holding photos, the mixed one included, in one run.
	if got.Kind != "photo" || len(got.Dirs) != 2 || got.MaxDifference != 8 || got.Tolerance != 0 {
		t.Errorf("options = %+v", got)
	}
	if filepath.Base(gotCache) != "czkawka" || filepath.Dir(gotCache) != f.srv.dataDir {
		t.Errorf("cache dir = %q, want <data>/czkawka", gotCache)
	}

	resp := getSimilar(t, f.h, "photo", nil)
	if resp.GroupCount != 2 || resp.FileCount != 4 || resp.CreatedBy != "token" ||
		resp.Params == nil || resp.Params.MaxDifference != 8 || resp.Running {
		t.Errorf("report = %+v", resp)
	}
}

func TestSimilarStartAdminOnly(t *testing.T) {
	f := newSimilarFixture(t)
	f.stubRun(func(context.Context, similar.Options, string) ([]similar.Group, error) {
		t.Error("a non-admin start reached the runner")
		return nil, nil
	})
	createUser(t, f.h, `{"username":"editor1","password":"passphrase1","roles":{"pics":"admin","more":"admin"}}`)
	if w := startSimilar(t, f.h, `{"kind":"photo"}`, login(t, f.h, "editor1", "passphrase1")); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin start: %d, want 403", w.Code)
	}
	if w := jsonReq(t, f.h, "POST", "/api/tools/similar", `{"kind":"photo"}`, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous start: %d, want 401", w.Code)
	}
}

func TestSimilarStartRejectsBadRequest(t *testing.T) {
	f := newSimilarFixture(t)
	f.stubRun(func(context.Context, similar.Options, string) ([]similar.Group, error) {
		t.Error("a bad request reached the runner")
		return nil, nil
	})
	for _, body := range []string{
		`{"kind":"mixed"}`,
		`{"kind":"photo","max_difference":41}`,
		`{"kind":"photo","max_difference":-1}`,
		`{"kind":"video","tolerance":21}`,
		`{"kind":"photo","tolerance":5}`,
		`{"kind":"audio","max_difference":5}`,
		// No narrowing: a run always covers every library of the kind.
		`{"kind":"photo","libraries":["pics"]}`,
		`{"kind":"photo"`,
	} {
		if w := startSimilar(t, f.h, body, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, w.Code)
		}
	}
}

func TestSimilarStartUnavailable(t *testing.T) {
	f := newSimilarFixture(t)
	f.srv.similarRuns.available = func() bool { return false }
	w := startSimilar(t, f.h, `{"kind":"photo"}`, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("start without the helper: %d, want 503", w.Code)
	}
	// Product-facing text never names the tool.
	if strings.Contains(strings.ToLower(w.Body.String()), "czkawka") {
		t.Errorf("503 names the helper: %s", w.Body)
	}
}

// Every library holding the kind is offline: nothing to scan, and the
// previous report must not be replaced by an empty one.
func TestSimilarStartNoOnlineLibrary(t *testing.T) {
	f := newSimilarFixture(t)
	f.stubRun(func(context.Context, similar.Options, string) ([]similar.Group, error) {
		t.Error("a run with nothing online reached the runner")
		return nil, nil
	})
	for _, id := range []string{"pics", "more"} {
		lib, err := f.store.GetLibrary(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(lib.Path); err != nil {
			t.Fatal(err)
		}
	}
	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusConflict {
		t.Fatalf("start with every library offline: %d %s, want 409", w.Code, w.Body)
	}
}

func TestSimilarStartConflictWhileRunning(t *testing.T) {
	f := newSimilarFixture(t)
	started, release := make(chan struct{}), make(chan []similar.Group)
	f.stubRun(blockingRun(started, release))

	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusAccepted {
		t.Fatalf("first start: %d %s", w.Code, w.Body)
	}
	<-started

	// One run server-wide, whatever the kind.
	for _, body := range []string{`{"kind":"photo"}`, `{"kind":"video"}`} {
		if w := startSimilar(t, f.h, body, nil); w.Code != http.StatusConflict {
			t.Errorf("second start %s: %d, want 409", body, w.Code)
		}
	}
	if !getSimilar(t, f.h, "photo", nil).Running {
		t.Error("GET photo should report running")
	}
	if getSimilar(t, f.h, "video", nil).Running {
		t.Error("GET video should not report a photo run")
	}

	release <- nil
	if h := waitSimilarIdle(t, f); h.State != db.JobStateCompleted {
		t.Errorf("history state = %q", h.State)
	}
}

// The live job carries no library scope: anyone signed in sees it running,
// but only an admin may cancel it.
func TestSimilarJobVisibleCancelAdminOnly(t *testing.T) {
	f := newSimilarFixture(t)
	started, release := make(chan struct{}), make(chan []similar.Group)
	f.stubRun(blockingRun(started, release))
	createUser(t, f.h, `{"username":"editor1","password":"passphrase1","roles":{"pics":"admin","more":"admin"}}`)
	editor := login(t, f.h, "editor1", "passphrase1")

	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	<-started

	w := jsonReq(t, f.h, "GET", "/api/jobs", "", editor)
	var jobs jobsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Jobs) != 1 || jobs.Jobs[0].ID != "similar:global" || jobs.Jobs[0].Phase != "scanning" {
		t.Fatalf("editor's jobs = %+v", jobs.Jobs)
	}
	if w := jsonReq(t, f.h, "DELETE", "/api/jobs/similar:global", "", editor); w.Code != http.StatusForbidden {
		t.Errorf("editor cancel: %d, want 403", w.Code)
	}

	release <- nil
	waitSimilarIdle(t, f)
}

func TestSimilarCancelKeepsOldReport(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	before := getSimilar(t, f.h, "photo", nil)

	started, release := make(chan struct{}), make(chan []similar.Group)
	f.stubRun(blockingRun(started, release))
	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	<-started

	// While it runs, the previous report stays served.
	if during := getSimilar(t, f.h, "photo", nil); during.GroupCount != before.GroupCount || !during.Running {
		t.Errorf("during run: groups = %d running = %v", during.GroupCount, during.Running)
	}

	if w := adminReq(t, f.h, "DELETE", "/api/jobs/similar:global", ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	h := waitSimilarIdle(t, f)
	if h.State != db.JobStateCancelled || h.Error != "" || h.Summary != "" {
		t.Errorf("history = %+v", h)
	}

	after := getSimilar(t, f.h, "photo", nil)
	if after.CreatedBy != "admin" || after.GroupCount != before.GroupCount || !after.CreatedAt.Equal(*before.CreatedAt) {
		t.Errorf("cancel replaced the report: %+v", after)
	}
}

func TestSimilarFailureKeepsOldReport(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	f.stubRun(func(context.Context, similar.Options, string) ([]similar.Group, error) {
		return nil, errors.New("czkawka_cli photo: CRITICAL ERROR: cannot read directory")
	})
	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	h := waitSimilarIdle(t, f)
	if h.State != db.JobStateFailed || !strings.HasPrefix(h.Error, "Similar scan failed: ") {
		t.Errorf("history = %+v", h)
	}
	if h.Summary != "" {
		t.Errorf("a failed run recorded a summary: %s", h.Summary)
	}

	after := getSimilar(t, f.h, "photo", nil)
	if after.CreatedBy != "admin" || after.GroupCount != 3 {
		t.Errorf("failure replaced the report: %+v", after)
	}
}

// A run that finds nothing is a success, and does replace the old report —
// only a failure or a cancel keeps it.
func TestSimilarEmptyRunReplacesReport(t *testing.T) {
	f := newSimilarFixture(t)
	f.save(t, "admin")
	f.stubRun(func(context.Context, similar.Options, string) ([]similar.Group, error) { return nil, nil })
	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	if h := waitSimilarIdle(t, f); h.State != db.JobStateCompleted {
		t.Fatalf("history = %+v", h)
	}
	after := getSimilar(t, f.h, "photo", nil)
	if after.CreatedBy != "token" || after.GroupCount != 0 || after.CreatedAt == nil {
		t.Errorf("empty run: %+v", after)
	}
}

// The job's history row is admin-only in its detail, like an install's:
// Error and Summary are withheld from a user who could not cancel it.
func TestSimilarHistoryDetailAdminOnly(t *testing.T) {
	f := newSimilarFixture(t)
	f.stubRun(func(ctx context.Context, o similar.Options, _ string) ([]similar.Group, error) {
		return f.found(t, []string{"pics/a1.jpg", "pics/a2.jpg"}), nil
	})
	createUser(t, f.h, `{"username":"viewer1","password":"passphrase1","roles":{"pics":"viewer"}}`)
	if w := startSimilar(t, f.h, `{"kind":"photo"}`, nil); w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	waitSimilarIdle(t, f)

	w := jsonReq(t, f.h, "GET", "/api/jobs", "", login(t, f.h, "viewer1", "passphrase1"))
	var jobs jobsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.History) != 1 || jobs.History[0].JobID != "similar:global" {
		t.Fatalf("viewer history = %+v", jobs.History)
	}
	if jobs.History[0].Summary != nil {
		t.Errorf("viewer saw the summary: %s", jobs.History[0].Summary)
	}
}

func TestOnlineSplitsOfflineLibraries(t *testing.T) {
	f := newSimilarFixture(t)
	libs, err := similarreport.Libraries(context.Background(), f.store, similar.KindPhoto)
	if err != nil {
		t.Fatal(err)
	}
	libs[1].Path = filepath.Join(libs[1].Path, "unplugged")
	online, offline := similarreport.Online(libs)
	if len(online) != 1 || len(offline) != 1 || offline[0].ID != libs[1].ID {
		t.Errorf("online = %v, offline = %v", online, offline)
	}
}
