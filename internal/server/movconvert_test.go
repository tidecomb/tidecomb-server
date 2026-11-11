package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

func requireFFmpegForMovConvert(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
}

// synthMOVFile writes a real, tiny .mov (video + aac audio) to path.
func synthMOVFile(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=0.3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-f", "mov", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing .mov: %v: %s", err, out)
	}
}

// synthMOVBadAudioFile writes a real .mov whose only audio stream is
// adpcm — not MP4-legal, so convert.PlanLossless must refuse it.
func synthMOVBadAudioFile(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration=0.3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "adpcm_ima_wav",
		"-f", "mov", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing adpcm .mov: %v: %s", err, out)
	}
}

// addMovFile registers a real .mov (built by build) at rel under lib's
// path, indexes it as a video record, and returns its id.
func addMovFile(t *testing.T, srv *Server, libID, libPath, rel string, build func(t *testing.T, path string)) string {
	t.Helper()
	abs := filepath.Join(libPath, filepath.FromSlash(rel))
	build(t, abs)
	fi, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	f := db.File{ID: db.NewID(), Library: libID, Path: rel, Type: "video",
		Size: fi.Size(), Mtime: time.Now().Unix(), LastSeen: 1}
	if err := srv.store.PutFile(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	return f.ID
}

// TestMovConvertSummaryPlansAMovFile is the ordinary case: a real,
// convertible .mov is planned; the default fixture's .mp4 (from
// newTestServer) is blocked as "not a .mov or .mkv file".
func TestMovConvertSummaryPlansAMovFile(t *testing.T) {
	requireFFmpegForMovConvert(t)
	srv, h, _, mp4ID := newTestServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	movID := addMovFile(t, srv, "clips", lib.Path, "clip.mov", synthMOVFile)

	sel := map[string]any{"selector": map[string]any{"ids": []string{movID, mp4ID}}}
	w := postJSON(t, h, "/api/files/movconvert/summary", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("summary code %d: %s", w.Code, w.Body)
	}
	var sum movConvertSummaryResp
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 1 {
		t.Fatalf("planned = %d, want 1: %+v", sum.Planned, sum.Items)
	}
	itemsByID := map[string]movConvertItem{}
	for _, it := range sum.Items {
		itemsByID[it.ID] = it
	}
	if itemsByID[movID].Status != movConvertPlanned {
		t.Errorf(".mov item = %+v, want planned", itemsByID[movID])
	}
	if got := itemsByID[mp4ID]; got.Status != movConvertBlocked || got.Reason != "not a .mov or .mkv file" {
		t.Errorf(".mp4 item = %+v, want blocked/\"not a .mov or .mkv file\"", got)
	}
}

// TestMovConvertExecutesAndReindexesUnderSameID is the full round trip
// through the HTTP layer: summary says planned, execute actually
// converts, and the record keeps its id with its path now .mp4 — the
// same identity guarantee internal/scan.ConvertMovFile's own tests cover
// at the engine level, checked here at the API boundary too.
func TestMovConvertExecutesAndReindexesUnderSameID(t *testing.T) {
	requireFFmpegForMovConvert(t)
	srv, h, _, _ := newTestServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	movID := addMovFile(t, srv, "clips", lib.Path, "clip.mov", synthMOVFile)

	sel := map[string]any{"selector": map[string]any{"ids": []string{movID}}}
	w := postJSON(t, h, "/api/files/movconvert", "secret", sel)
	if w.Code != http.StatusOK {
		t.Fatalf("execute code %d: %s", w.Code, w.Body)
	}
	var res movConvertResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Converted != 1 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v", res)
	}

	rel, _, _, err := srv.store.FileIdentity(context.Background(), movID)
	if err != nil {
		t.Fatalf("record vanished after conversion: %v", err)
	}
	if rel != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4 — same id, new extension", rel)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "clip.mov")); err == nil {
		t.Error(".mov original should have been retired out of the library")
	}
}

// TestMovConvertRefusesIncompatibleAudio confirms convert.PlanLossless's
// refusal reaches the API: an adpcm .mov is blocked at summary time and
// reported (not silently dropped) in the skipped list at execute time,
// and its bytes are left untouched.
func TestMovConvertRefusesIncompatibleAudio(t *testing.T) {
	requireFFmpegForMovConvert(t)
	srv, h, _, _ := newTestServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	movID := addMovFile(t, srv, "clips", lib.Path, "bad.mov", synthMOVBadAudioFile)
	before, err := os.ReadFile(filepath.Join(lib.Path, "bad.mov"))
	if err != nil {
		t.Fatal(err)
	}

	sel := map[string]any{"selector": map[string]any{"ids": []string{movID}}}
	sw := postJSON(t, h, "/api/files/movconvert/summary", "secret", sel)
	var sum movConvertSummaryResp
	if err := json.Unmarshal(sw.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Planned != 0 || len(sum.Items) != 1 || sum.Items[0].Status != movConvertBlocked {
		t.Fatalf("summary = %+v, want the adpcm file blocked, not planned", sum)
	}

	w := postJSON(t, h, "/api/files/movconvert", "secret", sel)
	var res movConvertResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Converted != 0 || len(res.Skipped) != 1 {
		t.Fatalf("result = %+v, want the refusal reported as skipped, nothing converted", res)
	}

	after, err := os.ReadFile(filepath.Join(lib.Path, "bad.mov"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("a refused file must be left byte-identical")
	}
}

// TestMovConvertRequiresWriteAccess mirrors TestRefreshSummaryPlansEditableFiles'
// gate: without the write-access token, every item is blocked, and the
// execute endpoint must not touch the filesystem.
func TestMovConvertRequiresWriteAccess(t *testing.T) {
	requireFFmpegForMovConvert(t)
	srv, h, _, _ := newTestServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	movID := addMovFile(t, srv, "clips", lib.Path, "clip.mov", synthMOVFile)

	sel := map[string]any{"selector": map[string]any{"ids": []string{movID}}}
	w := postJSON(t, h, "/api/files/movconvert", "", sel)
	// No token at all on a server configured with one is unauthenticated,
	// same convention as every other batch action's auth test.
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401 without a token: %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, "clip.mov")); err != nil {
		t.Error("the file must be untouched when the request is unauthenticated")
	}
}
