package server

import (
	"context"
	"encoding/base64"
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

// waveVideoLib builds a server over one video library holding one real,
// ffmpeg-synthesized clip with a sine-tone audio track. Mirrors
// keyframeVideoLib's fixture shape.
func waveVideoLib(t *testing.T, duration float64, withAudio bool) (h http.Handler, thumbDir, id string, srv *Server) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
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
	audioCodec := ""
	if withAudio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:duration="+durArg)
		audioCodec = "aac"
	}
	args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p")
	if withAudio {
		args = append(args, "-c:a", "aac")
	}
	args = append(args, "-y", src)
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
		Video: &db.VideoMeta{Duration: duration, VideoCodec: "h264", AudioCodec: audioCodec},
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

// pollWaveform polls GET .../waveform until it stops answering 202, and
// fails the test if that takes longer than 5s.
func pollWaveform(t *testing.T, h http.Handler, id, query string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := request(t, h, "GET", "/api/files/"+id+"/waveform"+query, "secret")
		if w.Code != http.StatusAccepted {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatalf("waveform render never stopped answering 202")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestWaveformAsyncThenServesPeaks is the core contract, mirroring
// TestKeyframesAsyncThenServesIndex: a cache-miss request answers 202
// rather than blocking on the decode, and a later request is served the
// completed peak array from cache, non-silent for a real sine tone.
func TestWaveformAsyncThenServesPeaks(t *testing.T) {
	h, _, id, _ := waveVideoLib(t, 2, true)

	first := request(t, h, "GET", "/api/files/"+id+"/waveform", "secret")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first request: status = %d, want 202: %s", first.Code, first.Body.String())
	}
	if ra := first.Header().Get("Retry-After"); ra == "" {
		t.Error("202 missing Retry-After")
	}

	w := pollWaveform(t, h, id, "")
	if w.Code != http.StatusOK {
		t.Fatalf("after polling: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var body struct {
		Peaks string `json:"peaks"` // base64, per encoding/json's []byte handling
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding body: %v", err)
	}
	peaks, err := base64.StdEncoding.DecodeString(body.Peaks)
	if err != nil {
		t.Fatalf("decoding peaks base64: %v", err)
	}
	if len(peaks) == 0 {
		t.Fatal("peaks is empty")
	}
	var maxV byte
	for _, v := range peaks {
		if v > maxV {
			maxV = v
		}
	}
	if maxV == 0 {
		t.Errorf("peaks = %v, want a non-silent envelope for a real sine tone", peaks)
	}
}

// TestWaveformCachedResponseIsNotClientCacheable pins the same bug
// keyframes.go already fixed once (finding 13): this handler's on-disk
// cache is correctly keyed on {mtime}-{size}, but its URL never changes,
// so the 200 must not be cacheable by the client's own HTTP layer.
func TestWaveformCachedResponseIsNotClientCacheable(t *testing.T) {
	h, _, id, _ := waveVideoLib(t, 2, true)
	w := pollWaveform(t, h, id, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store — this file's own answer can change under this same URL", cc)
	}
}

// TestWaveformCacheIsPrunable is the round-trip the thumbcache package
// demands: a kind that never reaches thumbcache.ParseName is invisible to
// eviction.
func TestWaveformCacheIsPrunable(t *testing.T) {
	h, thumbDir, id, _ := waveVideoLib(t, 2, true)
	pollWaveform(t, h, id, "")

	entries, err := os.ReadDir(thumbDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, de := range entries {
		if !strings.HasPrefix(de.Name(), "wave") {
			continue
		}
		found = true
		gotID, gotKind, _, ok := thumbcache.ParseName(de.Name())
		if !ok || gotID != id || !strings.HasPrefix(gotKind, "wave") {
			t.Errorf("ParseName(%q) = (%q, %q, %v), want id %q, a wave* kind, true",
				de.Name(), gotID, gotKind, ok, id)
		}
	}
	if !found {
		t.Fatalf("no wave*-%s-... cache file found among %v", id, entries)
	}
}

// TestWaveformNoAudioStream404 confirms a video with no audio track 404s
// rather than answering 202 and hanging forever behind a doomed ffmpeg
// call — the item's explicit requirement, checked from the file's own
// recorded codec rather than by invoking ffmpeg and inspecting failure.
func TestWaveformNoAudioStream404(t *testing.T) {
	h, _, id, _ := waveVideoLib(t, 2, false)
	w := request(t, h, "GET", "/api/files/"+id+"/waveform", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("video with no audio stream: status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// TestWaveformPhoto404 confirms a photo file 404s rather than being
// treated as having a waveform.
func TestWaveformPhoto404(t *testing.T) {
	s := mtest.Store(t)
	ctx := context.Background()
	lib := config.Library{ID: "pics", Name: "Pics", Path: t.TempDir(), Type: config.MediaTypePhoto}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	id := db.NewID()
	if err := s.PutFile(ctx, db.File{
		ID: id, Library: "pics", Path: "photo.jpg", Type: "photo",
		Size: 10, Mtime: 1, LastSeen: 1,
	}); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})

	w := request(t, h, "GET", "/api/files/"+id+"/waveform", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("photo file: status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// TestWaveformSaturationReturns503 mirrors TestKeyframesSaturationReturns503:
// a full render budget answers 503 with Retry-After rather than queuing,
// and freeing it lets the same request through.
func TestWaveformSaturationReturns503(t *testing.T) {
	h, _, id, srv := waveVideoLib(t, 2, true)

	if cap(srv.waveSem) == 0 {
		t.Fatal("waveSem has no capacity")
	}
	for len(srv.waveSem) < cap(srv.waveSem) {
		srv.waveSem <- struct{}{}
	}

	w := request(t, h, "GET", "/api/files/"+id+"/waveform", "secret")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("with the render budget full: status = %d, want 503: %s", w.Code, w.Body.String())
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Error("503 missing Retry-After")
	}

	for len(srv.waveSem) > 0 {
		<-srv.waveSem
	}
	w = pollWaveform(t, h, id, "")
	if w.Code != http.StatusOK {
		t.Errorf("with the render budget freed: status = %d, want 200: %s", w.Code, w.Body.String())
	}
}

// TestBeginWaveRenderDedupesInFlight is a pure unit test of the tracking
// logic without any real ffmpeg, mirroring
// TestBeginKeyframeRenderDedupesInFlight.
func TestBeginWaveRenderDedupesInFlight(t *testing.T) {
	srv := &Server{waveSem: make(chan struct{}, 1), waveInFlight: make(map[string]struct{})}

	if got := srv.beginWaveRender("a"); got != waveStarted {
		t.Fatalf("first begin(a) = %v, want waveStarted", got)
	}
	if got := srv.beginWaveRender("a"); got != waveAlreadyRunning {
		t.Fatalf("second begin(a) = %v, want waveAlreadyRunning", got)
	}
	if got := srv.beginWaveRender("b"); got != waveAtCapacity {
		t.Fatalf("begin(b) with the one slot held by a = %v, want waveAtCapacity", got)
	}

	srv.finishWaveRender("a")
	if got := srv.beginWaveRender("a"); got != waveStarted {
		t.Fatalf("begin(a) after finish = %v, want waveStarted", got)
	}
}

// TestWaveformBucketsParam confirms ?buckets= reaches the cache key (a
// different count gets its own cache entry, not a collision) and that an
// invalid value is rejected with 400 rather than silently falling back to
// the default.
func TestWaveformBucketsParam(t *testing.T) {
	h, thumbDir, id, _ := waveVideoLib(t, 2, true)

	w := pollWaveform(t, h, id, "?buckets=64")
	if w.Code != http.StatusOK {
		t.Fatalf("buckets=64: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	entries, err := os.ReadDir(thumbDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, de := range entries {
		if strings.HasPrefix(de.Name(), "wave64-"+id+"-") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no wave64-%s-... cache file found among %v", id, entries)
	}

	for _, bad := range []string{"?buckets=0", "?buckets=-1", "?buckets=abc", "?buckets=999999"} {
		w := request(t, h, "GET", "/api/files/"+id+"/waveform"+bad, "secret")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", bad, w.Code, w.Body.String())
		}
	}
}
