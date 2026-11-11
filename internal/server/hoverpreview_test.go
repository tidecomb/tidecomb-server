package server

import (
	"context"
	"image"
	_ "image/jpeg"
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
	"github.com/tidecomb/tidecomb-server/internal/thumbcache"
)

// hoverVideoLib builds a server over one video library holding one real,
// ffmpeg-synthesized clip of the given duration (seconds). Hover preview is
// on unless lib.HoverPreview is left at its zero value *and* the caller
// wants it off — callers that need it explicitly off should set
// lib.HoverPreview themselves and pass it through hoverVideoLibWith.
func hoverVideoLib(t *testing.T, lib config.Library, duration float64) (h http.Handler, thumbDir, id string) {
	t.Helper()
	lib.HoverPreview = true
	h, thumbDir, id, _ = hoverVideoLibWith(t, lib, duration)
	return h, thumbDir, id
}

// hoverVideoLibWith is hoverVideoLib without forcing HoverPreview on, so a
// caller can build a library with it explicitly off. It also hands back the
// *Server (newServer, not New — a test-only distinction; see newServer's own
// comment) so a saturation test can drive s.hoverSem directly.
func hoverVideoLibWith(t *testing.T, lib config.Library, duration float64) (h http.Handler, thumbDir, id string, srv *Server) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	s := mtest.Store(t)
	ctx := context.Background()

	libPath := t.TempDir()
	lib.ID = "vids"
	lib.Name = "Vids"
	lib.Path = libPath
	if lib.Type == "" {
		lib.Type = config.MediaTypeVideo
	}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(libPath, "clip.mp4")
	durArg := strconv.FormatFloat(duration, 'f', -1, 64)
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=15:duration="+durArg,
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src).CombinedOutput(); err != nil {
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

// A hover-preview frame renders, is cached under the documented name, and
// is a real JPEG at the library's configured width.
func TestHoverPreviewServesFrame(t *testing.T) {
	h, _, id := hoverVideoLib(t, config.Library{HoverPreviewFrames: 5, HoverPreviewWidth: 320}, 90)

	w := request(t, h, "GET", "/api/files/"+id+"/preview/0", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("preview/0: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "jpeg") {
		t.Errorf("Content-Type = %q, want image/jpeg", ct)
	}
	cfg, format, err := image.DecodeConfig(strings.NewReader(w.Body.String()))
	if err != nil {
		t.Fatalf("decoding the response: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("format = %q, want jpeg", format)
	}
	if cfg.Width != 320 && cfg.Height != 320 {
		t.Errorf("got %dx%d, want the long edge at the library's configured 320", cfg.Width, cfg.Height)
	}
}

// The cache file must round-trip through thumbcache.ParseName, or the
// eviction pass silently never collects it — the exact regression the item
// calls out as the single highest-risk change here.
func TestHoverPreviewCacheIsPrunable(t *testing.T) {
	h, thumbDir, id := hoverVideoLib(t, config.Library{HoverPreviewFrames: 5, HoverPreviewWidth: 320}, 90)

	w := request(t, h, "GET", "/api/files/"+id+"/preview/0", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("preview/0: status = %d: %s", w.Code, w.Body.String())
	}

	entries, err := os.ReadDir(thumbDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, de := range entries {
		if !strings.HasPrefix(de.Name(), "hover320-"+id+"-") {
			continue
		}
		found = true
		if _, _, _, ok := thumbcache.ParseName(de.Name()); !ok {
			t.Errorf("ParseName(%q) = false; thumb_evict would never collect it", de.Name())
		}
	}
	if !found {
		t.Fatalf("no hover320-%s-... cache file found among %v", id, entries)
	}
}

// n past the end of this file's offset ladder 404s, same as a feature-off
// library or a non-video file — the client cannot and need not tell these
// apart.
func TestHoverPreviewOutOfRangeIndex404s(t *testing.T) {
	h, _, id := hoverVideoLib(t, config.Library{HoverPreviewFrames: 2, HoverPreviewWidth: 160}, 90)

	w := request(t, h, "GET", "/api/files/"+id+"/preview/2", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("preview/2 with a 2-frame set: status = %d, want 404: %s", w.Code, w.Body.String())
	}
	// In range still works, so the 404 above is about the index, not the file.
	if w := request(t, h, "GET", "/api/files/"+id+"/preview/1", "secret"); w.Code != http.StatusOK {
		t.Errorf("preview/1 with a 2-frame set: status = %d, want 200: %s", w.Code, w.Body.String())
	}
}

// A malformed n is a 400, distinct from the 404 an out-of-range-but-numeric
// n gets.
func TestHoverPreviewMalformedIndexIs400(t *testing.T) {
	h, _, id := hoverVideoLib(t, config.Library{}, 90)

	for _, n := range []string{"abc", "-1"} {
		w := request(t, h, "GET", "/api/files/"+id+"/preview/"+n, "secret")
		if w.Code != http.StatusBadRequest {
			t.Errorf("preview/%s: status = %d, want 400: %s", n, w.Code, w.Body.String())
		}
	}
}

// The library resolver forces hover preview off for photo/audio regardless
// of the stored column (config.TestHoverPreviewEnabled covers the resolver
// itself); this is the HTTP-visible edge stage 1's close-out flagged as not
// yet exercised over HTTP. A photo file 404s on /preview for the "not
// video" reason.
func TestHoverPreviewOffLibrary404s(t *testing.T) {
	id := db.NewID()
	body := []byte("not really a jpeg")
	h, dir := photoLib(t, []db.File{{
		ID: id, Path: "a.jpg", Type: "photo", Size: int64(len(body)), Mtime: 1, LastSeen: 1,
	}})
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	w := request(t, h, "GET", "/api/files/"+id+"/preview/0", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("photo file: status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// A video library with the feature explicitly turned off also 404s, not
// just a non-video file.
func TestHoverPreviewDisabledOnLibrary404s(t *testing.T) {
	h, _, id, _ := hoverVideoLibWith(t, config.Library{HoverPreview: false}, 90)
	w := request(t, h, "GET", "/api/files/"+id+"/preview/0", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("hover_preview=false: status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// A saturated render budget answers 503 with Retry-After rather than
// queuing (acquireEncode's shape) — never an unbounded queue, since the
// client's hold-until-ready rule already turns "not ready" into the
// graceful-degradation story. Filling s.hoverSem directly, rather than
// firing enough concurrent requests to race the real DefaultConvertWorkers()
// budget, is what makes this deterministic.
func TestHoverPreviewSaturationReturns503(t *testing.T) {
	h, _, id, srv := hoverVideoLibWith(t, config.Library{HoverPreview: true, HoverPreviewFrames: 5}, 90)

	if cap(srv.hoverSem) == 0 {
		t.Fatal("hoverSem has no capacity")
	}
	for len(srv.hoverSem) < cap(srv.hoverSem) {
		srv.hoverSem <- struct{}{}
	}

	w := request(t, h, "GET", "/api/files/"+id+"/preview/0", "secret")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("with the render budget full: status = %d, want 503: %s", w.Code, w.Body.String())
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Error("503 missing Retry-After")
	}

	// Draining it back to empty lets the same request through, confirming
	// the 503 above was really about capacity and not something else.
	for len(srv.hoverSem) > 0 {
		<-srv.hoverSem
	}
	if w := request(t, h, "GET", "/api/files/"+id+"/preview/0", "secret"); w.Code != http.StatusOK {
		t.Errorf("with the render budget freed: status = %d, want 200: %s", w.Code, w.Body.String())
	}
}

// A 35-second phone-clip-sized duration is the case the ladder revision
// exists for: under the superseded 60-second-spacing rule this produced no
// frames at all. It must produce the full configured count now.
func TestHoverPreviewShortClipStillProducesFullCount(t *testing.T) {
	h, _, id := hoverVideoLib(t, config.Library{HoverPreviewFrames: 5}, 35)

	for n := 0; n < 5; n++ {
		w := request(t, h, "GET", "/api/files/"+id+"/preview/"+strconv.Itoa(n), "secret")
		if w.Code != http.StatusOK {
			t.Errorf("preview/%d on a 35s clip: status = %d, want 200: %s", n, w.Code, w.Body.String())
		}
	}
	if w := request(t, h, "GET", "/api/files/"+id+"/preview/5", "secret"); w.Code != http.StatusNotFound {
		t.Errorf("preview/5 (past the 5-frame set): status = %d, want 404", w.Code)
	}
}
