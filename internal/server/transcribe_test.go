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
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// transcribeServer builds a server over a library holding one real MP4, and
// returns the handler and that file's record id.
func transcribeServer(t *testing.T) (http.Handler, *Server, string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	clip := filepath.Join(lib.Path, "clip.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5",
		"-f", "lavfi", "-i", "sine=f=440:r=16000",
		"-t", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", clip)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	if _, err := scan.Scan(context.Background(), store, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip.mp4")
	if err != nil || !ok {
		t.Fatalf("fixture not indexed: %v", err)
	}
	srv, h := newServer(Options{
		Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir(),
		WhisperModel: os.Getenv("TIDECOMB_TEST_WHISPER_MODEL"),
	})
	return h, srv, id
}

// requireModel skips a test that needs this server to actually be able to
// transcribe. No model is committed — the smallest real weights run to 141
// MiB — so these run where one is configured and skip elsewhere.
func requireModel(t *testing.T) {
	t.Helper()
	if os.Getenv("TIDECOMB_TEST_WHISPER_MODEL") == "" {
		t.Skip("set TIDECOMB_TEST_WHISPER_MODEL to run this")
	}
}

func jobOf(t *testing.T, h http.Handler, id string) transcribeJob {
	t.Helper()
	w := request(t, h, "GET", "/api/files/"+id+"/transcribe", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", w.Code, w.Body)
	}
	var job transcribeJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

// TestTranscribeStatusIdleForUntouchedFile: a client polling must not have
// to special-case the answer it will get most often.
func TestTranscribeStatusIdleForUntouchedFile(t *testing.T) {
	h, _, id := transcribeServer(t)
	job := jobOf(t, h, id)
	if job.State != transcribeStateIdle {
		t.Errorf("state = %q, want idle", job.State)
	}
	if job.File != id {
		t.Errorf("file = %q, want %q", job.File, id)
	}
}

// TestTranscribeUnavailableWithoutModel: the refusal must name which half
// is missing, since the remedies differ.
func TestTranscribeUnavailableWithoutModel(t *testing.T) {
	h, _, id := transcribeServer(t)
	if os.Getenv("TIDECOMB_TEST_WHISPER_MODEL") != "" {
		t.Skip("a model is configured; this covers the absent case")
	}
	w := adminReq(t, h, "POST", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST = %d, want 503; body %s", w.Code, w.Body)
	}
	// The body is JSON, so ">" arrives escaped; match on the words that
	// name each half rather than on punctuation.
	body := w.Body.String()
	if !strings.Contains(body, "whisper-cli") && !strings.Contains(body, "no model is installed") {
		t.Errorf("refusal names neither half: %s", body)
	}
}

// TestTranscribeRefusesUnsupportedContainer: mov_text is MP4-only, and the
// check happens before any CPU is spent.
func TestTranscribeRefusesUnsupportedContainer(t *testing.T) {
	requireModel(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib.Path, "clip.mkv"), []byte("xx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(context.Background(), store, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip.mkv")
	if err != nil || !ok {
		t.Skip("mkv fixture not indexed")
	}
	_, h := newServer(Options{
		Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir(),
		WhisperModel: os.Getenv("TIDECOMB_TEST_WHISPER_MODEL"),
	})
	w := adminReq(t, h, "POST", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST on .mkv = %d, want 400; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "MP4") {
		t.Errorf("refusal does not explain itself: %s", w.Body)
	}
}

// TestTranscribeRefusesDuringScan is the interlock from open question 7.
func TestTranscribeRefusesDuringScan(t *testing.T) {
	// The "can this server transcribe at all" check deliberately precedes
	// the interlock — a 503 is the right answer whatever else is running —
	// so this needs a model to reach the check it is about.
	requireModel(t)
	h, srv, id := transcribeServer(t)
	if _, started := srv.scans.begin("lib", 0, jobActor{}); !started {
		t.Fatal("could not claim the scan slot")
	}
	w := adminReq(t, h, "POST", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("POST during a scan = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "scan") {
		t.Errorf("refusal does not name the scan: %s", w.Body)
	}
}

// TestScanRefusesDuringTranscribe is the same interlock, other direction.
func TestScanRefusesDuringTranscribe(t *testing.T) {
	h, srv, id := transcribeServer(t)
	job, _, busy := srv.transcribes.begin(context.Background(), id, "lib", jobActor{})
	if job == nil {
		t.Fatalf("could not claim the transcribe slot (busy=%q)", busy)
	}
	w := adminReq(t, h, "POST", "/api/libraries/lib/scan", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("scan during a transcription = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "transcription") {
		t.Errorf("refusal does not name the transcription: %s", w.Body)
	}
}

// TestTranscribeOneAtATime: the slot is server-wide, and the refusal says
// whether it is this file or another.
func TestTranscribeOneAtATime(t *testing.T) {
	requireModel(t)
	h, srv, id := transcribeServer(t)

	job, _, _ := srv.transcribes.begin(context.Background(), id, "lib", jobActor{})
	if job == nil {
		t.Fatal("could not claim the slot")
	}
	w := adminReq(t, h, "POST", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("second POST = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "already being transcribed") {
		t.Errorf("refusal should name this same file: %s", w.Body)
	}

	// A different file must be told something different.
	other, _, busy := srv.transcribes.begin(context.Background(), "other-id", "lib", jobActor{})
	if other != nil || busy != id {
		t.Errorf("begin for another file: job=%v busy=%q, want refusal naming %q", other, busy, id)
	}
}

// TestTranscribeCancelForgetsTheJob: cancelling is the user's own act, not
// a fault, so it must not leave an error behind.
func TestTranscribeCancelForgetsTheJob(t *testing.T) {
	h, srv, id := transcribeServer(t)
	job, ctx, _ := srv.transcribes.begin(context.Background(), id, "lib", jobActor{})
	if job == nil {
		t.Fatal("could not claim the slot")
	}

	w := adminReq(t, h, "DELETE", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the job's context was not cancelled")
	}
	after := jobOf(t, h, id)
	if after.State != transcribeStateIdle {
		t.Errorf("state = %q after cancel, want idle", after.State)
	}
	if after.Error != "" {
		t.Errorf("cancelling left an error on the job: %q", after.Error)
	}
	// And the slot is free again.
	if _, _, busy := srv.transcribes.begin(context.Background(), "other", "lib", jobActor{}); busy != "" {
		t.Errorf("slot still held by %q after cancel", busy)
	}
}

// TestTranscribeRequiresWriteAccess: it rewrites the file, so read access
// is not enough — but polling status is.
func TestTranscribeRequiresWriteAccess(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer3","password":"passphrase3","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer3", "passphrase3")

	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/files/nonexistent/transcribe"},
		{"DELETE", "/api/files/nonexistent/transcribe"},
	} {
		if w := jsonReq(t, h, tc.method, tc.path, "", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s unauthenticated: got %d, want 401", tc.method, w.Code)
		}
		// A viewer gets 403 or 404 depending on resolution order; what
		// must never happen is 202.
		if w := jsonReq(t, h, tc.method, tc.path, "", cookie); w.Code == http.StatusAccepted {
			t.Errorf("%s as viewer was accepted", tc.method)
		}
	}
}

// TestTranscribeEndToEnd runs the whole surface against a real model.
func TestTranscribeEndToEnd(t *testing.T) {
	if os.Getenv("TIDECOMB_TEST_WHISPER_MODEL") == "" {
		t.Skip("set TIDECOMB_TEST_WHISPER_MODEL to run this")
	}
	h, _, id := transcribeServer(t)

	w := adminReq(t, h, "POST", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d, want 202; body %s", w.Code, w.Body)
	}
	var started transcribeJob
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.State != transcribeStateRunning {
		t.Errorf("202 body state = %q, want running", started.State)
	}

	deadline := time.Now().Add(3 * time.Minute)
	var job transcribeJob
	for {
		job = jobOf(t, h, id)
		if job.State == transcribeStateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; last job %+v", job)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if job.Error != "" {
		t.Fatalf("transcription failed: %s", job.Error)
	}
	if job.FinishedAt == 0 {
		t.Error("no finish time recorded")
	}
	// A tone has no speech, so zero cues and Written=false is the expected
	// outcome — and it must not read as an error.
	if job.Written && job.Cues == 0 {
		t.Error("reported a write with no cues")
	}
}
