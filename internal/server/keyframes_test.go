package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/thumbcache"
)

// keyframeVideoLib builds a server over one video library holding one
// real, ffmpeg-synthesized clip with keyframes forced at the given
// timestamps (comma-separated, ffmpeg's own -force_key_frames syntax).
// Mirrors hoverVideoLibWith's fixture shape.
func keyframeVideoLib(t *testing.T, duration float64, forced string) (h http.Handler, thumbDir, id string, srv *Server) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()

	libPath := t.TempDir()
	lib := config.Library{ID: "vids", Name: "Vids", Path: libPath, Type: config.MediaTypeVideo}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(libPath, "clip.mp4")
	durArg := strconv.FormatFloat(duration, 'f', -1, 64)
	args := []string{"-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=" + durArg}
	if forced != "" {
		args = append(args, "-force_key_frames", forced)
	}
	args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	fileID := db.NewID()
	f := db.File{
		ID: fileID, Library: "vids", Path: "clip.mp4", Type: "video",
		Size: info.Size(), Mtime: info.ModTime().Unix(), LastSeen: 1,
		Video: &db.VideoMeta{Duration: duration, VideoCodec: "h264"},
	}
	if err := s.PutFile(ctx, f); err != nil {
		t.Fatal(err)
	}

	thumbDir = t.TempDir()
	server, handler := newServer(Options{Store: s, Token: "secret", ThumbDir: thumbDir,
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { server.Close() })
	return handler, thumbDir, fileID, server
}

// pollKeyframes polls GET .../keyframes until it stops answering 202, and
// fails the test if that takes longer than 5s — generous for a
// ten-second, ten-fps synthetic clip, but well short of "hung".
func pollKeyframes(t *testing.T, h http.Handler, id string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := request(t, h, "GET", "/api/files/"+id+"/keyframes", "secret")
		if w.Code != http.StatusAccepted {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatalf("keyframe index never stopped answering 202")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestKeyframesAsyncThenServesIndex is the core stage-1 contract: a
// cache-miss request answers 202 rather than blocking on the probe, and a
// later request is served the completed index from cache — with the exact
// irregular timestamps the file was built with (finding 1's variable-GOP
// case), not anything evenly spaced.
func TestKeyframesAsyncThenServesIndex(t *testing.T) {
	h, _, id, _ := keyframeVideoLib(t, 10, "0,1.5,3,7,7.5")

	first := request(t, h, "GET", "/api/files/"+id+"/keyframes", "secret")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first request: status = %d, want 202: %s", first.Code, first.Body.String())
	}
	if ra := first.Header().Get("Retry-After"); ra == "" {
		t.Error("202 missing Retry-After")
	}

	w := pollKeyframes(t, h, id)
	if w.Code != http.StatusOK {
		t.Fatalf("after polling: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var body struct {
		Times []float64 `json:"times"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding body: %v", err)
	}
	want := []float64{0, 1.5, 3, 7, 7.5}
	if len(body.Times) != len(want) {
		t.Fatalf("times = %v, want exactly %v", body.Times, want)
	}
	for i, wt := range want {
		if diff := body.Times[i] - wt; diff > 0.05 || diff < -0.05 {
			t.Errorf("times[%d] = %v, want ~%v (got %v)", i, body.Times[i], wt, body.Times)
		}
	}
}

// TestKeyframesCachedResponseIsNotClientCacheable pins the bug a real cut
// found: this handler's own on-disk cache is correctly keyed on
// {mtime}-{size} (finding 19), but its URL — /api/files/{id}/keyframes —
// never changes, so a `Cache-Control` that lets a *client's* own HTTP layer
// (a browser's fetch cache, `URLSession`'s `URLCache`) hold onto a 200 by
// URL alone would keep answering a stale pre-cut array long after a cut
// changed the real answer, with no way for that client to know to ask
// again. Reproduced identically on the web dashboard and both native
// clients after a real cut — the one thing all three shared was this
// response, not any client-side code — and `no-store` is what a client
// cannot legally cache under, unlike any positive `max-age`.
func TestKeyframesCachedResponseIsNotClientCacheable(t *testing.T) {
	h, _, id, _ := keyframeVideoLib(t, 10, "0,1.5,3,7,7.5")
	w := pollKeyframes(t, h, id)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store — this file's own answer can change under this same URL", cc)
	}
}

// TestKeyframesCacheIsPrunable is the round-trip the item calls for: a
// kind that never reaches thumbcache.ParseName is invisible to eviction.
func TestKeyframesCacheIsPrunable(t *testing.T) {
	h, thumbDir, id, _ := keyframeVideoLib(t, 5, "")
	pollKeyframes(t, h, id)

	entries, err := os.ReadDir(thumbDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, de := range entries {
		if !strings.HasPrefix(de.Name(), "keyframes-"+id+"-") {
			continue
		}
		found = true
		gotID, gotKind, _, ok := thumbcache.ParseName(de.Name())
		if !ok || gotID != id || gotKind != "keyframes" {
			t.Errorf("ParseName(%q) = (%q, %q, %v), want (%q, %q, true)",
				de.Name(), gotID, gotKind, ok, id, "keyframes")
		}
	}
	if !found {
		t.Fatalf("no keyframes-%s-... cache file found among %v", id, entries)
	}
}

// TestKeyframesNoVideoStream404 confirms an audio file 404s rather than
// returning an empty array — the item's explicit requirement, so a client
// can tell "no video here" apart from "index not built yet".
func TestKeyframesNoVideoStream404(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	lib := config.Library{ID: "aud", Name: "Audio", Path: t.TempDir(), Type: config.MediaTypeAudio}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	id := db.NewID()
	if err := s.PutFile(ctx, db.File{
		ID: id, Library: "aud", Path: "song.mp3", Type: "audio",
		Size: 10, Mtime: 1, LastSeen: 1,
	}); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})

	w := request(t, h, "GET", "/api/files/"+id+"/keyframes", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("audio file: status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// TestKeyframesSaturationReturns503 mirrors
// TestHoverPreviewSaturationReturns503: a full render budget answers 503
// with Retry-After rather than queuing, and freeing it lets the same
// request through — confirming the 503 was really about capacity.
func TestKeyframesSaturationReturns503(t *testing.T) {
	h, _, id, srv := keyframeVideoLib(t, 5, "")

	if cap(srv.keyframeSem) == 0 {
		t.Fatal("keyframeSem has no capacity")
	}
	for len(srv.keyframeSem) < cap(srv.keyframeSem) {
		srv.keyframeSem <- struct{}{}
	}

	w := request(t, h, "GET", "/api/files/"+id+"/keyframes", "secret")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("with the render budget full: status = %d, want 503: %s", w.Code, w.Body.String())
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Error("503 missing Retry-After")
	}

	for len(srv.keyframeSem) > 0 {
		<-srv.keyframeSem
	}
	w = pollKeyframes(t, h, id)
	if w.Code != http.StatusOK {
		t.Errorf("with the render budget freed: status = %d, want 200: %s", w.Code, w.Body.String())
	}
}

// TestBeginKeyframeRenderDedupesInFlight is a pure unit test of the
// tracking logic without any real ffmpeg: two requests for the same cache
// path must not both start a probe, and a different path is still bounded
// by the semaphore.
func TestBeginKeyframeRenderDedupesInFlight(t *testing.T) {
	srv := &Server{keyframeSem: make(chan struct{}, 1), keyframeInFlight: make(map[string]struct{})}

	if got := srv.beginKeyframeRender("a"); got != keyframeStarted {
		t.Fatalf("first begin(a) = %v, want keyframeStarted", got)
	}
	if got := srv.beginKeyframeRender("a"); got != keyframeAlreadyRunning {
		t.Fatalf("second begin(a) = %v, want keyframeAlreadyRunning", got)
	}
	if got := srv.beginKeyframeRender("b"); got != keyframeAtCapacity {
		t.Fatalf("begin(b) with the one slot held by a = %v, want keyframeAtCapacity", got)
	}

	srv.finishKeyframeRender("a")
	if got := srv.beginKeyframeRender("a"); got != keyframeStarted {
		t.Fatalf("begin(a) after finish = %v, want keyframeStarted", got)
	}
}

// TestKeyframesWindowed confirms the from/to parameters answer inline
// (never 202) and reject an invalid range.
func TestKeyframesWindowed(t *testing.T) {
	h, _, id, _ := keyframeVideoLib(t, 10, "0,2,4,6,8")

	w := request(t, h, "GET", "/api/files/"+id+"/keyframes?from=3&to=6", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("windowed request: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body struct {
		Times []float64 `json:"times"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding body: %v", err)
	}
	// The keyframe at 4 must be present; nothing at or past 8 should be.
	var sawFour bool
	for _, tm := range body.Times {
		if tm >= 8 {
			t.Errorf("windowed result included %v, past the file's own end of range", tm)
		}
		if tm > 3.9 && tm < 4.1 {
			sawFour = true
		}
	}
	if !sawFour {
		t.Errorf("windowed result = %v, expected to include the keyframe at ~4", body.Times)
	}

	bad := request(t, h, "GET", "/api/files/"+id+"/keyframes?from=6&to=3", "secret")
	if bad.Code != http.StatusBadRequest {
		t.Errorf("inverted range: status = %d, want 400: %s", bad.Code, bad.Body.String())
	}
}
