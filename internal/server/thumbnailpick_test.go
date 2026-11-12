package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
)

// thumbCoverStream ffprobes path and returns the stream index of its
// attached_pic video stream, or nil when it has none.
func thumbCoverStream(t *testing.T, path string) *int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v",
		"-show_entries", "stream=index:stream_disposition=attached_pic",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) != 2 || f[1] != "1" {
			continue
		}
		n, err := strconv.Atoi(f[0])
		if err != nil {
			t.Fatalf("parsing stream index %q: %v", f[0], err)
		}
		return &n
	}
	return nil
}

// thumbVideoStreamCount counts every video-type stream (cover included) —
// the check that catches a pick appending beside an old cover instead of
// replacing it.
func thumbVideoStreamCount(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v", "-show_entries", "stream=index",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// TestThumbnailPickChangesCoverAndReplaces is findings 2 and the whole
// point of the endpoint, proven end to end: a pick embeds a cover, a
// second pick with a crop replaces it rather than appending beside it
// (finding 2 — the bug a first implementation gets wrong), and the
// response's cover_stream always names the stream that survives.
func TestThumbnailPickChangesCoverAndReplaces(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "pick.mp4", vcodec: "libx264", acodec: "aac", seconds: 5,
	})
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "pick.mp4")

	w := send(t, h, "PUT", "/api/files/"+id+"/thumbnail", `{"time":1}`)
	if w.Code != http.StatusOK {
		t.Fatalf("first pick: %d %s", w.Code, w.Body)
	}
	var rec struct {
		CoverStream *int `json:"cover_stream"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if rec.CoverStream == nil {
		t.Fatal("no cover_stream in the response after the first pick")
	}
	if n := thumbVideoStreamCount(t, abs); n != 2 {
		t.Fatalf("after one pick: %d video streams, want 2 (the track and its cover)", n)
	}
	onDisk := thumbCoverStream(t, abs)
	if onDisk == nil || *onDisk != *rec.CoverStream {
		t.Errorf("response cover_stream %v does not match the file's own attached_pic stream %v", rec.CoverStream, onDisk)
	}

	// Second pick, with a crop this time: must replace, not append.
	w = send(t, h, "PUT", "/api/files/"+id+"/thumbnail",
		`{"time":2,"crop":{"x":0.1,"y":0,"w":0.8,"h":1}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second pick: %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if n := thumbVideoStreamCount(t, abs); n != 2 {
		t.Errorf("after replacing: %d video streams, want 2 — the old cover must be dropped, not left beside the new one", n)
	}
	onDisk = thumbCoverStream(t, abs)
	if onDisk == nil || *onDisk != *rec.CoverStream {
		t.Errorf("response cover_stream %v does not match the file's own attached_pic stream %v after replacing", rec.CoverStream, onDisk)
	}
}

// TestThumbnailPickForbiddenWithoutWriteAccess is the same gate every
// other edit endpoint has: a viewer role can read but not write.
func TestThumbnailPickForbiddenWithoutWriteAccess(t *testing.T) {
	h, _, id := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")

	w := jsonReq(t, h, "PUT", "/api/files/"+id+"/thumbnail", `{"time":1}`, viewer)
	if w.Code != http.StatusForbidden {
		t.Errorf("viewer pick: got %d, want 403 (%s)", w.Code, w.Body)
	}
}

// thumbMixedServer builds one mixed library holding a photo, an audio
// file and a video, none with real media content — the kind gate must
// reject the first two before anything ever opens the file, so stub bytes
// are enough.
func thumbMixedServer(t *testing.T) (h http.Handler, photoID, audioID, videoID string) {
	t.Helper()
	s := mtest.Store(t)
	ctx := context.Background()

	libPath := t.TempDir()
	names := []string{"a.jpg", "b.m4a", "c.mp4"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(libPath, name), []byte("0123456789abcdef"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib := config.Library{ID: "roll", Name: "Roll", Path: libPath, Type: config.MediaTypeMixed}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	photo := db.File{ID: db.NewID(), Library: "roll", Path: "a.jpg", Type: "photo", Size: 16, Mtime: 1, LastSeen: 1}
	audio := db.File{ID: db.NewID(), Library: "roll", Path: "b.m4a", Type: "audio", Size: 16, Mtime: 1, LastSeen: 1}
	video := db.File{ID: db.NewID(), Library: "roll", Path: "c.mp4", Type: "video", Size: 16, Mtime: 1, LastSeen: 1}
	for _, f := range []db.File{photo, audio, video} {
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	handler, closer := New(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { closer.Close() })
	return handler, photo.ID, audio.ID, video.ID
}

// TestThumbnailPickRejectsNonVideo is the video-only gate: a photo or an
// audio file has no frame to pick, and must be rejected before ffmpeg is
// even checked for.
func TestThumbnailPickRejectsNonVideo(t *testing.T) {
	h, photoID, audioID, videoID := thumbMixedServer(t)

	for _, tc := range []struct{ name, id string }{
		{"photo", photoID}, {"audio", audioID},
	} {
		w := send(t, h, "PUT", "/api/files/"+tc.id+"/thumbnail", `{"time":1}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), "video files only") {
			t.Errorf("%s: unexpected reason: %s", tc.name, w.Body)
		}
	}

	// The video is not rejected for its kind (it may still 503 if ffmpeg
	// is not installed, or fail later on the stub bytes — this only checks
	// it clears the kind gate).
	w := send(t, h, "PUT", "/api/files/"+videoID+"/thumbnail", `{"time":1}`)
	if strings.Contains(w.Body.String(), "video files only") {
		t.Errorf("video rejected as a non-video kind: %s", w.Body)
	}
}

// TestThumbnailPickRejectsCropOutOfRange covers the crop validation: out
// of 0..1, zero extent, and an extent that pushes past the far edge are
// all 400s naming the field, before any write is attempted.
func TestThumbnailPickRejectsCropOutOfRange(t *testing.T) {
	requireFFmpeg(t)
	h, _, id := testServer(t)

	for _, tc := range []struct {
		name, body string
	}{
		{"negative x", `{"time":1,"crop":{"x":-0.1,"y":0,"w":0.5,"h":0.5}}`},
		{"w over 1", `{"time":1,"crop":{"x":0,"y":0,"w":1.5,"h":0.5}}`},
		{"zero width", `{"time":1,"crop":{"x":0,"y":0,"w":0,"h":0.5}}`},
		{"extends past the right edge", `{"time":1,"crop":{"x":0.6,"y":0,"w":0.5,"h":0.5}}`},
		{"negative time", `{"time":-1}`},
	} {
		w := send(t, h, "PUT", "/api/files/"+id+"/thumbnail", tc.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
	}
}

// TestThumbnailPickConflictOnUnwritableMount is the same mount gate every
// write endpoint has: a read-only library directory is a 409, not a 500
// or a silently-ignored write.
func TestThumbnailPickConflictOnUnwritableMount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	requireFFmpeg(t)
	srv, h, _, id := newTestServer(t)
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lib.Path, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(lib.Path, 0o755) })

	w := send(t, h, "PUT", "/api/files/"+id+"/thumbnail", `{"time":1}`)
	if w.Code != http.StatusConflict {
		t.Errorf("got %d, want 409 (%s)", w.Code, w.Body)
	}
}

// TestThumbnailPreviewReturnsAJPEG is the endpoint's basic contract: a
// real image, not touching the file, so a caller can show it before
// committing to a pick.
func TestThumbnailPreviewReturnsAJPEG(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "preview.mp4", vcodec: "libx264", acodec: "aac", seconds: 2,
	})
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "preview.mp4")
	before, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}

	w := send(t, h, "GET", "/api/files/"+id+"/thumbnail/preview?t=0.1&x=0.1&y=0.1&w=0.5&h=0.5", "")
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q, want image/jpeg", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store — this is never the same response twice", cc)
	}
	body := w.Body.Bytes()
	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Errorf("response does not start with a JPEG magic number (FF D8): got %d bytes", len(body))
	}

	after, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a preview must never write to the source file")
	}
}

// TestThumbnailPreviewDoesNotRequireAWritableMount is the deliberate
// difference from the pick endpoint: a preview only ever reads, so a
// currently read-only mount (which correctly 409s a real pick) must not
// block looking at the frame.
func TestThumbnailPreviewDoesNotRequireAWritableMount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the write bit")
	}
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "preview2.mp4", vcodec: "libx264", acodec: "aac", seconds: 2,
	})
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lib.Path, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(lib.Path, 0o755) })

	w := send(t, h, "GET", "/api/files/"+id+"/thumbnail/preview?t=0.1", "")
	if w.Code != http.StatusOK {
		t.Errorf("got %d, want 200 — a preview does not write, so the mount's writability is irrelevant (%s)", w.Code, w.Body)
	}
}

// TestThumbnailPreviewForbiddenWithoutWriteAccess mirrors the pick
// endpoint's gate: this is still a write-scoped action (it burns real
// ffmpeg work on the caller's behalf), not a public read.
func TestThumbnailPreviewForbiddenWithoutWriteAccess(t *testing.T) {
	h, _, id := testServer(t)
	createUser(t, h, `{"username":"viewer2","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer2", "passphrase1")

	w := jsonReq(t, h, "GET", "/api/files/"+id+"/thumbnail/preview?t=1", "", viewer)
	if w.Code != http.StatusForbidden {
		t.Errorf("viewer preview: got %d, want 403 (%s)", w.Code, w.Body)
	}
}

// TestThumbnailPreviewRejectsNonVideo mirrors the pick endpoint's kind
// gate.
func TestThumbnailPreviewRejectsNonVideo(t *testing.T) {
	h, photoID, audioID, _ := thumbMixedServer(t)

	for _, tc := range []struct{ name, id string }{
		{"photo", photoID}, {"audio", audioID},
	} {
		w := send(t, h, "GET", "/api/files/"+tc.id+"/thumbnail/preview?t=1", "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
	}
}

// TestThumbnailPreviewRejectsBadParams covers the query-param shape of
// the same validation the pick endpoint's JSON body gets: a missing or
// non-numeric t, and a crop out of 0..1 or with zero extent.
func TestThumbnailPreviewRejectsBadParams(t *testing.T) {
	requireFFmpeg(t)
	h, _, id := testServer(t)

	for _, tc := range []struct{ name, query string }{
		{"missing t", ""},
		{"non-numeric t", "t=soon"},
		{"negative t", "t=-1"},
		{"crop x negative", "t=1&x=-0.1&y=0&w=0.5&h=0.5"},
		{"crop w over 1", "t=1&x=0&y=0&w=1.5&h=0.5"},
		{"crop zero width", "t=1&x=0&y=0&w=0&h=0.5"},
		{"crop extends past the right edge", "t=1&x=0.6&y=0&w=0.5&h=0.5"},
	} {
		w := send(t, h, "GET", "/api/files/"+id+"/thumbnail/preview?"+tc.query, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
	}
}
