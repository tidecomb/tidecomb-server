package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/search"
)

// TestDownloadTranscodeVideoWithoutMaterializingAFile is stage 3's own
// verification, the audio cap's TestStreamCapsAudioWithoutMaterializingAFile
// (synccapstream_test.go) inverted for video: a device asking
// ?transcode=video for a file it cannot decode gets back a whole,
// resumable file — Content-Length set, a Range request honoured — with
// nothing left behind in the library directory once the response is
// served.
func TestDownloadTranscodeVideoWithoutMaterializingAFile(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	defer srv.fallbacks.Close()

	lib, err := srv.store.GetLibrary(t.Context(), "clips")
	if err != nil {
		t.Fatal(err)
	}

	// A real video-class failure: HEVC/AC-3, which PlanFor sends down the
	// re-encode path rather than a cheap stream-copy — the expensive case
	// this endpoint exists for.
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "download/encode.mp4", vcodec: "libx265", acodec: "ac3",
		indexVideo: "hevc", indexAudio: "ac3", seconds: 3,
	})

	// Captured after the source fixture is written, so this is a
	// before/after of the *transcode request*, not of the setup.
	before := listFiles(t, lib.Path)

	w := adminReq(t, h, "GET", "/api/files/"+id+"/stream?transcode=video&download=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("transcoded download: %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); cd == "" {
		t.Error("no Content-Disposition on a ?download=1 request")
	} else if want := ".mp4"; !strings.Contains(cd, want) {
		t.Errorf("Content-Disposition = %q, want a %s filename", cd, want)
	}

	// Resumable: a real Content-Length, not the chunked encoding
	// serveCappedAudio's own comment says a straight-to-response stream is
	// stuck with.
	cl := w.Header().Get("Content-Length")
	if cl == "" {
		t.Fatal("no Content-Length on the transcoded response")
	}
	wantLen, err := strconv.Atoi(cl)
	if err != nil {
		t.Fatalf("Content-Length %q: %v", cl, err)
	}
	body := w.Body.Bytes()
	if len(body) != wantLen {
		t.Errorf("body length = %d, Content-Length said %d", len(body), wantLen)
	}
	if len(body) == 0 {
		t.Fatal("transcoded download returned an empty body")
	}

	// Nothing was written to the library while producing that response —
	// the temp file lives, and dies, outside it.
	after := listFiles(t, lib.Path)
	if len(after) != len(before) {
		t.Errorf("library directory changed serving a transcoded download: before %v, after %v", before, after)
	}

	// A Range request is honoured — the reason this endpoint remuxes to a
	// seekable temp file with remux.Run instead of streaming straight into
	// the response the way the audio cap does.
	req := httptest.NewRequest("GET", "/api/files/"+id+"/stream?transcode=video", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Range", "bytes=0-3")
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	if rw.Code != http.StatusPartialContent {
		t.Fatalf("range request: %d %s", rw.Code, rw.Body)
	}
	if got := rw.Body.Len(); got != 4 {
		t.Errorf("ranged body length = %d, want 4", got)
	}
	if cr := rw.Header().Get("Content-Range"); cr == "" {
		t.Error("no Content-Range on a ranged transcoded response")
	}
}

// TestDownloadTranscodeVideoOnlyValidForVideo mirrors max_bitrate's own
// type gate: the parameter is refused outright for a non-video file
// instead of silently doing nothing. Per-file type wins over the "clips"
// library's own video type (fileKind), so this needs its own record rather
// than the shared "Alpha" fixture, which is itself typed video.
func TestDownloadTranscodeVideoOnlyValidForVideo(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	audio := db.File{ID: db.NewID(), Library: "clips", Path: "not-a-video.mp3", Type: "audio",
		Size: 10, Mtime: 1, LastSeen: 1, Title: "Not Video"}
	if err := srv.store.PutFile(t.Context(), audio); err != nil {
		t.Fatal(err)
	}
	w := adminReq(t, h, "GET", "/api/files/"+audio.ID+"/stream?transcode=video", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("transcode=video on a non-video file: got %d, want 400", w.Code)
	}
}

// TestDownloadTranscodeArgsCapOnlyAReencode: the bitrate ceiling (TC-0246) goes
// on a re-encoded picture whose source bitrate is known, and nowhere else.
func TestDownloadTranscodeArgsCapOnlyAReencode(t *testing.T) {
	str := func(s string) *string { return &s }
	bitrate, width, height := int64(2_000_000), 1280, 720
	for _, tc := range []struct {
		name    string
		codec   string
		bitrate *int64
		want    string // -maxrate:v value, "" = none
	}{
		{"re-encode", "hevc", &bitrate, "3000000"},
		{"re-encode, bitrate unknown", "hevc", nil, ""},
		{"picture copied", "h264", &bitrate, ""},
	} {
		rec := &search.Result{VideoCodec: str(tc.codec), AudioCodec: str("ac3"),
			Bitrate: tc.bitrate, Width: &width, Height: &height}
		args := downloadTranscodeArgs(hls.Options{Plan: hls.PlanFor(tc.codec, "ac3")}, rec)
		got := ""
		if i := slices.Index(args, "-maxrate:v"); i >= 0 {
			got = args[i+1]
		}
		if got != tc.want {
			t.Errorf("%s: -maxrate:v = %q, want %q (args %v)", tc.name, got, tc.want, args)
		}
	}
}

// TestDownloadTranscodeReencodesTenBitH264: an H.264 file is normally copied,
// but a High 10 one copied is still unplayable where 8-bit is all that decodes,
// so the download re-encodes it, as the live fallback does.
func TestDownloadTranscodeReencodesTenBitH264(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	defer srv.fallbacks.Close()
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "download/high10.mkv", vcodec: "libx264", acodec: "aac",
		indexVideo: "h264", indexAudio: "aac", seconds: 2, pixFmt: "yuv420p10le",
	})

	w := adminReq(t, h, "GET", "/api/files/"+id+"/stream?transcode=video", "")
	if w.Code != http.StatusOK {
		t.Fatalf("transcoded download: %d %s", w.Code, w.Body)
	}
	out := filepath.Join(t.TempDir(), "out.mp4")
	if err := os.WriteFile(out, w.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	tech, err := mediainfo.Probe(out)
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoCodec != "h264" || tech.VideoFormat.PixFmt != "yuv420p" {
		t.Errorf("got %s %s, want h264 yuv420p", tech.VideoCodec, tech.VideoFormat.PixFmt)
	}
}
