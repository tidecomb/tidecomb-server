package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// An idle server reports an empty list, and the list must be `[]`, never
// `null` — a client that reasonably reads jobs.length would throw on the
// latter (serverinfo.go's own rule for the same shape of response).
func TestHandleJobsEmptyIsNotNull(t *testing.T) {
	h, _, _ := testServer(t)
	w := request(t, h, "GET", "/api/jobs", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs: %d %s", w.Code, w.Body)
	}
	if body := strings.TrimSpace(w.Body.String()); !strings.Contains(body, `"jobs":[]`) {
		t.Errorf(`want "jobs":[] in body, got %s`, body)
	}
}

// A running scan is aggregated with its own id and library, and is not
// (yet) cancellable — scanner has no cancel method.
func TestHandleJobsListsRunningScan(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}

	var resp jobsResponse
	decodeInto(t, request(t, h, "GET", "/api/jobs", "secret"), &resp)
	if len(resp.Jobs) != 1 {
		t.Fatalf("got %d jobs, want 1: %+v", len(resp.Jobs), resp.Jobs)
	}
	j := resp.Jobs[0]
	if j.ID != "scan:clips" || j.Kind != "scan" || j.Library != "clips" || j.State != scanStateRunning {
		t.Errorf("unexpected job: %+v", j)
	}
	if j.Cancellable {
		t.Error("a scan should not be reported cancellable yet")
	}
}

// A running cut is aggregated with its own id, title and library, and —
// unlike a scan — is reported cancellable from the start (job-queue item
// stage 7, cutjob.go).
func TestHandleJobsListsRunningCut(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	if _, _, ok := srv.cuts.begin(context.Background(), alphaID, "clips", true, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}

	var resp jobsResponse
	decodeInto(t, request(t, h, "GET", "/api/jobs", "secret"), &resp)
	if len(resp.Jobs) != 1 {
		t.Fatalf("got %d jobs, want 1: %+v", len(resp.Jobs), resp.Jobs)
	}
	j := resp.Jobs[0]
	if j.ID != "cut:"+alphaID || j.Kind != "cut" || j.Library != "clips" || j.State != cutStateRunning {
		t.Errorf("unexpected job: %+v", j)
	}
	if j.Title != "Smart cut" {
		t.Errorf("title = %q, want %q for a smart cut", j.Title, "Smart cut")
	}
	if !j.Cancellable {
		t.Error("a cut should be reported cancellable")
	}
}

// A job on a library the caller cannot read is omitted entirely, not
// forbidden — the same no-existence-leak rule fileByID applies, so a
// viewer's list simply does not mention the library they cannot see.
func TestHandleJobsOmitsUnreadableLibrary(t *testing.T) {
	srv, h, _, _ := newTestServer(t) // seeds library "clips"
	ctx := context.Background()

	vault := config.Library{ID: "vault", Name: "Vault", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := srv.store.CreateLibrary(ctx, &vault); err != nil {
		t.Fatal(err)
	}
	hash, err := db.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	viewer := db.User{ID: db.NewID(), Username: "viewer", PasswordHash: hash,
		Roles: map[string]string{"clips": db.RoleViewer}, CreatedAt: 1}
	if err := srv.store.CreateUser(ctx, &viewer); err != nil {
		t.Fatal(err)
	}

	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin clips: slot busy")
	}
	if _, ok := srv.scans.begin("vault", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin vault: slot busy")
	}

	// The static token is global admin and sees both.
	var adminResp jobsResponse
	decodeInto(t, request(t, h, "GET", "/api/jobs", "secret"), &adminResp)
	if len(adminResp.Jobs) != 2 {
		t.Fatalf("admin: got %d jobs, want 2: %+v", len(adminResp.Jobs), adminResp.Jobs)
	}

	// The viewer, who can only read "clips", sees exactly that job.
	sid, err := loginAs(t, srv.store, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/jobs", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var viewerResp jobsResponse
	decodeInto(t, w, &viewerResp)
	if len(viewerResp.Jobs) != 1 || viewerResp.Jobs[0].ID != "scan:clips" {
		t.Fatalf("viewer jobs = %+v, want just scan:clips", viewerResp.Jobs)
	}
}

// current_file is a path out of someone's library, gated on canWrite on
// top of the canRead a job's visibility already requires — a viewer sees
// the job running but not the path, a library admin (or global admin)
// sees both.
func TestHandleJobsCurrentFileGatedOnCanWrite(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t) // alpha lives at clips/CC/Album/5/a.mp4
	ctx := context.Background()

	if j, _, busy := srv.transcribes.begin(context.Background(), alphaID, "clips", jobActor{}); j == nil {
		t.Fatalf("begin transcribe: busy=%q", busy)
	}

	hash, err := db.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	viewer := db.User{ID: db.NewID(), Username: "viewer", PasswordHash: hash,
		Roles: map[string]string{"clips": db.RoleViewer}, CreatedAt: 1}
	if err := srv.store.CreateUser(ctx, &viewer); err != nil {
		t.Fatal(err)
	}
	writer := db.User{ID: db.NewID(), Username: "writer", PasswordHash: hash,
		Roles: map[string]string{"clips": db.RoleAdmin}, CreatedAt: 1}
	if err := srv.store.CreateUser(ctx, &writer); err != nil {
		t.Fatal(err)
	}

	currentFile := func(sid string) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/jobs", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var resp jobsResponse
		decodeInto(t, w, &resp)
		if len(resp.Jobs) != 1 || resp.Jobs[0].ID != "transcribe:"+alphaID {
			t.Fatalf("jobs = %+v, want just transcribe:%s", resp.Jobs, alphaID)
		}
		return resp.Jobs[0].CurrentFile
	}

	viewerSID, err := loginAs(t, srv.store, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := currentFile(viewerSID); got != "" {
		t.Errorf("viewer (canWrite=false) saw current_file %q, want empty", got)
	}

	writerSID, err := loginAs(t, srv.store, writer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := currentFile(writerSID); got != "CC/Album/5/a.mp4" {
		t.Errorf("library-admin current_file = %q, want CC/Album/5/a.mp4", got)
	}

	// The static token is global admin: canWrite everywhere too.
	w := request(t, h, "GET", "/api/jobs", "secret")
	var resp jobsResponse
	decodeInto(t, w, &resp)
	if len(resp.Jobs) != 1 || resp.Jobs[0].CurrentFile != "CC/Album/5/a.mp4" {
		t.Errorf("admin job = %+v, want current_file CC/Album/5/a.mp4", resp.Jobs)
	}
}

// snapshot()'s Percent folds in the current file's own progress
// (fileProgress, fed by scan.ApplyProfileOptions.OnProgress) on top of the
// coarse done/total file count, so the bar moves within a file rather than
// only jumping once per completed file — and progress() resets that
// in-file fraction back to 0 at the next file boundary, so a stale value
// from the previous file can never leak into it.
func TestEncodeApplySnapshotFoldsInFilePercent(t *testing.T) {
	b := newEncodeApplyBatch()
	if _, ok := b.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 4, []string{"clips"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	b.progress(1, "file2") // 1 of 4 files fully done
	b.fileProgress(5, 10)  // the current file is 50% through its own encode

	views := b.snapshot()
	if len(views) != 1 {
		t.Fatalf("snapshot = %+v, want 1 job", views)
	}
	// percentOf(1,4) alone is 25; folding in the in-flight file's 50%
	// gives (1*100+50)/4 = 37.
	if got := views[0].Percent; got != 37 {
		t.Errorf("Percent = %d, want 37", got)
	}

	b.progress(2, "file3") // next file starts; the in-file fraction resets
	views = b.snapshot()
	if got := views[0].Percent; got != 50 { // percentOf(2,4), no stale fraction
		t.Errorf("Percent after the next file started = %d, want 50", got)
	}
}

// TestCutterProgressAndLog proves cutter.progress/appendLog reach
// snapshot()'s Percent and logTail — job-queue item stage 7's follow-up
// ("report status just like encode/apply-profile"), driven directly
// against the registry the way TestEncodeApplySnapshotFoldsInFilePercent
// drives encodeApplyBatch, rather than through a real smart cut (that live
// wiring is TestWriteWholeEncodeReportsOutputAndProgressHooks' own claim,
// internal/smartcut).
func TestCutterProgressAndLog(t *testing.T) {
	c := newCutter()
	job, _, ok := c.begin(context.Background(), "file1", "clips", true, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}
	c.progress(job, 5, 10) // 50% through a 10s encode
	c.appendLog(job, "frame=1")
	c.appendLog(job, "frame=2")

	views := c.snapshot()
	if len(views) != 1 {
		t.Fatalf("snapshot = %+v, want 1 job", views)
	}
	if got := views[0].Percent; got != 50 {
		t.Errorf("Percent = %d, want 50", got)
	}
	if got := c.logTail("file1", 0); got != "frame=1\nframe=2" {
		t.Errorf("logTail = %q, want the two appended lines", got)
	}

	// An unknown duration (<= 0) is left unreported, not guessed at — the
	// same convention remux.Spec.Duration/encodeApplyBatch.fileProgress use.
	c.progress(job, 3, 0)
	if got, _ := c.status("file1"); got.Percent != 50 {
		t.Errorf("Percent after an unknown-duration progress call = %d, want unchanged 50", got.Percent)
	}
}

// GET /api/jobs/{id}/log is 404 for a job that is not running — the same
// no-existence-leak posture as the list, and the honest answer since the
// log lives only as long as the job does (no persistence — this item's own
// decisions).
func TestHandleJobLogNotFoundWhenNotRunning(t *testing.T) {
	h, _, _ := testServer(t)
	w := request(t, h, "GET", "/api/jobs/encode:global/log", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET job log for a non-running job: got %d, want 404", w.Code)
	}
}

// A running encode's captured output is readable as plain text, tail-first,
// through appendLog — the ring buffer stage 5 adds, fed by
// scan.ApplyProfileOptions.OnOutput at the one real call site
// (encodeapply.go).
func TestHandleJobLogReturnsEncodeOutput(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.encodeApply.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 3, []string{"clips"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}

	srv.encodeApply.appendLog("frame=  1 fps=0.0 q=28.0 size=0kB")
	srv.encodeApply.appendLog("frame= 50 fps=25.0 q=28.0 size=512kB")

	w := request(t, h, "GET", "/api/jobs/encode:global/log", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET job log: %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	want := "frame=  1 fps=0.0 q=28.0 size=0kB\nframe= 50 fps=25.0 q=28.0 size=512kB"
	if got := w.Body.String(); got != want {
		t.Errorf("log body = %q, want %q", got, want)
	}
}

// TestHandleJobLogReturnsCutOutput mirrors
// TestHandleJobLogReturnsEncodeOutput exactly, one registry over: the
// job-queue item stage 7 follow-up wired a smart cut's own output into
// this same GET /api/jobs/{id}/log endpoint, dispatched by scope (the file
// id) rather than encodeApply's server-wide job.
func TestHandleJobLogReturnsCutOutput(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	job, _, ok := srv.cuts.begin(context.Background(), alphaID, "clips", true, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}
	srv.cuts.appendLog(job, "smart cut: encoding head segment (1.500s)")
	srv.cuts.appendLog(job, "smart cut: finalizing")

	w := request(t, h, "GET", "/api/jobs/cut:"+alphaID+"/log", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET job log: %d %s", w.Code, w.Body)
	}
	want := "smart cut: encoding head segment (1.500s)\nsmart cut: finalizing"
	if got := w.Body.String(); got != want {
		t.Errorf("log body = %q, want %q", got, want)
	}
}

// A job kind whose worker never wires remux.Spec.OnOutput (scan, today)
// still answers 200 — the job exists and is visible, it simply has no
// output to show yet — rather than 404, which would read as "no such job".
func TestHandleJobLogEmptyForKindWithNoWiredOutput(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	w := request(t, h, "GET", "/api/jobs/scan:clips/log", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET job log: %d %s", w.Code, w.Body)
	}
	if got := w.Body.String(); got != "" {
		t.Errorf("log body = %q, want empty", got)
	}
}

// A job on a library the caller cannot read gives the same 404 as a job
// that does not exist — canSeeJob's no-existence-leak rule, reused here via
// snapshotJobs rather than a second access path.
func TestHandleJobLogOmitsUnreadableLibrary(t *testing.T) {
	srv, h, _, _ := newTestServer(t) // seeds library "clips"
	ctx := context.Background()

	vault := config.Library{ID: "vault", Name: "Vault", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := srv.store.CreateLibrary(ctx, &vault); err != nil {
		t.Fatal(err)
	}
	hash, err := db.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	viewer := db.User{ID: db.NewID(), Username: "viewer", PasswordHash: hash,
		Roles: map[string]string{"clips": db.RoleViewer}, CreatedAt: 1}
	if err := srv.store.CreateUser(ctx, &viewer); err != nil {
		t.Fatal(err)
	}

	if _, ok := srv.scans.begin("vault", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin vault: slot busy")
	}

	sid, err := loginAs(t, srv.store, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/jobs/scan:vault/log", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("viewer reading vault's log: got %d, want 404", w.Code)
	}

	// The admin (global, via the static token) can see it.
	if w := request(t, h, "GET", "/api/jobs/scan:vault/log", "secret"); w.Code != http.StatusOK {
		t.Errorf("admin reading vault's log: got %d, want 200", w.Code)
	}
}

// The job log is refused while impersonating, the same posture and
// reasoning as GET /api/server-log: it can name paths from any library the
// job touches, so it is not something to read through someone else's
// session.
func TestHandleJobLogRefusedWhileImpersonating(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.encodeApply.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 1, []string{"clips"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}

	createUser(t, h, `{"username":"boss","password":"passphrase1","admin":true}`)
	boss := login(t, h, "boss", "passphrase1")
	viewerID := createUser(t, h, `{"username":"viewer3","password":"passphrase1","roles":{"clips":"viewer"}}`)
	if w := jsonReq(t, h, "POST", "/api/users/"+viewerID+"/impersonate", "", boss); w.Code != http.StatusOK {
		t.Fatalf("impersonate: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "GET", "/api/jobs/encode:global/log", "", boss); w.Code != http.StatusForbidden {
		t.Errorf("job log while impersonating: got %d, want 403", w.Code)
	}
}

// DELETE /api/jobs/{id} stops a batch-style job (stage 6) by cancelling its
// context — the worker itself decides when to stop, so the job's State is
// still "running" the instant this returns, same as
// handleEncodeApplyCancel's own precedent. Proved by waiting on
// <-ctx.Done() rather than asserting the state field flipped, per the
// stage's own verify instruction.
func TestHandleJobCancelEncode(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx, ok := srv.encodeApply.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 3, []string{"clips"}, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}

	w := adminReq(t, h, "DELETE", "/api/jobs/encode:global", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	var got jobView
	decodeInto(t, w, &got)
	if got.ID != "encode:global" || !got.Cancellable {
		t.Errorf("cancelled job = %+v", got)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the pass's context was not cancelled")
	}
}

// converter gained cancel in this stage (finding 8) — the same proof as
// the encode case above, now that it is no longer the one registry without
// one.
func TestHandleJobCancelConvert(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	ctx, ok := srv.converts.begin(context.Background(), "jpeg", 85, 3, "stub", []string{"clips"}, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}

	w := adminReq(t, h, "DELETE", "/api/jobs/convert:global", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	var got jobView
	decodeInto(t, w, &got)
	if got.ID != "convert:global" || !got.Cancellable {
		t.Errorf("cancelled job = %+v", got)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the pass's context was not cancelled")
	}
}

// install and transcribe forget a cancelled job outright (their own cancel
// doc comments) rather than leaving it running until a worker notices, so
// there is nothing left in the registry to echo back — handleJobCancel
// synthesizes jobStateCancelled instead of erroring.
func TestHandleJobCancelInstallForgetsTheJob(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	_, ctx, ok := srv.installs.begin(context.Background(), "fake-component", 100, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}

	w := adminReq(t, h, "DELETE", "/api/jobs/install:fake-component", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	var got jobView
	decodeInto(t, w, &got)
	if got.ID != "install:fake-component" || got.State != jobStateCancelled {
		t.Errorf("cancelled job = %+v, want state %q", got, jobStateCancelled)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the install's context was not cancelled")
	}
	if _, ok := srv.installs.status("fake-component"); ok {
		t.Error("install job still on record after cancel — cancel() should have forgotten it")
	}
}

func TestHandleJobCancelTranscribeForgetsTheJob(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	_, ctx, busy := srv.transcribes.begin(context.Background(), alphaID, "clips", jobActor{})
	if busy != "" {
		t.Fatalf("begin: busy=%q", busy)
	}

	w := adminReq(t, h, "DELETE", "/api/jobs/transcribe:"+alphaID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	var got jobView
	decodeInto(t, w, &got)
	if got.ID != "transcribe:"+alphaID || got.State != jobStateCancelled {
		t.Errorf("cancelled job = %+v, want state %q", got, jobStateCancelled)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the transcription's context was not cancelled")
	}
	if _, ok := srv.transcribes.status(alphaID); ok {
		t.Error("transcribe job still on record after cancel — cancel() should have forgotten it")
	}
}

// TestHandleJobCancelCutForgetsTheJob mirrors
// TestHandleJobCancelTranscribeForgetsTheJob exactly: cutter forgets a
// cancelled job the same way transcriber does, and for the same reason
// (job-queue item stage 7, cutjob.go's own cancel doc comment).
func TestHandleJobCancelCutForgetsTheJob(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t)
	_, ctx, ok := srv.cuts.begin(context.Background(), alphaID, "clips", false, jobActor{})
	if !ok {
		t.Fatal("begin: slot busy")
	}

	w := adminReq(t, h, "DELETE", "/api/jobs/cut:"+alphaID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	var got jobView
	decodeInto(t, w, &got)
	if got.ID != "cut:"+alphaID || got.State != jobStateCancelled {
		t.Errorf("cancelled job = %+v, want state %q", got, jobStateCancelled)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the cut's context was not cancelled")
	}
	if _, ok := srv.cuts.status(alphaID); ok {
		t.Error("cut job still on record after cancel — cancel() should have forgotten it")
	}
}

// A scan has no cancel method yet (Cancellable stays false) — naming the
// job in the URL still gets a meaningful answer, 409, not a 404 that would
// read as "no such job" when it plainly exists and is listed.
func TestHandleJobCancelScanNotCancellable(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.scans.begin("clips", scan.SelectPending, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	w := adminReq(t, h, "DELETE", "/api/jobs/scan:clips", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("DELETE scan job: got %d, want 409; body %s", w.Code, w.Body)
	}
}

// Nothing running at all: the id names no job, so 404 — the same answer a
// stale or mistyped link gets from the detail page.
func TestHandleJobCancelNothingRunning(t *testing.T) {
	h, _, _ := testServer(t)
	w := adminReq(t, h, "DELETE", "/api/jobs/encode:global", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("DELETE with nothing running: got %d, want 404", w.Code)
	}
}

// Cancel requires canWrite on every library the job touches (the
// transcribe.go precedent) — a viewer sees the job (GET /api/jobs works
// for them) but cannot stop it.
func TestHandleJobCancelRequiresWriteAccess(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, ok := srv.encodeApply.begin(context.Background(), "p1", "Archive",
		"h265", "128k", 28, 1, []string{"clips"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	createUser(t, h, `{"username":"viewer-cancel","password":"passphrase9","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer-cancel", "passphrase9")

	w := jsonReq(t, h, "DELETE", "/api/jobs/encode:global", "", cookie)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer DELETE: got %d, want 403; body %s", w.Code, w.Body)
	}
	if !srv.encodeApply.running() {
		t.Error("job was cancelled despite the caller lacking write access")
	}
}

// install has no library to check canWrite against, so cancelling one
// requires global admin — the same bar every other install/setup route
// already holds (adminOnly), not a side door opened by this dispatcher.
func TestHandleJobCancelInstallRequiresAdmin(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	if _, _, ok := srv.installs.begin(context.Background(), "fake-component", 100, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}
	createUser(t, h, `{"username":"viewer-install","password":"passphrase9","roles":{"clips":"admin"}}`)
	cookie := login(t, h, "viewer-install", "passphrase9")

	w := jsonReq(t, h, "DELETE", "/api/jobs/install:fake-component", "", cookie)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-global-admin DELETE install: got %d, want 403; body %s", w.Code, w.Body)
	}
	if _, ok := srv.installs.status("fake-component"); !ok {
		t.Error("install job was cancelled by a non-global-admin caller")
	}
}

// A job on a library the caller cannot read is 404, the same
// no-existence-leak rule the list and the log already apply — not 403,
// which would confirm the library exists.
func TestHandleJobCancelOmitsUnreadableLibrary(t *testing.T) {
	srv, h, _, _ := newTestServer(t) // seeds library "clips"
	ctx := context.Background()

	vault := config.Library{ID: "vault", Name: "Vault", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := srv.store.CreateLibrary(ctx, &vault); err != nil {
		t.Fatal(err)
	}
	hash, err := db.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	viewer := db.User{ID: db.NewID(), Username: "viewer-vault", PasswordHash: hash,
		Roles: map[string]string{"clips": db.RoleViewer}, CreatedAt: 1}
	if err := srv.store.CreateUser(ctx, &viewer); err != nil {
		t.Fatal(err)
	}

	if _, ok := srv.converts.begin(context.Background(), "jpeg", 85, 1, "stub", []string{"vault"}, jobActor{}); !ok {
		t.Fatal("begin: slot busy")
	}

	sid, err := loginAs(t, srv.store, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("DELETE", "/api/jobs/convert:global", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("viewer cancelling vault's convert job: got %d, want 404", w.Code)
	}
	if !srv.converts.running() {
		t.Error("convert job was cancelled by a caller who cannot even see it")
	}
}
