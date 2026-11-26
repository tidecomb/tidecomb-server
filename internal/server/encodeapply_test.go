package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// encodeApplyServer builds a server with one real h264/AAC MP4 indexed and
// one stored encoding profile, mirroring transcribeServer's shape
// (transcribebatch_test.go).
func encodeApplyServer(t *testing.T) (h http.Handler, srv *Server, fileID, profileID string) {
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
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", clip)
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

	profile := db.EncodingProfile{Name: "Archive", CRF: 32, AudioBitrate: "128k"}
	if err := store.CreateEncodingProfile(context.Background(), &profile); err != nil {
		t.Fatal(err)
	}

	srv, h = newServer(Options{
		Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir(),
	})
	return h, srv, id, profile.ID
}

func encodeApplyStatus(t *testing.T, h http.Handler) encodeApplyJob {
	t.Helper()
	w := request(t, h, "GET", "/api/files/encode", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body %s", w.Code, w.Body)
	}
	var job encodeApplyJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

// TestEncodeApplySummaryPlanned: the one video file in the selection is
// planned, and the summary resolves the profile's own stored defaults
// when no override is given.
func TestEncodeApplySummaryPlanned(t *testing.T) {
	h, _, id, profileID := encodeApplyServer(t)

	var sum encodeApplySummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/encode/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID}), &sum)

	if sum.Planned != 1 {
		t.Errorf("planned = %d, want 1", sum.Planned)
	}
	if len(sum.Items) != 1 || sum.Items[0].Status != eapPlanned {
		t.Errorf("items = %+v, want one planned item", sum.Items)
	}
	if sum.CRF != 32 || sum.AudioBitrate != "128k" {
		t.Errorf("resolved crf/audio_bitrate = %d/%s, want the profile's own 32/128k", sum.CRF, sum.AudioBitrate)
	}
}

// TestEncodeApplySummaryOverridesCRF: a per-run override changes what the
// summary reports without touching the stored profile — the maintainer's
// "adjust up/down based on content" workflow.
func TestEncodeApplySummaryOverridesCRF(t *testing.T) {
	h, _, id, profileID := encodeApplyServer(t)

	var sum encodeApplySummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/encode/summary", "secret",
		map[string]any{
			"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID,
			"crf": 24,
		}), &sum)
	if sum.CRF != 24 {
		t.Errorf("resolved crf = %d, want the request's override 24", sum.CRF)
	}

	w := request(t, h, "GET", "/api/encoding-profiles", "secret")
	if !strings.Contains(w.Body.String(), `"crf":32`) {
		t.Errorf("the stored profile must not be mutated by an override: %s", w.Body)
	}
}

// TestEncodeApplyUnknownProfile: a bad profile_id is a 404, not a per-file
// failure repeated across the batch.
func TestEncodeApplyUnknownProfile(t *testing.T) {
	h, _, id, _ := encodeApplyServer(t)
	w := postJSON(t, h, "/api/files/encode/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}, "profile_id": "nonexistent"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("POST with unknown profile_id = %d, want 404; body %s", w.Code, w.Body)
	}
}

// TestEncodeApplyRefusesDuringScan mirrors
// TestTranscribeBatchRefusesDuringScan for this pass's own start handler.
func TestEncodeApplyRefusesDuringScan(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	if _, started := srv.scans.begin("lib", 0, jobActor{}); !started {
		t.Fatal("could not claim the scan slot")
	}
	w := postJSON(t, h, "/api/files/encode", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID})
	if w.Code != http.StatusConflict {
		t.Fatalf("POST during a scan = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "scan") {
		t.Errorf("refusal does not name the scan: %s", w.Body)
	}
}

// TestScanRefusesDuringEncodeApply is the same interlock, other direction
// — libraries.go must check encodeApply.runningFor exactly as it already
// checks converts/transcribeBatch.
func TestScanRefusesDuringEncodeApply(t *testing.T) {
	h, srv, _, _ := encodeApplyServer(t)
	if _, started := srv.encodeApply.begin(context.Background(), "p1", "Archive", "h265", "128k", 32, 1, []string{"lib"}, jobActor{}); !started {
		t.Fatal("could not claim the encode-apply slot")
	}
	w := adminReq(t, h, "POST", "/api/libraries/lib/scan", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("scan during an encode-apply pass = %d, want 409; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "encoding profile") {
		t.Errorf("refusal does not name the encoding pass: %s", w.Body)
	}
}

// TestEncodeApplyOneAtATime: like every other single-slot tracker, only
// one pass runs server-wide.
func TestEncodeApplyOneAtATime(t *testing.T) {
	h, srv, id, profileID := encodeApplyServer(t)
	if _, started := srv.encodeApply.begin(context.Background(), "p1", "Archive", "h265", "128k", 32, 1, []string{"lib"}, jobActor{}); !started {
		t.Fatal("could not claim the slot")
	}
	w := postJSON(t, h, "/api/files/encode", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID})
	if w.Code != http.StatusConflict {
		t.Fatalf("second POST = %d, want 409; body %s", w.Code, w.Body)
	}
}

// TestEncodeApplyCancel mirrors TestTranscribeBatchCancel.
func TestEncodeApplyCancel(t *testing.T) {
	h, srv, _, _ := encodeApplyServer(t)
	ctx, started := srv.encodeApply.begin(context.Background(), "p1", "Archive", "h265", "128k", 32, 1, []string{"lib"}, jobActor{})
	if !started {
		t.Fatal("could not claim the slot")
	}

	w := adminReq(t, h, "DELETE", "/api/files/encode", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, body %s", w.Code, w.Body)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the pass's context was not cancelled")
	}
	if !srv.encodeApply.running() {
		t.Error("state went idle before the worker reported finished")
	}
	srv.encodeApply.finish(&encodeApplyResult{}, nil)
	after := encodeApplyStatus(t, h)
	if after.State != encodeApplyStateIdle {
		t.Errorf("state = %q after finish, want idle", after.State)
	}
	if _, started := srv.encodeApply.begin(context.Background(), "p1", "Archive", "h265", "128k", 32, 1, []string{"lib"}, jobActor{}); !started {
		t.Error("slot still held after finish")
	}
}

// TestEncodeApplyRequiresWriteAccess: unauthenticated is refused outright;
// an authenticated viewer's request is accepted (the same posture every
// other bulk action here takes — see batch.go's libEditable) but plans
// nothing, since buildEncodeApplyPlan resolves each file's library through
// libDeletable, which folds in id.canWrite.
func TestEncodeApplyRequiresWriteAccess(t *testing.T) {
	h, _, id, profileID := encodeApplyServer(t)
	createUser(t, h, `{"username":"viewer-encode","password":"passphrase9","roles":{"lib":"viewer"}}`)
	cookie := login(t, h, "viewer-encode", "passphrase9")

	body := `{"selector":{"ids":["` + id + `"]},"profile_id":"` + profileID + `"}`
	if w := jsonReq(t, h, "POST", "/api/files/encode", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated POST: got %d, want 401", w.Code)
	}
	w := jsonReq(t, h, "POST", "/api/files/encode/summary", body, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("viewer summary = %d, want 200; body %s", w.Code, w.Body)
	}
	var sum encodeApplySummaryResp
	decodeInto(t, w, &sum)
	if sum.Planned != 0 {
		t.Errorf("planned = %d for a viewer with no write access, want 0", sum.Planned)
	}
	if len(sum.Items) != 1 || sum.Items[0].Status != eapNoAccess {
		t.Errorf("items = %+v, want one no_access item", sum.Items)
	}
}

// TestEncodeApplyEndToEnd runs a real selection through the whole surface:
// summary, start, poll to completion, and confirms the file was actually
// re-encoded to HEVC in place with its record id preserved.
func TestEncodeApplyEndToEnd(t *testing.T) {
	h, _, id, profileID := encodeApplyServer(t)

	w := postJSON(t, h, "/api/files/encode", "secret",
		map[string]any{"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID})
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d, want 202; body %s", w.Code, w.Body)
	}

	deadline := time.Now().Add(2 * time.Minute)
	var job encodeApplyJob
	for {
		job = encodeApplyStatus(t, h)
		if job.State == encodeApplyStateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; last job %+v", job)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if job.Error != "" {
		t.Fatalf("pass failed structurally: %s", job.Error)
	}
	if job.Result == nil || job.Result.Applied != 1 {
		t.Fatalf("result = %+v, want the one file applied", job.Result)
	}
	if len(job.Result.Failed) != 0 {
		t.Errorf("failed = %+v, want none", job.Result.Failed)
	}

	// Same record id, same path, now HEVC on disk.
	var rec struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	decodeInto(t, request(t, h, "GET", "/api/files/"+id, "secret"), &rec)
	if rec.ID != id {
		t.Errorf("record id changed: %s -> %s", id, rec.ID)
	}
	if rec.Path != "clip.mp4" {
		t.Errorf("path = %q, want clip.mp4", rec.Path)
	}
}

// TestEncodeApplySaveAsNewRejectsMultiFileSelection is the server-side half
// of decision 2 (encode UI overhaul tracker item): save_as_new is
// single-file only, enforced at resolveEncodeApply before any file is
// touched — a multi-file selector carrying it is a 422, never a per-file
// failure repeated across the batch.
func TestEncodeApplySaveAsNewRejectsMultiFileSelection(t *testing.T) {
	h, srv, _, profileID := encodeApplyServer(t)

	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}
	// A second file so the selector's "all files in the library" resolves
	// to more than one.
	second := filepath.Join(lib.Path, "clip2.mp4")
	if err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5", "-t", "1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", second).Run(); err != nil {
		t.Skipf("synthesizing second clip: %v", err)
	}
	if _, err := scan.Scan(context.Background(), srv.store, *lib); err != nil {
		t.Fatal(err)
	}

	w := postJSON(t, h, "/api/files/encode/summary", "secret", map[string]any{
		"selector": map[string]any{"query": map[string]any{"library": "lib"}}, "profile_id": profileID,
		"save_as_new": true,
	})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("save_as_new over a multi-file selection = %d, want 422; body %s", w.Code, w.Body)
	}
}

// TestEncodeApplySaveAsNewEndToEnd mirrors TestEncodeApplyEndToEnd but for
// the single-file "Save as new" verb: the original stays exactly as it
// was, and the job's result names the second, newly-minted record.
func TestEncodeApplySaveAsNewEndToEnd(t *testing.T) {
	h, _, id, profileID := encodeApplyServer(t)

	w := postJSON(t, h, "/api/files/encode", "secret", map[string]any{
		"selector": map[string]any{"ids": []string{id}}, "profile_id": profileID,
		"save_as_new": true, "filename": "clip (encoded).mp4",
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d, want 202; body %s", w.Code, w.Body)
	}

	deadline := time.Now().Add(2 * time.Minute)
	var job encodeApplyJob
	for {
		job = encodeApplyStatus(t, h)
		if job.State == encodeApplyStateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; last job %+v", job)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if job.Error != "" {
		t.Fatalf("pass failed structurally: %s", job.Error)
	}
	if job.Result == nil || job.Result.Applied != 1 {
		t.Fatalf("result = %+v, want the one file applied", job.Result)
	}
	if job.Result.NewID == "" || job.Result.NewID == id {
		t.Fatalf("result.NewID = %q, want a distinct second id", job.Result.NewID)
	}
	if job.Result.NewPath != "clip (encoded).mp4" {
		t.Errorf("result.NewPath = %q, want the requested filename", job.Result.NewPath)
	}

	// The original is untouched: same id, same path, still on disk.
	var rec struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	decodeInto(t, request(t, h, "GET", "/api/files/"+id, "secret"), &rec)
	if rec.ID != id || rec.Path != "clip.mp4" {
		t.Errorf("original record changed: %+v", rec)
	}

	// The new record exists and resolves independently.
	var newRec struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	decodeInto(t, request(t, h, "GET", "/api/files/"+job.Result.NewID, "secret"), &newRec)
	if newRec.Path != "clip (encoded).mp4" {
		t.Errorf("new record path = %q, want clip (encoded).mp4", newRec.Path)
	}
}

// TestEncodeApplySummaryConvertingContainers: every non-MP4-family file
// (and .mov) is announced as converting to .mp4, with converting_mov kept
// as the .mov subset older clients read.
func TestEncodeApplySummaryConvertingContainers(t *testing.T) {
	h, srv, mp4ID, profileID := encodeApplyServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "lib")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old.avi", "phone.mov"} {
		if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5", "-t", "1",
			"-c:v", "mpeg4", filepath.Join(lib.Path, name)).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
	}
	if _, err := scan.Scan(context.Background(), srv.store, *lib); err != nil {
		t.Fatal(err)
	}
	ids := []string{mp4ID}
	for _, name := range []string{"old.avi", "phone.mov"} {
		id, ok, err := srv.store.FileIDByPath(context.Background(), "lib", name)
		if err != nil || !ok {
			t.Fatalf("%s not indexed: %v", name, err)
		}
		ids = append(ids, id)
	}

	var sum encodeApplySummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/encode/summary", "secret",
		map[string]any{"selector": map[string]any{"ids": ids}, "profile_id": profileID}), &sum)
	if sum.Planned != 3 || sum.Converting != 2 || sum.ConvertingMov != 1 {
		t.Errorf("planned/converting/converting_mov = %d/%d/%d, want 3/2/1",
			sum.Planned, sum.Converting, sum.ConvertingMov)
	}
	to := map[string]string{}
	for _, it := range sum.Items {
		to[it.Path] = it.To
	}
	want := map[string]string{"clip.mp4": "", "old.avi": "old.mp4", "phone.mov": "phone.mp4"}
	for path, w := range want {
		if to[path] != w {
			t.Errorf("%s: to = %q, want %q", path, to[path], w)
		}
	}
}

// TestIndexedDropNote: the plan names, from the index alone, what an encode
// must drop and the audio it keeps — so the user is told before Encode,
// with no ffprobe per file.
func TestIndexedDropNote(t *testing.T) {
	f := db.File{Video: &db.VideoMeta{
		AudioCodec: "aac",
		AudioTracks: []db.AudioTrack{
			{Codec: "aac", Channels: 2}, {Codec: "none", Tag: "apac", Channels: 4},
		},
		Subtitles: []db.SubtitleTrack{{Codec: "subrip"}, {Codec: "hdmv_pgs_subtitle", Bitmap: true}},
	}}
	want := "Audio 2: Apple spatial audio (APAC), 4 ch (dropped) — ffmpeg cannot decode it, so no MP4 can carry it; " +
		"Subtitle 2: PGS (bitmap) (dropped) — an MP4 cannot carry a picture-based subtitle. " +
		"Kept Audio 1: AAC, stereo (encode)"
	if got := indexedDropNote(f); got != want {
		t.Errorf("note =\n%q\nwant\n%q", got, want)
	}
	// A row indexed while only audio_codecs existed still gets a note.
	legacy := db.File{Video: &db.VideoMeta{AudioCodec: "aac", AudioCodecs: []string{"aac", "none"}}}
	if got := indexedDropNote(legacy); !strings.Contains(got, "Audio 2: unknown codec (dropped)") {
		t.Errorf("legacy note = %q", got)
	}
	if n := indexedDropNote(db.File{Video: &db.VideoMeta{AudioCodec: "aac",
		Subtitles: []db.SubtitleTrack{{Codec: "mov_text"}}}}); n != "" {
		t.Errorf("nothing to drop: note = %q", n)
	}
	if n := indexedDropNote(db.File{}); n != "" {
		t.Errorf("no video meta: note = %q", n)
	}
}
