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

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/keyframes"
)

// cutJobOf fetches a file's current or most recent cut job — the stage 7
// status endpoint every poller (this file's own waitForCut, and the web
// editor) reads.
func cutJobOf(t *testing.T, h http.Handler, id string) cutJob {
	t.Helper()
	w := send(t, h, "GET", "/api/files/"+id+"/cut", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET cut status = %d, body %s", w.Code, w.Body)
	}
	var job cutJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

// waitForCut polls a file's cut job to completion — the same shape
// TestTranscribeEndToEnd's own poll loop uses (transcribe_test.go) — and
// fails the test outright on a reported error or a timeout, so every
// caller gets a clean, finished cutJob back rather than repeating the loop
// itself.
func waitForCut(t *testing.T, h http.Handler, id string) cutJob {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var job cutJob
	for {
		job = cutJobOf(t, h, id)
		if job.State == cutStateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the cut; last job %+v", job)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if job.Error != "" {
		t.Fatalf("cut failed: %s", job.Error)
	}
	return job
}

// cutFixture synthesizes a real, keyframe-irregular video directly under
// the "clips" library (bypassing Scan/RefreshMetadata, like synthVideoFile
// does) and returns its id, absolute path, and its real keyframe
// timestamps — the same technique internal/videocut's own tests use, since
// a valid cut request must name a start the file actually has.
func cutFixture(t *testing.T, srv *Server, rel string, seconds int) (id, abs string, times []float64) {
	t.Helper()
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs = filepath.Join(lib.Path, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=320x240:rate=10:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds),
		"-force_key_frames", "0,1.5,3.0,5.0",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", abs).CombinedOutput()
	if err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	times, err = keyframes.Index(context.Background(), abs, keyframes.Window{})
	if err != nil {
		t.Fatalf("keyframes.Index: %v", err)
	}
	if len(times) < 3 {
		t.Fatalf("fixture did not produce enough keyframes: %v", times)
	}

	// Index the real file directly (PutFile), the way synthVideoFile does
	// — but that helper writes its own fixture over abs, which would
	// destroy the forced keyframes just synthesized above, so this builds
	// the record by hand instead.
	rec := db.File{ID: db.NewID(), Library: "clips", Path: rel, Type: "video",
		Size: 16, Mtime: 1, LastSeen: 1, Title: "Cut fixture",
		Video: &db.VideoMeta{Duration: float64(seconds), VideoCodec: "h264", AudioCodec: "aac"}}
	if err := srv.store.PutFile(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return rec.ID, abs, times
}

// TestCutInPlaceReplacesFileAndRetiresOriginal is "Save cut" end to end:
// the response reflects the trimmed duration, the file at the original
// path is the trimmed result, and the pre-cut bytes survive in the
// library's trash rather than being destroyed.
func TestCutInPlaceReplacesFileAndRetiresOriginal(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs, times := cutFixture(t, srv, "cut.mp4", 8)
	start, end := times[1], times[3] // the ~1.5s and ~5.0s forced keyframes

	before, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}

	w := send(t, h, "POST", "/api/files/"+id+"/cut",
		fmt.Sprintf(`{"start":%v,"end":%v}`, start, end))
	if w.Code != http.StatusAccepted {
		t.Fatalf("cut: %d %s", w.Code, w.Body)
	}
	waitForCut(t, h, id)

	w = send(t, h, "GET", "/api/files/"+id, "")
	if w.Code != http.StatusOK {
		t.Fatalf("fetching the result: %d %s", w.Code, w.Body)
	}
	var rec struct {
		ID       string  `json:"id"`
		Duration float64 `json:"duration"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if rec.ID != id {
		t.Errorf("response id = %q, want the original id %q (in-place cut must not change it)", rec.ID, id)
	}
	// Slack of up to ~2 frames, not just rounding: videocut.Range.Args
	// uses "-t" (duration) rather than "-to" (absolute end) deliberately
	// (see its own doc comment — an input-side "-ss" paired with an
	// output-side "-to" is measured from the *rebased* timeline and
	// silently keeps far more than requested), and "-t" truncates to the
	// next frame boundary at or after the requested length rather than
	// stopping exactly on it. End was never required to be frame-exact —
	// only Start is (finding 1) — so this is accepted, not a bug.
	want := end - start
	if d := rec.Duration - want; d > 0.3 || d < -0.1 {
		t.Errorf("response duration = %v, want ~%v (+0 to +0.3s of end slack)", rec.Duration, want)
	}

	after, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) >= len(before) {
		t.Errorf("file at the original path (%d bytes) should be smaller than before the cut (%d bytes)", len(after), len(before))
	}

	trashed := filepath.Join(filepath.Dir(abs), ".tc-trash", "cut.mp4")
	if _, err := os.Stat(trashed); err != nil {
		t.Errorf("original should be retired into .tc-trash: %v", err)
	}
}

// TestCutSaveAsNewLeavesOriginalUntouched is "Save as new": a second file
// and record appear, and the original is byte-for-byte unchanged.
func TestCutSaveAsNewLeavesOriginalUntouched(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs, times := cutFixture(t, srv, "cutnew.mp4", 8)
	start, end := times[1], times[3]

	before, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}

	w := send(t, h, "POST", "/api/files/"+id+"/cut",
		fmt.Sprintf(`{"start":%v,"end":%v,"save_as_new":true}`, start, end))
	if w.Code != http.StatusAccepted {
		t.Fatalf("cut: %d %s", w.Code, w.Body)
	}
	job := waitForCut(t, h, id)
	if job.Result == nil || job.Result.NewID == "" {
		t.Fatalf("save-as-new job carries no new_id: %+v", job)
	}

	w = send(t, h, "GET", "/api/files/"+job.Result.NewID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("fetching the new record: %d %s", w.Code, w.Body)
	}
	var rec struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if rec.ID == id {
		t.Error("save-as-new must return the new record's id, not the original's")
	}
	if rec.Path != "cutnew (cut).mp4" {
		t.Errorf("response path = %q, want %q", rec.Path, "cutnew (cut).mp4")
	}

	after, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("save-as-new must leave the original file byte-identical")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(abs), "cutnew (cut).mp4")); err != nil {
		t.Errorf("new file should exist: %v", err)
	}
}

// TestCutForbiddenWithoutWriteAccess is the same gate every other edit
// endpoint has.
func TestCutForbiddenWithoutWriteAccess(t *testing.T) {
	h, _, id := testServer(t)
	createUser(t, h, `{"username":"cutviewer","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "cutviewer", "passphrase1")

	w := jsonReq(t, h, "POST", "/api/files/"+id+"/cut", `{"start":0,"end":1}`, viewer)
	if w.Code != http.StatusForbidden {
		t.Errorf("viewer cut: got %d, want 403 (%s)", w.Code, w.Body)
	}
}

// TestCutRejectsNonVideo is the video-only gate.
func TestCutRejectsNonVideo(t *testing.T) {
	// An audio file is cut too since TC-0249 (audiocut_test.go); only a photo,
	// which has no timeline, is refused here.
	h, photoID, _, _ := thumbMixedServer(t)

	for _, tc := range []struct{ name, id string }{
		{"photo", photoID},
	} {
		w := send(t, h, "POST", "/api/files/"+tc.id+"/cut", `{"start":0,"end":1}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), "video and audio files only") {
			t.Errorf("%s: unexpected reason: %s", tc.name, w.Body)
		}
	}
}

// TestCutRejectsInvalidRange covers ValidateRange's own cases at the HTTP
// boundary: inverted, zero-length, negative, and past a known duration.
func TestCutRejectsInvalidRange(t *testing.T) {
	h, _, id := testServer(t)

	for _, tc := range []struct{ name, body string }{
		{"inverted", `{"start":5,"end":1}`},
		{"zero length", `{"start":2,"end":2}`},
		{"negative start", `{"start":-1,"end":2}`},
		{"nan", `{"start":0,"end":null}`},
	} {
		w := send(t, h, "POST", "/api/files/"+id+"/cut", tc.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
	}
}

// TestCutRejectsOffKeyframeStart is decision 2/finding 1's server-side
// backstop: a start that is not a real keyframe must never reach ffmpeg,
// since a -c copy cut from there would produce a corrupt-looking file.
func TestCutRejectsOffKeyframeStart(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, _, times := cutFixture(t, srv, "offkey.mp4", 8)

	// Halfway between two real keyframes — not itself one, on a file whose
	// gaps (1.5s+) make "halfway" unambiguously off.
	off := (times[1] + times[2]) / 2

	w := send(t, h, "POST", "/api/files/"+id+"/cut", fmt.Sprintf(`{"start":%v,"end":%v}`, off, times[3]))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("off-keyframe start: got %d, want 422 (%s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "keyframe") {
		t.Errorf("refusal does not mention keyframes: %s", w.Body)
	}
}

// TestKeyframeCheckWindowCoversWorstDocumentedGap is a floor-pin, not a
// reproduction: a false-positive 422 on a genuine keyframe — reported
// against a real iPhone HEVC .mov and confirmed by hand against that real
// file, not reproducible with any synthetic fixture attempted while
// diagnosing it (real device muxers appear to produce something this
// codebase's own ffmpeg-built fixtures do not, even matching codec,
// framerate and B-frame settings) — turned out to be systemic, not an
// edge case: requesting handleCut's own bounded re-probe at an exact,
// real keyframe on that file returned only the *previous* keyframe, for
// every keyframe tried, because `-read_intervals`'s seek-to-at-or-before
// can land a full GOP before the target even when the target itself is
// an exact keyframe (see keyframeCheckWindow's own doc comment for the
// full account). The fix was widening the window's duration so it reads
// past the target regardless of where the seek actually lands; this test
// is what stops a future "0.05s is plenty, why is this 12s" cleanup from
// silently reintroducing that false rejection with no test to catch it.
// 12.0 comfortably exceeds the video cutter item's own finding 1 (gaps up
// to a measured 10.00s within one real file).
func TestKeyframeCheckWindowCoversWorstDocumentedGap(t *testing.T) {
	const worstDocumentedGap = 10.0 // finding 1's own measurement
	if keyframeCheckWindow <= worstDocumentedGap {
		t.Fatalf("keyframeCheckWindow = %v does not clear the worst documented "+
			"real-file GOP gap (%vs) with any margin — see this constant's own "+
			"doc comment before shrinking it", keyframeCheckWindow, worstDocumentedGap)
	}
}

// TestCutConflictWhileScanRunning and TestCutConflictWhileConvertRunning
// are finding 15's interlock: a cut creates or replaces bytes in the
// library, the same hazard a concurrent scan or conversion pass has.
func TestCutConflictWhileScanRunning(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, _, times := cutFixture(t, srv, "duringscan.mp4", 8)

	if _, started := srv.scans.begin("clips", 0, jobActor{}); !started {
		t.Fatal("could not claim the scan slot")
	}
	defer srv.scans.finish("clips", &scanResult{}, nil)

	w := send(t, h, "POST", "/api/files/"+id+"/cut", fmt.Sprintf(`{"start":%v,"end":%v}`, times[0], times[1]))
	if w.Code != http.StatusConflict {
		t.Fatalf("cut during a scan: got %d, want 409 (%s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "scan") {
		t.Errorf("refusal does not name the scan: %s", w.Body)
	}
}

func TestCutConflictWhileConvertRunning(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, _, times := cutFixture(t, srv, "duringconvert.mp4", 8)

	if _, ok := srv.converts.begin(context.Background(), "mp4", 85, 1, "stub", []string{"clips"}, jobActor{}); !ok {
		t.Fatal("could not claim the convert slot")
	}
	defer srv.converts.finish(&convertResult{}, nil)

	w := send(t, h, "POST", "/api/files/"+id+"/cut", fmt.Sprintf(`{"start":%v,"end":%v}`, times[0], times[1]))
	if w.Code != http.StatusConflict {
		t.Fatalf("cut during a conversion: got %d, want 409 (%s)", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "conversion") {
		t.Errorf("refusal does not name the conversion: %s", w.Body)
	}
}

// TestScanRefusesDuringCut is the same interlock, other direction —
// libraries.go must check cuts.runningIn exactly as it already checks
// converts/transcribes/transcribeBatch/encodeApply (job-queue item stage
// 7). Needs no real ffmpeg: cutter.begin doesn't touch a file, just claims
// the slot.
func TestScanRefusesDuringCut(t *testing.T) {
	srv, h, _, alphaID := newTestServer(t) // library id is always "clips"
	if _, _, ok := srv.cuts.begin(context.Background(), alphaID, "clips", false, jobActor{}); !ok {
		t.Fatal("could not claim the cut slot")
	}
	w := adminReq(t, h, "POST", "/api/libraries/clips/scan", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("scan during a cut = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "cut") {
		t.Errorf("refusal does not name the cut: %s", w.Body)
	}
}

// TestCutConflictOnUnwritableMount is the same mount gate every write
// endpoint has.
func TestCutConflictOnUnwritableMount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, _, times := cutFixture(t, srv, "unwritable.mp4", 8)

	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lib.Path, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(lib.Path, 0o755) })

	w := send(t, h, "POST", "/api/files/"+id+"/cut", fmt.Sprintf(`{"start":%v,"end":%v}`, times[0], times[1]))
	if w.Code != http.StatusConflict {
		t.Errorf("got %d, want 409 (%s)", w.Code, w.Body)
	}
}
