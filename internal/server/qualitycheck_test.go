package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/vidqc/check"
)

// fakeChecker replaces the server's vidqc seam: always available, and run
// calls fn. The zero fn prints a two-line report, the second unterminated.
func fakeChecker(srv *Server, fn func(ctx context.Context, opts check.Options, out io.Writer) error) {
	if fn == nil {
		fn = func(_ context.Context, _ check.Options, out io.Writer) error {
			_, _ = io.WriteString(out, "VMAF 95.1  (excellent)\nno problem areas")
			return nil
		}
	}
	srv.qc = qualityChecker{
		available: func() string { return "" },
		run: func(ctx context.Context, opts check.Options, out io.Writer) (check.Report, error) {
			return check.Report{}, fn(ctx, opts, out)
		},
	}
}

func encodeBody(id, profileID string, extra map[string]any) map[string]any {
	b := map[string]any{"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// waitEncodeIdle polls until the pass finishes and returns its history row.
func waitEncodeIdle(t *testing.T, h http.Handler) jobHistoryView {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for encodeApplyStatus(t, h).State != encodeApplyStateIdle {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the encode pass")
		}
		time.Sleep(50 * time.Millisecond)
	}
	resp := jobsAs(t, h, nil)
	if len(resp.History) == 0 {
		t.Fatal("no history row")
	}
	return resp.History[0]
}

type qcTestSummary struct {
	EncodeSeconds *float64             `json:"encode_seconds"`
	Result        *encodeApplyResult   `json:"result"`
	QualityCheck  *qualityCheckSummary `json:"quality_check"`
}

func rowSummary(t *testing.T, row jobHistoryView) qcTestSummary {
	t.Helper()
	var s qcTestSummary
	if err := json.Unmarshal(row.Summary, &s); err != nil {
		t.Fatalf("summary %s: %v", row.Summary, err)
	}
	return s
}

func rowLog(t *testing.T, h http.Handler, row jobHistoryView) string {
	t.Helper()
	w := adminReq(t, h, "GET", "/api/jobs/history/"+strconv.FormatInt(row.ID, 10)+"/log", "")
	if w.Code != http.StatusOK {
		t.Fatalf("log route: %d %s", w.Code, w.Body)
	}
	return w.Body.String()
}

// Validation: only the two levels, only for one file; the summary always
// says whether the check can run.
func TestQualityCheckRequestValidation(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	fakeChecker(srv, nil)

	for _, level := range []string{"thorough", "Default", "medium", "off"} {
		w := postJSON(t, h, "/api/files/encode/summary", "secret",
			encodeBody(id, profileID, map[string]any{"quality_check": level}))
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("quality_check %q: got %d, want 422", level, w.Code)
		}
		w = postJSON(t, h, "/api/files/encode", "secret",
			encodeBody(id, profileID, map[string]any{"quality_check": level}))
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("start with quality_check %q: got %d, want 422", level, w.Code)
		}
	}
	for _, level := range []string{"", "default", "quick"} {
		var sum encodeApplySummaryResp
		decodeInto(t, postJSON(t, h, "/api/files/encode/summary", "secret",
			encodeBody(id, profileID, map[string]any{"quality_check": level})), &sum)
		if !sum.QualityCheckAvailable || sum.QualityCheckUnavailableReason != "" {
			t.Errorf("quality_check %q: available=%v reason=%q, want available", level,
				sum.QualityCheckAvailable, sum.QualityCheckUnavailableReason)
		}
	}

	// Single-file only, with save_as_new's message shape.
	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5", "-t", "1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", filepath.Join(lib.Path, "clip2.mp4")).CombinedOutput(); err != nil {
		t.Fatalf("second clip: %v: %s", err, out)
	}
	if _, err := scan.Scan(context.Background(), srv.store, *lib); err != nil {
		t.Fatal(err)
	}
	multi := map[string]any{
		"selector":   map[string]any{"query": map[string]any{"library": "lib"}},
		"profile_id": profileID, "quality_check": "default",
	}
	for _, path := range []string{"/api/files/encode/summary", "/api/files/encode"} {
		w := postJSON(t, h, path, "secret", multi)
		if w.Code != http.StatusUnprocessableEntity ||
			!strings.Contains(w.Body.String(), "quality_check requires the selection to resolve to exactly one file") {
			t.Errorf("%s over two files: %d %s, want 422", path, w.Code, w.Body)
		}
	}
}

// A server that cannot run the check says why on /summary, and refuses a
// start that asks for one with 503 before any job begins. A start without
// the check is unaffected.
func TestQualityCheckUnavailable(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	srv.qc = qualityChecker{
		available: func() string { return "the server's ffmpeg was built without libvmaf" },
		run: func(context.Context, check.Options, io.Writer) (check.Report, error) {
			t.Error("check ran on a server that cannot run it")
			return check.Report{}, nil
		},
	}

	var sum encodeApplySummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/encode/summary", "secret", encodeBody(id, profileID, nil)), &sum)
	if sum.QualityCheckAvailable || sum.QualityCheckUnavailableReason != "the server's ffmpeg was built without libvmaf" {
		t.Errorf("summary: available=%v reason=%q", sum.QualityCheckAvailable, sum.QualityCheckUnavailableReason)
	}

	w := postJSON(t, h, "/api/files/encode", "secret",
		encodeBody(id, profileID, map[string]any{"quality_check": "quick"}))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "libvmaf") {
		t.Fatalf("start with the check: %d %s, want 503 naming the reason", w.Code, w.Body)
	}
	if _, ok := srv.encodeApply.status(); ok {
		t.Error("a job was registered for a refused start")
	}

	w = postJSON(t, h, "/api/files/encode", "secret", encodeBody(id, profileID, nil))
	if w.Code != http.StatusAccepted {
		t.Fatalf("start without the check: %d %s", w.Code, w.Body)
	}
	row := waitEncodeIdle(t, h)
	if s := rowSummary(t, row); s.QualityCheck != nil {
		t.Errorf("summary has quality_check %+v for a pass that asked for none", s.QualityCheck)
	}
}

// In place: the check runs after the commit, comparing the retired original
// (in the trash) against the file now at the record's path; it holds the
// encode slot, reports phase quality_check with Done held back, and its
// report is framed into the saved output.
func TestQualityCheckInPlace(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}

	var got check.Options
	var slotsDuringCheck int
	var during encodeApplyJob
	var liveView []jobView
	fakeChecker(srv, func(_ context.Context, opts check.Options, out io.Writer) error {
		got = opts
		srv.fallbacks.mu.Lock()
		slotsDuringCheck = srv.fallbacks.oneShot
		srv.fallbacks.mu.Unlock()
		during, _ = srv.encodeApply.status()
		liveView = srv.encodeApply.snapshot()
		_, _ = io.WriteString(out, "VMAF 95.1  (excellent)\nno problem areas")
		return nil
	})

	w := postJSON(t, h, "/api/files/encode", "secret",
		encodeBody(id, profileID, map[string]any{"quality_check": "default"}))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	var started encodeApplyJob
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.QualityCheck != "default" || started.Phase != encodePhaseEncoding {
		t.Errorf("started job quality_check=%q phase=%q", started.QualityCheck, started.Phase)
	}
	row := waitEncodeIdle(t, h)

	// The two files: the retired original and the committed output.
	trashRoot := filepath.Join(lib.Path, ".tc-trash") + string(filepath.Separator)
	if !strings.HasPrefix(got.Source, trashRoot) || !filepath.IsAbs(got.Source) {
		t.Errorf("Source = %q, want the retired original under %s", got.Source, trashRoot)
	}
	if got.Encoded != filepath.Join(lib.Path, "clip.mp4") {
		t.Errorf("Encoded = %q, want the file at the record's path", got.Encoded)
	}
	for _, p := range []string{got.Source, got.Encoded} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("compared file missing after the pass: %v", err)
		}
	}
	if got.Color || got.Top != qcTop || got.WorkDir != "" || got.Stderr != nil {
		t.Errorf("options = %+v, want no color, top 3, a self-removing work dir, ffmpeg stderr discarded", got)
	}

	if slotsDuringCheck != 1 {
		t.Errorf("encode slots held during the check = %d, want 1", slotsDuringCheck)
	}
	srv.fallbacks.mu.Lock()
	after := srv.fallbacks.oneShot
	srv.fallbacks.mu.Unlock()
	if after != 0 {
		t.Errorf("encode slots held after the pass = %d, want 0", after)
	}
	if during.Phase != encodePhaseQualityCheck || during.Done != 0 || during.CurrentFile != id {
		t.Errorf("during the check: phase=%q done=%d current=%q, want quality_check, 0, the file",
			during.Phase, during.Done, during.CurrentFile)
	}
	if len(liveView) != 1 || liveView[0].Phase != encodePhaseQualityCheck || liveView[0].Percent != 0 {
		t.Errorf("live job view during the check = %+v", liveView)
	}

	if row.State != db.JobStateCompleted {
		t.Errorf("row state = %q", row.State)
	}
	s := rowSummary(t, row)
	if s.Result == nil || s.Result.Applied != 1 || len(s.Result.Failed) != 0 {
		t.Errorf("result = %+v", s.Result)
	}
	if s.QualityCheck == nil || s.QualityCheck.Level != "default" || s.QualityCheck.Status != qcCompleted ||
		s.QualityCheck.Error != "" {
		t.Errorf("quality_check = %+v", s.QualityCheck)
	}
	out := rowLog(t, h, row)
	header := strings.Index(out, "=== Quality check (default) ===")
	report := strings.Index(out, "VMAF 95.1  (excellent)\nno problem areas\n")
	footer := strings.Index(out, "=== Quality check completed in ")
	if header < 0 || report < header || footer < report {
		t.Errorf("saved output does not read header, report, footer:\n%s", out)
	}
}

// Save-as-new compares the untouched source against the placed new file.
func TestQualityCheckSaveAsNew(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}
	var got check.Options
	fakeChecker(srv, func(_ context.Context, opts check.Options, _ io.Writer) error {
		got = opts
		return nil
	})
	w := postJSON(t, h, "/api/files/encode", "secret", encodeBody(id, profileID, map[string]any{
		"quality_check": "quick", "save_as_new": true, "filename": "clip (encoded).mp4",
	}))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	row := waitEncodeIdle(t, h)
	if got.Source != filepath.Join(lib.Path, "clip.mp4") ||
		got.Encoded != filepath.Join(lib.Path, "clip (encoded).mp4") {
		t.Errorf("compared %q against %q", got.Encoded, got.Source)
	}
	if s := rowSummary(t, row); s.QualityCheck == nil || s.QualityCheck.Level != "quick" ||
		s.QualityCheck.Status != qcCompleted {
		t.Errorf("quality_check = %+v", s.QualityCheck)
	}
}

// A failed check is reported, and fails neither the job nor the file.
func TestQualityCheckFailureDoesNotFailTheJob(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	fakeChecker(srv, func(context.Context, check.Options, io.Writer) error {
		return errors.New("libvmaf pass failed")
	})
	w := postJSON(t, h, "/api/files/encode", "secret",
		encodeBody(id, profileID, map[string]any{"quality_check": "default"}))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	row := waitEncodeIdle(t, h)
	if row.State != db.JobStateCompleted || row.Failed != 0 {
		t.Errorf("row state=%q failed=%d, want completed with no failures", row.State, row.Failed)
	}
	s := rowSummary(t, row)
	if s.Result == nil || s.Result.Applied != 1 {
		t.Errorf("result = %+v, want the file applied", s.Result)
	}
	if s.QualityCheck == nil || s.QualityCheck.Status != qcFailed || s.QualityCheck.Error != "libvmaf pass failed" {
		t.Errorf("quality_check = %+v", s.QualityCheck)
	}
	if out := rowLog(t, h, row); !strings.Contains(out, "=== Quality check failed after ") ||
		!strings.Contains(out, "libvmaf pass failed ===") {
		t.Errorf("saved output lacks the failure footer:\n%s", out)
	}
}

// An encode that is refused never reaches the check, and the summary says
// it was skipped.
func TestQualityCheckSkippedWhenEncodeRefused(t *testing.T) {
	h, srv, _, profileID := encodeApplyServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}
	// An .mkv encodes to clip.mp4, which the fixture already holds, so
	// ApplyProfileFile refuses it before running anything.
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5", "-t", "1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", filepath.Join(lib.Path, "clip.mkv")).CombinedOutput(); err != nil {
		t.Fatalf("mkv clip: %v: %s", err, out)
	}
	if _, err := scan.Scan(context.Background(), srv.store, *lib); err != nil {
		t.Fatal(err)
	}
	mkv, ok, err := srv.store.FileIDByPath(context.Background(), "lib", "clip.mkv")
	if err != nil || !ok {
		t.Fatalf("mkv not indexed: %v", err)
	}
	fakeChecker(srv, func(context.Context, check.Options, io.Writer) error {
		t.Error("check ran on a refused encode")
		return nil
	})
	w := postJSON(t, h, "/api/files/encode", "secret",
		encodeBody(mkv, profileID, map[string]any{"quality_check": "default"}))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	s := rowSummary(t, waitEncodeIdle(t, h))
	if s.Result == nil || s.Result.Applied != 0 || len(s.Result.Skipped) != 1 {
		t.Errorf("result = %+v, want the file skipped", s.Result)

	}
	if s.QualityCheck == nil || s.QualityCheck.Status != qcSkipped || s.QualityCheck.Level != "default" {
		t.Errorf("quality_check = %+v, want skipped", s.QualityCheck)
	}
}

// Cancel during the check stops it, and leaves the encode committed: the
// row reads cancelled with the file applied, the check cancelled.
func TestQualityCheckCancel(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}
	inCheck := make(chan struct{})
	var once sync.Once
	fakeChecker(srv, func(ctx context.Context, _ check.Options, out io.Writer) error {
		_, _ = io.WriteString(out, "Comparing …\n")
		once.Do(func() { close(inCheck) })
		<-ctx.Done()
		return ctx.Err()
	})
	w := postJSON(t, h, "/api/files/encode", "secret",
		encodeBody(id, profileID, map[string]any{"quality_check": "default"}))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	select {
	case <-inCheck:
	case <-time.After(2 * time.Minute):
		t.Fatal("the check never started")
	}
	if w := adminReq(t, h, "DELETE", "/api/files/encode", ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	row := waitEncodeIdle(t, h)
	if row.State != db.JobStateCancelled {
		t.Errorf("row state = %q, want cancelled", row.State)
	}
	s := rowSummary(t, row)
	if s.Result == nil || s.Result.Applied != 1 {
		t.Errorf("result = %+v, want the file still applied", s.Result)
	}
	if s.QualityCheck == nil || s.QualityCheck.Status != qcCancelled {
		t.Errorf("quality_check = %+v, want cancelled", s.QualityCheck)
	}
	if out := rowLog(t, h, row); !strings.Contains(out, "=== Quality check cancelled after ") {
		t.Errorf("saved output lacks the cancel footer:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "clip.mp4")); err != nil {
		t.Errorf("the encoded file is not at its path: %v", err)
	}
}

// The real thing, when this host's ffmpeg has libvmaf: a check completes
// and its report lands in the saved output.
func TestQualityCheckRealVidqc(t *testing.T) {
	if err := check.Available(); err != nil {
		t.Skipf("vidqc cannot run here: %v", err)
	}
	h, _, id, profileID := encodeApplyServer(t)
	w := postJSON(t, h, "/api/files/encode", "secret",
		encodeBody(id, profileID, map[string]any{"quality_check": "quick"}))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	row := waitEncodeIdle(t, h)
	s := rowSummary(t, row)
	if s.QualityCheck == nil || s.QualityCheck.Status != qcCompleted {
		t.Fatalf("quality_check = %+v", s.QualityCheck)
	}
	if out := rowLog(t, h, row); !strings.Contains(out, "VMAF") {
		t.Errorf("saved output has no VMAF report:\n%s", out)
	}
}

func TestLineWriter(t *testing.T) {
	var lines []string
	w := &lineWriter{emit: func(l string) { lines = append(lines, l) }}
	_, _ = io.WriteString(w, "a\r\nb")
	_, _ = io.WriteString(w, "c\n\nd")
	w.Flush()
	w.Flush()
	if got := strings.Join(lines, "|"); got != "a|bc||d" {
		t.Errorf("lines = %q", got)
	}
}

func TestFormatElapsed(t *testing.T) {
	for d, want := range map[time.Duration]string{
		400 * time.Millisecond: "0s", 12 * time.Second: "12s",
		100 * time.Second: "1m 40s", 3785 * time.Second: "1h 3m 5s",
	} {
		if got := formatElapsed(d); got != want {
			t.Errorf("formatElapsed(%v) = %q, want %q", d, got, want)
		}
	}
}
