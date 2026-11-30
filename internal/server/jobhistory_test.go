package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// jobsAs fetches GET /api/jobs as the admin token (cookie nil) or a user.
func jobsAs(t *testing.T, h http.Handler, cookie *http.Cookie) jobsResponse {
	t.Helper()
	var w = adminReq(t, h, "GET", "/api/jobs", "")
	if cookie != nil {
		w = jsonReq(t, h, "GET", "/api/jobs", "", cookie)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs: %d %s", w.Code, w.Body)
	}
	var resp jobsResponse
	decodeInto(t, w, &resp)
	return resp
}

// awaitHistory waits for a history row of kind. A job reads as finished
// before its row is written (the write happens off the job's lock), so a
// test that waited for a background job must not read history straight away.
func awaitHistory(t *testing.T, h http.Handler, cookie *http.Cookie, kind string) jobsResponse {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp := jobsAs(t, h, cookie)
		for _, row := range resp.History {
			if row.Kind == kind {
				return resp
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s history row: %+v", kind, resp.History)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An idle server reports history as `[]` (never null) and the window in
// force, so a client can render "kept for 7 days" from the one response.
func TestJobsHistoryEmptyIsNotNull(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	w := adminReq(t, h, "GET", "/api/jobs", "")
	if body := w.Body.String(); !strings.Contains(body, `"history":[]`) || !strings.Contains(body, `"history_days":7`) {
		t.Errorf("body = %s", body)
	}
}

// A finished job leaves the live list and appears in history with its
// actor, outcome and per-kind summary.
func TestFinishedJobMovesToHistory(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	actor := jobActor{UserID: "u1", Username: "alice"}
	if _, ok := srv.encodeApply.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 3, []string{"clips"}, actor); !ok {
		t.Fatal("begin: slot busy")
	}
	srv.encodeApply.progress(3, "")
	srv.encodeApply.finish(&encodeApplyResult{Requested: 3, Applied: 2,
		Failed: []batchItem{{Path: "x.mp4", Reason: "bad"}}}, nil)

	resp := jobsAs(t, h, nil)
	if len(resp.Jobs) != 0 {
		t.Fatalf("finished job still live: %+v", resp.Jobs)
	}
	if len(resp.History) != 1 {
		t.Fatalf("history = %+v, want one row", resp.History)
	}
	got := resp.History[0]
	if got.JobID != "encode:global" || got.Kind != "encode" || got.Title != "Batch encode: Archive" ||
		got.State != db.JobStateCompleted || got.StartedBy != "alice" || got.Scheduled ||
		got.Failed != 1 || got.Done != 3 || got.Total != 3 ||
		len(got.Libraries) != 1 || got.Libraries[0] != "clips" || got.FinishedAt == 0 {
		t.Errorf("history row = %+v", got)
	}
	if !strings.Contains(string(got.Summary), `"profile_name":"Archive"`) || !strings.Contains(string(got.Summary), `"applied":2`) {
		t.Errorf("summary = %s", got.Summary)
	}
}

// The batch registries turn a cancel into skipped files and finish with
// no error; the cancelled flag is what makes their row say so.
func TestCancelledBatchIsRecordedCancelled(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.converts.begin(context.Background(), "jpeg", 85, 2, "stub", []string{"clips"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	if w := adminReq(t, h, "DELETE", "/api/jobs/convert:global", ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	srv.converts.finish(&convertResult{Requested: 2}, nil)

	resp := jobsAs(t, h, nil)
	if len(resp.History) != 1 || resp.History[0].State != db.JobStateCancelled || resp.History[0].Error != "" {
		t.Fatalf("history = %+v, want one cancelled row with no error", resp.History)
	}
}

// install, transcribe and cut forget a cancelled job, so finish never
// fires for it — cancel itself must write the row.
func TestForgetfulCancelStillRecords(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	job, _, ok := srv.cuts.begin(context.Background(), alphaID, "clips", true, jobActor{Username: "bob"})
	if !ok {
		t.Fatal("begin: slot busy")
	}
	if w := adminReq(t, h, "DELETE", "/api/jobs/cut:"+alphaID, ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	// The worker's late finish is a no-op and must not add a second row.
	srv.cuts.finish(job, scan.CutOutcome{}, context.Canceled)

	resp := jobsAs(t, h, nil)
	if len(resp.History) != 1 {
		t.Fatalf("history = %+v, want exactly one row", resp.History)
	}
	got := resp.History[0]
	if got.State != db.JobStateCancelled || got.Title != "Smart cut" || got.StartedBy != "bob" ||
		!strings.Contains(string(got.Summary), `"file":"`+alphaID+`"`) {
		t.Errorf("row = %+v summary %s", got, got.Summary)
	}
}

// A failed scan records its error; a scheduled one is marked as such.
func TestFailedScheduledScanRecorded(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.scans.begin("clips", scan.SelectPending, scheduledActor); !ok {
		t.Fatal("begin: slot busy")
	}
	srv.scans.finish("clips", nil, errors.New("disk on fire"))

	resp := jobsAs(t, h, nil)
	if len(resp.History) != 1 {
		t.Fatalf("history = %+v", resp.History)
	}
	got := resp.History[0]
	if got.State != db.JobStateFailed || got.Error != "disk on fire" || !got.Scheduled ||
		got.StartedBy != "" || got.Library != "clips" || string(got.Summary) != `{"mode":"pending"}` {
		t.Errorf("row = %+v summary %s", got, got.Summary)
	}
}

// The request path threads the caller into the job: a scan started over
// HTTP by a logged-in user is attributed to them once it finishes.
func TestScanStartedOverHTTPIsAttributed(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	createUser(t, h, `{"username":"carol","password":"passphrase9","roles":{"clips":"admin"}}`)
	cookie := login(t, h, "carol", "passphrase9")
	if w := jsonReq(t, h, "POST", "/api/libraries/clips/scan", `{"mode":"pending"}`, cookie); w.Code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", w.Code, w.Body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for srv.scans.running("clips") {
		if time.Now().After(deadline) {
			t.Fatal("scan did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	resp := awaitHistory(t, h, cookie, "scan")
	if len(resp.History) != 1 || resp.History[0].StartedBy != "carol" || resp.History[0].Scheduled {
		t.Fatalf("history = %+v, want one row started by carol", resp.History)
	}
}

// Visibility follows read access, but the summary and error — which carry
// paths — follow write access, the same split as current_file. Clear takes
// only what the caller could manage, and leaves the rest.
func TestJobHistoryAccessAndClear(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	srv.encodeApply.begin(context.Background(), "p1", "Archive", "h265", "128k", 28, 1, []string{"clips"}, jobActor{})
	srv.encodeApply.finish(&encodeApplyResult{Requested: 1, Failed: []batchItem{{Path: "secret/path.mp4"}}}, errors.New("in secret/path.mp4"))
	srv.installs.begin(context.Background(), "fake-component", 100, jobActor{})
	j, _, _ := srv.installs.begin(context.Background(), "other-component", 100, jobActor{})
	srv.installs.finish(j, nil)
	// A scan on a library the viewer cannot read at all.
	srv.recordJob(db.JobHistory{JobID: "scan:vault", Kind: "scan", State: db.JobStateCompleted,
		Library: "vault", StartedAt: time.Now().Unix(), FinishedAt: time.Now().Unix()})

	createUser(t, h, `{"username":"viewer-h","password":"passphrase9","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer-h", "passphrase9")
	resp := jobsAs(t, h, viewer)
	if len(resp.History) != 2 { // the encode and the install; never the vault scan
		t.Fatalf("viewer history = %+v", resp.History)
	}
	for _, v := range resp.History {
		if v.Summary != nil || v.Error != "" {
			t.Errorf("viewer saw details of %s: summary %s error %q", v.JobID, v.Summary, v.Error)
		}
	}

	// A viewer can manage nothing, so Clear removes nothing.
	w := jsonReq(t, h, "DELETE", "/api/jobs/history", "", viewer)
	var cleared jobHistoryClearResponse
	decodeInto(t, w, &cleared)
	if w.Code != http.StatusOK || cleared.Removed != 0 {
		t.Fatalf("viewer clear: %d removed=%d", w.Code, cleared.Removed)
	}

	// A library admin clears the encode, but not the install (global-admin
	// only, like cancelling one) nor the vault scan they cannot see.
	createUser(t, h, `{"username":"libadmin-h","password":"passphrase9","roles":{"clips":"admin"}}`)
	libAdmin := login(t, h, "libadmin-h", "passphrase9")
	if got := jobsAs(t, h, libAdmin).History; len(got) != 2 || got[1].Summary == nil && got[0].Summary == nil {
		t.Errorf("library admin should see the encode's summary: %+v", got)
	}
	w = jsonReq(t, h, "DELETE", "/api/jobs/history", "", libAdmin)
	decodeInto(t, w, &cleared)
	if cleared.Removed != 1 {
		t.Fatalf("library admin removed %d, want 1", cleared.Removed)
	}

	w = adminReq(t, h, "DELETE", "/api/jobs/history", "")
	decodeInto(t, w, &cleared)
	if cleared.Removed != 2 {
		t.Fatalf("admin removed %d, want 2 (install + vault scan)", cleared.Removed)
	}
	if got := jobsAs(t, h, nil).History; len(got) != 0 {
		t.Errorf("history after admin clear = %+v", got)
	}
}

// A row for a job the live list still shows (same id and start) is the
// same job caught mid-transition, and is not listed twice.
func TestHistoryDedupesAgainstLive(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	job, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}
	srv.recordJob(db.JobHistory{JobID: "scan:clips", Kind: "scan", State: db.JobStateCompleted,
		Library: "clips", StartedAt: job.StartedAt, FinishedAt: time.Now().Unix()})
	srv.recordJob(db.JobHistory{JobID: "scan:clips", Kind: "scan", State: db.JobStateCompleted,
		Library: "clips", StartedAt: job.StartedAt - 3600, FinishedAt: job.StartedAt - 3000})

	resp := jobsAs(t, h, nil)
	if len(resp.Jobs) != 1 || len(resp.History) != 1 || resp.History[0].StartedAt == job.StartedAt {
		t.Fatalf("jobs = %+v history = %+v", resp.Jobs, resp.History)
	}
}

// Turning history off stops recording and purges what was kept, at once;
// the days value is range-checked; a shorter window trims immediately.
func TestJobHistorySettings(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	now := time.Now().Unix()
	srv.recordJob(db.JobHistory{JobID: "install:a", Kind: "install", State: db.JobStateCompleted,
		StartedAt: now - 5*86400, FinishedAt: now - 5*86400})
	srv.recordJob(db.JobHistory{JobID: "install:b", Kind: "install", State: db.JobStateCompleted,
		StartedAt: now, FinishedAt: now})

	if w := adminReq(t, h, "PATCH", "/api/settings", `{"job_history_days":0}`); w.Code != http.StatusBadRequest {
		t.Errorf("days 0: got %d, want 400", w.Code)
	}
	w := adminReq(t, h, "PATCH", "/api/settings", `{"job_history_days":2}`)
	var sv settingsView
	decodeInto(t, w, &sv)
	if !sv.JobHistoryEnabled || sv.JobHistoryDays != 2 {
		t.Fatalf("settings = %+v", sv)
	}
	if rows, _ := srv.store.ListJobHistory(context.Background(), 0, 0); len(rows) != 1 || rows[0].JobID != "install:b" {
		t.Fatalf("after shortening to 2 days: %+v", rows)
	}

	decodeInto(t, adminReq(t, h, "PATCH", "/api/settings", `{"job_history_enabled":false}`), &sv)
	if sv.JobHistoryEnabled {
		t.Fatal("still enabled")
	}
	if rows, _ := srv.store.ListJobHistory(context.Background(), 0, 0); len(rows) != 0 {
		t.Fatalf("disabling did not purge: %+v", rows)
	}
	srv.recordJob(db.JobHistory{JobID: "install:c", Kind: "install", State: db.JobStateCompleted, StartedAt: now, FinishedAt: now})
	if rows, _ := srv.store.ListJobHistory(context.Background(), 0, 0); len(rows) != 0 {
		t.Fatalf("recorded while disabled: %+v", rows)
	}
	if resp := jobsAs(t, h, nil); resp.HistoryDays != 0 {
		t.Errorf("history_days = %d while disabled, want 0", resp.HistoryDays)
	}
}

// The scheduled history_prune job trims by the configured window.
func TestHistoryPruneJob(t *testing.T) {
	srv, _, _, _ := newTestServer(t)
	now := time.Now()
	srv.recordJob(db.JobHistory{JobID: "install:old", Kind: "install", State: db.JobStateCompleted,
		StartedAt: now.Add(-8 * 24 * time.Hour).Unix(), FinishedAt: now.Add(-8 * 24 * time.Hour).Unix()})
	srv.recordJob(db.JobHistory{JobID: "install:new", Kind: "install", State: db.JobStateCompleted,
		StartedAt: now.Unix(), FinishedAt: now.Unix()})
	srv.maint.now = func() time.Time { return now }
	if err := srv.maint.runHistoryPrune(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, _ := srv.store.ListJobHistory(context.Background(), 0, 0)
	if len(rows) != 1 || rows[0].JobID != "install:new" {
		t.Fatalf("after prune: %+v", rows)
	}
	found := false
	for _, j := range srv.maint.globalJobs() {
		found = found || j.name == db.JobHistoryPrune
	}
	if !found {
		t.Error("history_prune is not registered as a global job")
	}
}

// finishEncodeWithLog runs a one-file encode pass through its registry,
// feeding the given ffmpeg lines and remux time, and returns its history row.
func finishEncodeWithLog(t *testing.T, srv *Server, h http.Handler, lines []string, encode time.Duration) jobHistoryView {
	t.Helper()
	if _, ok := srv.encodeApply.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 1, []string{"clips"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	for _, l := range lines {
		srv.encodeApply.appendLog(l)
	}
	srv.encodeApply.addEncodeTime(encode)
	srv.encodeApply.progress(1, "")
	srv.encodeApply.finish(&encodeApplyResult{Requested: 1, Applied: 1}, nil)
	resp := jobsAs(t, h, nil)
	if len(resp.History) == 0 {
		t.Fatal("no history row")
	}
	return resp.History[0]
}

// An encode saves its whole output with its row and reports its remux time
// apart from the row's wall-clock span; the log route returns the output.
func TestEncodeSavesOutputAndTiming(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	row := finishEncodeWithLog(t, srv, h, []string{"first", "second"}, 3250*time.Millisecond)
	if !row.HasLog {
		t.Fatalf("encode row has_log = false: %+v", row)
	}
	if !strings.Contains(string(row.Summary), `"encode_seconds":3.3`) {
		t.Errorf("summary = %s, want encode_seconds 3.3", row.Summary)
	}
	w := adminReq(t, h, "GET", "/api/jobs/history/"+strconv.FormatInt(row.ID, 10)+"/log", "")
	if w.Code != http.StatusOK || w.Body.String() != "first\nsecond" ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("log route: %d %q %s", w.Code, w.Body, w.Header().Get("Content-Type"))
	}

	// An empty output is still a saved output: has_log, 200, empty body.
	// That is the normal case at ffmpeg's -v error.
	row = finishEncodeWithLog(t, srv, h, nil, 0)
	if !row.HasLog || !strings.Contains(string(row.Summary), `"encode_seconds":0`) {
		t.Fatalf("empty encode row = %+v summary %s", row, row.Summary)
	}
	w = adminReq(t, h, "GET", "/api/jobs/history/"+strconv.FormatInt(row.ID, 10)+"/log", "")
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("empty log route: %d %q", w.Code, w.Body)
	}
}

// A smart cut saves its log too — the stream list and the plan it ran,
// which the live log stops showing the moment the job finishes — and its
// summary records the plan.
func TestSmartCutSavesLogAndPlan(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	job, _, ok := srv.cuts.begin(context.Background(), alphaID, "clips", true, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}
	srv.cuts.appendLog(job, "Streams:")
	srv.cuts.appendLog(job, "smart cut plan: re-encode 3.000s–8.333s")
	plan := smartcut.Plan{Range: videocut.Range{Start: 3, End: 84.333}, HeadEncode: true,
		MiddleStart: 8.333333, MiddleEnd: 84.333}
	srv.cuts.finish(job, scan.CutOutcome{ID: alphaID, Path: "a.mp4", Plan: &plan}, nil)

	row := jobsAs(t, h, nil).History[0]
	if !row.HasLog {
		t.Fatalf("smart cut row has_log = false: %+v", row)
	}
	for _, w := range []string{`"head_encode":true`, `"middle_start":8.333333`, `"description":"re-encode 3.000s–8.333s, then copy 8.333s–84.333s losslessly"`} {
		if !strings.Contains(string(row.Summary), w) {
			t.Errorf("summary = %s, want %s", row.Summary, w)
		}
	}
	w := adminReq(t, h, "GET", "/api/jobs/history/"+strconv.FormatInt(row.ID, 10)+"/log", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Streams:\nsmart cut plan:") {
		t.Fatalf("log route: %d %q", w.Code, w.Body)
	}
}

// Kinds that print nothing save no log: the row has none and its log 404s.
func TestOtherKindsSaveNoOutput(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	srv.scans.finish("clips", nil, errors.New("stopped"))
	row := jobsAs(t, h, nil).History[0]
	if row.HasLog {
		t.Fatalf("scan row has_log = true")
	}
	if w := adminReq(t, h, "GET", "/api/jobs/history/"+strconv.FormatInt(row.ID, 10)+"/log", ""); w.Code != http.StatusNotFound {
		t.Errorf("scan log: got %d, want 404", w.Code)
	}
	for _, bad := range []string{"999999", "encode:global", "-1"} {
		if w := adminReq(t, h, "GET", "/api/jobs/history/"+bad+"/log", ""); w.Code != http.StatusNotFound {
			t.Errorf("log for %q: got %d, want 404", bad, w.Code)
		}
	}
}

// The saved output is gated like the row's summary: a caller who can see
// the row but not manage it gets 404, as does one who cannot see it at
// all; a library admin reads it; impersonation is refused outright.
func TestJobHistoryLogAccess(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	row := finishEncodeWithLog(t, srv, h, []string{"secret/path.mp4"}, time.Second)
	path := "/api/jobs/history/" + strconv.FormatInt(row.ID, 10) + "/log"

	createUser(t, h, `{"username":"viewer-l","password":"passphrase9","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer-l", "passphrase9")
	if got := jobsAs(t, h, viewer).History; len(got) != 1 || !got[0].HasLog {
		t.Fatalf("viewer should see the row and its has_log: %+v", got)
	}
	if w := jsonReq(t, h, "GET", path, "", viewer); w.Code != http.StatusNotFound {
		t.Errorf("viewer: got %d, want 404", w.Code)
	}
	createUser(t, h, `{"username":"stranger-l","password":"passphrase9","roles":{}}`)
	stranger := login(t, h, "stranger-l", "passphrase9")
	if w := jsonReq(t, h, "GET", path, "", stranger); w.Code != http.StatusNotFound {
		t.Errorf("no access to clips: got %d, want 404", w.Code)
	}
	createUser(t, h, `{"username":"libadmin-l","password":"passphrase9","roles":{"clips":"admin"}}`)
	libAdmin := login(t, h, "libadmin-l", "passphrase9")
	if w := jsonReq(t, h, "GET", path, "", libAdmin); w.Code != http.StatusOK || w.Body.String() != "secret/path.mp4" {
		t.Errorf("library admin: %d %q", w.Code, w.Body)
	}

	createUser(t, h, `{"username":"boss-l","password":"passphrase1","admin":true}`)
	boss := login(t, h, "boss-l", "passphrase1")
	viewerID := createUser(t, h, `{"username":"viewer-l2","password":"passphrase1","roles":{"clips":"admin"}}`)
	if w := jsonReq(t, h, "POST", "/api/users/"+viewerID+"/impersonate", "", boss); w.Code != http.StatusOK {
		t.Fatalf("impersonate: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "GET", path, "", boss); w.Code != http.StatusForbidden {
		t.Errorf("while impersonating: got %d, want 403", w.Code)
	}
}

// A row past the retention window 404s even before history_prune has run,
// matching the list, which already stops showing it.
func TestJobHistoryLogHonoursRetention(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	old := time.Now().Add(-30 * 24 * time.Hour).Unix()
	out := "old output"
	id, err := srv.store.AddJobHistory(context.Background(), db.JobHistory{JobID: "encode:global", Kind: "encode",
		State: db.JobStateCompleted, Libraries: []string{"clips"}, StartedAt: old, FinishedAt: old, Log: &out})
	if err != nil {
		t.Fatal(err)
	}
	if w := adminReq(t, h, "GET", "/api/jobs/history/"+strconv.FormatInt(id, 10)+"/log", ""); w.Code != http.StatusNotFound {
		t.Errorf("expired row: got %d, want 404", w.Code)
	}
}

// Each of the four paths that removes job_history rows takes the saved
// output with it: the scheduled prune, turning history off, Clear, and
// deleting the library the job ran on.
func TestJobHistoryLogRemovalPaths(t *testing.T) {
	logs := func(t *testing.T, srv *Server) int {
		t.Helper()
		rows, err := srv.store.ListJobHistory(context.Background(), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range rows {
			if _, err := srv.store.JobHistoryLog(context.Background(), r.ID); err == nil {
				n++
			}
		}
		return n
	}
	// orphans is how many saved outputs have lost their row — what every
	// path must leave at zero.
	orphans := func(t *testing.T, srv *Server, ids ...int64) {
		t.Helper()
		for _, id := range ids {
			if _, err := srv.store.JobHistoryLog(context.Background(), id); !errors.Is(err, db.ErrNoJobLog) {
				t.Errorf("row %d's log survived its row (err %v)", id, err)
			}
		}
	}

	t.Run("history_prune", func(t *testing.T) {
		srv, _, _, _ := newTestServer(t)
		old := time.Now().Add(-8 * 24 * time.Hour).Unix()
		out := "x"
		id, _ := srv.store.AddJobHistory(context.Background(), db.JobHistory{JobID: "encode:global", Kind: "encode",
			State: db.JobStateCompleted, Libraries: []string{"clips"}, StartedAt: old, FinishedAt: old, Log: &out})
		if err := srv.maint.runHistoryPrune(context.Background()); err != nil {
			t.Fatal(err)
		}
		orphans(t, srv, id)
	})
	t.Run("settings off", func(t *testing.T) {
		srv, h, _, _ := newTestServer(t)
		row := finishEncodeWithLog(t, srv, h, []string{"x"}, 0)
		if w := adminReq(t, h, "PATCH", "/api/settings", `{"job_history_enabled":false}`); w.Code != http.StatusOK {
			t.Fatalf("PATCH: %d %s", w.Code, w.Body)
		}
		orphans(t, srv, row.ID)
	})
	t.Run("clear", func(t *testing.T) {
		srv, h, _, _ := newTestServer(t)
		row := finishEncodeWithLog(t, srv, h, []string{"x"}, 0)
		if w := adminReq(t, h, "DELETE", "/api/jobs/history", ""); w.Code != http.StatusOK {
			t.Fatalf("clear: %d %s", w.Code, w.Body)
		}
		orphans(t, srv, row.ID)
		if n := logs(t, srv); n != 0 {
			t.Errorf("%d logs left", n)
		}
	})
	t.Run("delete library", func(t *testing.T) {
		srv, h, _, _ := newTestServer(t)
		row := finishEncodeWithLog(t, srv, h, []string{"x"}, 0)
		if w := adminReq(t, h, "DELETE", "/api/libraries/clips", ""); w.Code/100 != 2 {
			t.Fatalf("delete library: %d %s", w.Code, w.Body)
		}
		orphans(t, srv, row.ID)
	})
}

// saved persists every kept line, and says how many are missing when the
// ring or the byte cap dropped any.
func TestJobLogSaved(t *testing.T) {
	l := newJobLog()
	if got := l.saved(100); got != "" {
		t.Errorf("empty = %q", got)
	}
	l.append("aaaa")
	l.append("bbbb")
	l.append("cccc")
	if got := l.saved(100); got != "aaaa\nbbbb\ncccc" {
		t.Errorf("uncapped = %q", got)
	}
	if got := l.saved(10); got != "… 1 earlier lines not kept\nbbbb\ncccc" {
		t.Errorf("byte-capped = %q", got)
	}
	if got := l.saved(3); got != "… 3 earlier lines not kept" {
		t.Errorf("nothing fits = %q", got)
	}

	ring := newJobLog()
	for i := range maxJobLogLines + 5 {
		ring.append(strconv.Itoa(i))
	}
	got := ring.saved(maxSavedJobLogBytes)
	if !strings.HasPrefix(got, "… 5 earlier lines not kept\n5\n") {
		t.Errorf("ring-dropped = %q…", got[:40])
	}
}
