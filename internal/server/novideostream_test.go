package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// TestNoVideoStreamIsNotFoundNotError: a video-kind file the scan found no
// video stream in (an audio-only .mkv) has nothing to draw. Its poster and
// hover frames are a plain 404, not ffmpeg's failure as a 500. A file not
// yet scanned is still tried.
func TestNoVideoStreamIsNotFoundNotError(t *testing.T) {
	srv, h, media, _ := newTestServer(t)
	ctx := context.Background()
	dir := filepath.Dir(media)
	for _, name := range []string{"audioonly.mkv", "pending.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not really a video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scanned := db.File{ID: db.NewID(), Library: "clips", Path: "CC/Album/5/audioonly.mkv", Type: "video",
		Size: 18, Mtime: 1, LastSeen: 1,
		Video: &db.VideoMeta{Duration: 60, AudioCodec: "flac"}}
	pending := db.File{ID: db.NewID(), Library: "clips", Path: "CC/Album/5/pending.mkv", Type: "video",
		Size: 18, Mtime: 1, LastSeen: 1}
	for _, f := range []db.File{scanned, pending} {
		if err := srv.store.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	for _, path := range []string{
		"/api/files/" + scanned.ID + "/thumb?w=320",
		"/api/files/" + scanned.ID + "/thumb?w=320&t=5",
		"/api/files/" + scanned.ID + "/preview/0",
	} {
		w := request(t, h, "GET", path, "secret")
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s, want 404", path, w.Code, w.Body)
		}
	}
	// The poster's 404 says why; the pending file never gets that answer,
	// whatever its render then does.
	if w := request(t, h, "GET", "/api/files/"+scanned.ID+"/thumb?w=320", "secret"); !strings.Contains(w.Body.String(), "no video stream") {
		t.Errorf("poster 404 body: %s", w.Body)
	}
	if w := request(t, h, "GET", "/api/files/"+pending.ID+"/thumb?w=320", "secret"); strings.Contains(w.Body.String(), "no video stream") {
		t.Errorf("an unscanned file was refused as having no video stream: %d %s", w.Code, w.Body)
	}
}
