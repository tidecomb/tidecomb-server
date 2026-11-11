package server

import (
	"context"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
)

// mp4Fixture builds a tiny video+audio MP4 in dir/name.
func mp4Fixture(t *testing.T, dir, name string, seconds int) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(dir, name)
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=navy:s=160x120:r=5",
		"-f", "lavfi", "-i", "sine=f=440:r=16000",
		"-t", strconv.Itoa(seconds), "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	return path
}

// subtitlesServer builds a server over a library holding one real MP4
// with an actual mov_text track this server "wrote" — subwrite.Write,
// exactly as internal/transcribe.Run would — and returns the handler and
// that file's record id.
func subtitlesServer(t *testing.T) (http.Handler, string) {
	t.Helper()
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	clip := mp4Fixture(t, lib.Path, "clip.mp4", 4)
	cues := []subwrite.Cue{
		{Start: 0, End: 2 * time.Second, Text: "The quick brown fox."},
		{Start: 2 * time.Second, End: 4 * time.Second, Text: "Jumps over the lazy dog."},
	}
	if err := subwrite.Write(context.Background(), clip, cues, subwrite.Options{Language: "en"}); err != nil {
		t.Fatalf("writing fixture subtitle track: %v", err)
	}
	// Scan does the file-discovery walk (path/size/mtime) only; the
	// ffprobe-derived technical fields — including Subtitles — come from
	// the separate metadata pass, exactly as `tidecomb scan`'s own two phases do.
	if _, err := scan.Scan(context.Background(), store, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.RefreshMetadata(context.Background(), store, lib, scan.MetaOptions{}); err != nil {
		t.Fatal(err)
	}
	id, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip.mp4")
	if err != nil || !ok {
		t.Fatalf("fixture not indexed: %v", err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	return h, id
}

func TestHandleSubtitlesServesVTT(t *testing.T) {
	h, id := subtitlesServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles?format=vtt", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200; body %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/vtt" {
		t.Errorf("Content-Type = %q, want text/vtt", ct)
	}
	if !strings.HasPrefix(w.Body.String(), "WEBVTT") {
		t.Errorf("body does not look like WebVTT: %s", w.Body.String())
	}
	if cd := w.Header().Get("Content-Disposition"); cd != "" {
		t.Errorf("Content-Disposition = %q, want empty without ?download=1", cd)
	}
}

func TestHandleSubtitlesServesSRT(t *testing.T) {
	h, id := subtitlesServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles?format=srt", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200; body %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-subrip" {
		t.Errorf("Content-Type = %q, want application/x-subrip", ct)
	}
	if !strings.Contains(w.Body.String(), "-->") {
		t.Errorf("body does not look like SRT: %s", w.Body.String())
	}
}

// TestHandleSubtitlesDefaultFormatIsVTT: omitting ?format= must serve
// what a player's <track> needs, not require the caller to spell it out.
func TestHandleSubtitlesDefaultFormatIsVTT(t *testing.T) {
	h, id := subtitlesServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200; body %s", w.Code, w.Body)
	}
	if !strings.HasPrefix(w.Body.String(), "WEBVTT") {
		t.Errorf("body does not look like WebVTT: %s", w.Body.String())
	}
}

func TestHandleSubtitlesDownload(t *testing.T) {
	h, id := subtitlesServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles?download=1", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200; body %s", w.Code, w.Body)
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "attachment") || !strings.Contains(cd, "clip.vtt") {
		t.Errorf("Content-Disposition = %q, want attachment naming clip.vtt", cd)
	}
}

func TestHandleSubtitlesNoTracks(t *testing.T) {
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	mp4Fixture(t, lib.Path, "clip.mp4", 2)
	if _, err := scan.Scan(context.Background(), store, lib); err != nil {
		t.Fatal(err)
	}
	id, ok, err := store.FileIDByPath(context.Background(), lib.ID, "clip.mp4")
	if err != nil || !ok {
		t.Fatalf("fixture not indexed: %v", err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles", "secret")
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET on a file with no tracks = %d, want 404; body %s", w.Code, w.Body)
	}
}

func TestHandleSubtitlesBadFormat(t *testing.T) {
	h, id := subtitlesServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles?format=ass", "secret")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET with bad format = %d, want 400; body %s", w.Code, w.Body)
	}
}

func TestHandleSubtitlesTrackOutOfRange(t *testing.T) {
	h, id := subtitlesServer(t)
	w := request(t, h, "GET", "/api/files/"+id+"/subtitles?track=5", "secret")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET with out-of-range track = %d, want 400; body %s", w.Code, w.Body)
	}
}

// TestHandleSubtitlesRefusesBitmapCodec covers finding 3: a bitmap track
// (PGS, VobSub, …) 415s naming the codec instead of being shelled to
// ffmpeg and failing as a 500. Built directly against the store rather
// than a real fixture — per finding 6 no bitmap subtitle track exists in
// the real library, and none is needed here, since the refusal fires
// before the file is ever touched on disk.
func TestHandleSubtitlesRefusesBitmapCodec(t *testing.T) {
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	f := db.File{
		ID: db.NewID(), Library: lib.ID, Path: "clip.mkv", Type: "video",
		Size: 10, Mtime: 1, LastSeen: 1, Title: "Clip",
		Video: &db.VideoMeta{Subtitles: []db.SubtitleTrack{
			{Index: 0, Codec: "hdmv_pgs_subtitle", Bitmap: true},
		}},
	}
	if err := store.PutFile(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	w := request(t, h, "GET", "/api/files/"+f.ID+"/subtitles", "secret")
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("GET on a bitmap track = %d, want 415; body %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "hdmv_pgs_subtitle") {
		t.Errorf("415 body = %q, want it to name the codec", w.Body.String())
	}
}

// TestHandleSubtitlesEmptyCodecIsNotTreatedAsBitmap: a track with no
// Codec at all — the shape of every row indexed before this field
// existed — must not be refused as bitmap. "Unknown" keeps today's
// behavior, so this must fail (if at all) for some other reason, never
// 415.
func TestHandleSubtitlesEmptyCodecIsNotTreatedAsBitmap(t *testing.T) {
	store := mtest.Store(t)
	lib := config.Library{ID: "lib", Name: "Lib", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(context.Background(), &lib); err != nil {
		t.Fatal(err)
	}
	mp4Fixture(t, lib.Path, "clip.mp4", 2)
	f := db.File{
		ID: db.NewID(), Library: lib.ID, Path: "clip.mp4", Type: "video",
		Size: 10, Mtime: 1, LastSeen: 1, Title: "Clip",
		Video: &db.VideoMeta{Subtitles: []db.SubtitleTrack{{Index: 0}}},
	}
	if err := store.PutFile(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	_, h := newServer(Options{Store: store, Token: "secret", ThumbDir: t.TempDir(), DataDir: t.TempDir()})
	w := request(t, h, "GET", "/api/files/"+f.ID+"/subtitles", "secret")
	if w.Code == http.StatusUnsupportedMediaType {
		t.Fatalf("GET with an empty codec = 415, want anything else — unknown must not be treated as bitmap")
	}
}

// TestHandleSubtitlesRequiresReadAccess: unauthenticated must not reach
// far enough to distinguish a missing file from a missing track list.
func TestHandleSubtitlesRequiresReadAccess(t *testing.T) {
	h, _, _ := testServer(t)
	if w := jsonReq(t, h, "GET", "/api/files/nonexistent/subtitles", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET: got %d, want 401", w.Code)
	}
}
