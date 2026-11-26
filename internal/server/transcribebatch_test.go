package server

import (
	"context"
	"encoding/json"
	"fmt"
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

func batchStatus(t *testing.T, h http.Handler) transcribeBatchJob {
	t.Helper()
	w := request(t, h, "GET", "/api/files/transcribe", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", w.Code, w.Body)
	}
	var job transcribeBatchJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

// TestTranscribeBatchSummaryNoBackend: without a model, every item reports
// why — the same "no_backend" convert.go already uses for the equivalent
// case, so the two bulk actions read consistently.
func TestTranscribeBatchSummaryNoBackend(t *testing.T) {
	h, _, id := transcribeServer(t)
	if os.Getenv("TIDECOMB_TEST_WHISPER_MODEL") != "" {
		t.Skip("a model is configured; this covers the absent case")
	}
	var sum transcribeBatchSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/transcribe/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}}), &sum)

	if sum.Ready {
		t.Error("Ready = true with no model configured")
	}
	if sum.Count != 1 || sum.Planned != 0 {
		t.Errorf("count/planned = %d/%d, want 1/0", sum.Count, sum.Planned)
	}
	if len(sum.Items) != 1 || sum.Items[0].Status != tbNoBackend {
		t.Errorf("items = %+v, want one no_backend item", sum.Items)
	}
}

// TestTranscribeBatchSummaryPlanned: with a real model, the one supported
// file in the selection is planned.
func TestTranscribeBatchSummaryPlanned(t *testing.T) {
	requireModel(t)
	h, _, id := transcribeServer(t)

	var sum transcribeBatchSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/transcribe/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}}), &sum)

	if !sum.Ready {
		t.Fatal("Ready = false with a model configured")
	}
	if sum.Planned != 1 {
		t.Errorf("planned = %d, want 1", sum.Planned)
	}
	if len(sum.Items) != 1 || sum.Items[0].Status != tbPlanned {
		t.Errorf("items = %+v, want one planned item", sum.Items)
	}
}

// TestTranscribeBatchUnavailableWithoutModel: same refusal shape as the
// interactive action for the same reason — the two remedies differ.
func TestTranscribeBatchUnavailableWithoutModel(t *testing.T) {
	h, _, id := transcribeServer(t)
	if os.Getenv("TIDECOMB_TEST_WHISPER_MODEL") != "" {
		t.Skip("a model is configured; this covers the absent case")
	}
	w := postJSON(t, h, "/api/files/transcribe", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST = %d, want 503; body %s", w.Code, w.Body)
	}
}

// TestTranscribeBatchRefusesDuringScan mirrors the interactive action's
// own interlock (open question 7), applied to the batch start instead.
func TestTranscribeBatchRefusesDuringScan(t *testing.T) {
	requireModel(t)
	h, srv, id := transcribeServer(t)
	if _, started := srv.scans.begin("lib", 0, jobActor{}); !started {
		t.Fatal("could not claim the scan slot")
	}
	w := postJSON(t, h, "/api/files/transcribe", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}})
	if w.Code != http.StatusConflict {
		t.Fatalf("POST during a scan = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "scan") {
		t.Errorf("refusal does not name the scan: %s", w.Body)
	}
}

// TestScanRefusesDuringTranscribeBatch is the same interlock, other
// direction — libraries.go must check the batch tracker exactly as it
// already checks the interactive one.
func TestScanRefusesDuringTranscribeBatch(t *testing.T) {
	h, srv, _ := transcribeServer(t)
	if _, started := srv.transcribeBatch.begin(context.Background(), 1, []string{"lib"}, jobActor{}); !started {
		t.Fatal("could not claim the batch slot")
	}
	w := adminReq(t, h, "POST", "/api/libraries/lib/scan", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("scan during a batch = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "batch") {
		t.Errorf("refusal does not name the batch: %s", w.Body)
	}
}

// TestTranscribeBatchOneAtATime: like the interactive slot, only one pass
// runs server-wide.
func TestTranscribeBatchOneAtATime(t *testing.T) {
	requireModel(t)
	h, srv, id := transcribeServer(t)

	if _, started := srv.transcribeBatch.begin(context.Background(), 1, []string{"lib"}, jobActor{}); !started {
		t.Fatal("could not claim the slot")
	}
	w := postJSON(t, h, "/api/files/transcribe", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}})
	if w.Code != http.StatusConflict {
		t.Fatalf("second POST = %d, want 409; body %s", w.Code, w.Body)
	}
}

// TestTranscribeBatchCancel: cancelling stops the worker's context and
// leaves the tracker idle, ready for another pass — the same shape
// TestTranscribeCancelForgetsTheJob verifies for the interactive slot.
func TestTranscribeBatchCancel(t *testing.T) {
	h, srv, _ := transcribeServer(t)
	ctx, started := srv.transcribeBatch.begin(context.Background(), 1, []string{"lib"}, jobActor{})
	if !started {
		t.Fatal("could not claim the slot")
	}

	w := adminReq(t, h, "DELETE", "/api/files/transcribe", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the batch's context was not cancelled")
	}
	// Cancel only requests it — unlike the interactive slot's forget-on-
	// cancel, freeing the slot is runTranscribeBatch's job once it
	// actually notices ctx.Err() and stops, since a batch pass may be
	// mid-file (a subprocess exec.CommandContext is killing) rather than
	// idle the instant Cancel is pressed. Still running here is correct
	// until that happens; simulate the worker's own finish() to verify
	// the other half of the contract.
	if !srv.transcribeBatch.running() {
		t.Error("state went idle before the worker reported finished")
	}
	srv.transcribeBatch.finish(&transcribeBatchResult{}, nil)
	after := batchStatus(t, h)
	if after.State != transBatchStateIdle {
		t.Errorf("state = %q after finish, want idle", after.State)
	}
	// And the slot is free again.
	if _, started := srv.transcribeBatch.begin(context.Background(), 1, []string{"lib"}, jobActor{}); !started {
		t.Error("slot still held after finish")
	}
}

// TestTranscribeBatchCancelRequiresWriteAccess: a caller who cannot write
// any library the running pass touches must not be able to stop it.
func TestTranscribeBatchCancelRequiresWriteAccess(t *testing.T) {
	h, srv, _ := transcribeServer(t)
	if _, started := srv.transcribeBatch.begin(context.Background(), 1, []string{"lib"}, jobActor{}); !started {
		t.Fatal("could not claim the slot")
	}
	createUser(t, h, `{"username":"viewer4","password":"passphrase4","roles":{"lib":"viewer"}}`)
	cookie := login(t, h, "viewer4", "passphrase4")
	w := jsonReq(t, h, "DELETE", "/api/files/transcribe", "", cookie)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer DELETE = %d, want 403; body %s", w.Code, w.Body)
	}
	if !srv.transcribeBatch.running() {
		t.Error("the pass was stopped despite the refusal")
	}
}

// TestTranscribeRefusesFileBeingBatched: handleTranscribe's half of the
// interactive/batch coexistence check — see runTranscribeBatch for the
// other half. Like TestTranscribeRefusesDuringScan, the "can this server
// transcribe at all" check precedes this one, so it needs a model to
// reach the check it is about.
func TestTranscribeRefusesFileBeingBatched(t *testing.T) {
	requireModel(t)
	h, srv, id := transcribeServer(t)
	if _, started := srv.transcribeBatch.begin(context.Background(), 1, []string{"lib"}, jobActor{}); !started {
		t.Fatal("could not claim the batch slot")
	}
	srv.transcribeBatch.progress(0, id) // simulate the pass being on this file right now

	w := adminReq(t, h, "POST", "/api/files/"+id+"/transcribe", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("POST while batched = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "batch") {
		t.Errorf("refusal does not name the batch: %s", w.Body)
	}
}

// TestTranscribeBatchRequiresWriteAccess mirrors the interactive action's
// own access test for the start/summary/status trio.
func TestTranscribeBatchRequiresWriteAccess(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer5","password":"passphrase5","roles":{"clips":"viewer"}}`)
	cookie := login(t, h, "viewer5", "passphrase5")

	body := `{"selector":{"ids":["nonexistent"]}}`
	if w := jsonReq(t, h, "POST", "/api/files/transcribe", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated POST: got %d, want 401", w.Code)
	}
	if w := jsonReq(t, h, "POST", "/api/files/transcribe", body, cookie); w.Code == http.StatusAccepted {
		t.Error("viewer POST was accepted")
	}
}

// TestTranscribeBatchEndToEnd runs a two-file selection through the whole
// surface against a real model, verifying the serial queue actually
// transcribes every planned file.
func TestTranscribeBatchEndToEnd(t *testing.T) {
	requireModel(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	// Two clips, so the pass has more than one file to actually be
	// serial *over* — the frequency differs only so the fixtures are
	// distinct files rather than byte-identical copies.
	for name, freq := range map[string]int{"clip1.mp4": 440, "clip2.mp4": 220} {
		cmd := exec.Command("ffmpeg", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5",
			"-f", "lavfi", "-i", fmt.Sprintf("sine=f=%d:r=16000", freq),
			"-t", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
			filepath.Join(lib.Path, name))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture %s: %v: %s", name, err, out)
		}
	}
	if _, err := scan.Scan(context.Background(), store, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip1.mp4")
	if err != nil || !ok {
		t.Fatalf("clip1 not indexed: %v", err)
	}
	id2, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip2.mp4")
	if err != nil || !ok {
		t.Fatalf("clip2 not indexed: %v", err)
	}
	_, h := newServer(Options{
		Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir(),
		WhisperModel: os.Getenv("TIDECOMB_TEST_WHISPER_MODEL"),
	})

	w := postJSON(t, h, "/api/files/transcribe", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id, id2}}})
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d, want 202; body %s", w.Code, w.Body)
	}

	deadline := time.Now().Add(5 * time.Minute)
	var job transcribeBatchJob
	for {
		job = batchStatus(t, h)
		if job.State == transBatchStateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; last job %+v", job)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if job.Error != "" {
		t.Fatalf("batch failed structurally: %s", job.Error)
	}
	if job.Result == nil || job.Result.Transcribed != 2 {
		t.Fatalf("result = %+v, want both files transcribed", job.Result)
	}
	if len(job.Result.Failed) != 0 {
		t.Errorf("failed = %+v, want none", job.Result.Failed)
	}
}
