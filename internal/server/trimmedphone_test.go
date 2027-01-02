package server

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/waveform"
)

// hideFirstAudio renames the first audio track's sample entry, so that ffprobe
// names no codec for it and ffmpeg cannot decode it: what an iPhone's spatial
// audio looks like.
func hideFirstAudio(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	moov := bytes.LastIndex(b, []byte("moov"))
	for _, tag := range []string{"mp4a", "esds"} {
		i := bytes.Index(b[moov:], []byte(tag))
		if moov < 0 || i < 0 {
			t.Fatalf("no %s in %s", tag, path)
		}
		copy(b[moov+i:], "zzzz")
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPhoneVideoTrimmedInPhotos: a recording trimmed in Apple Photos has the
// spatial audio ffmpeg cannot decode as its first audio track, and is often
// portrait. Everything that reads its sound must take the next track, and a
// transcode must not shrink 1080x1920 to fit a landscape box (TC-0259).
func TestPhoneVideoTrimmedInPhotos(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	defer srv.fallbacks.Close()
	lib, err := srv.store.GetLibrary(t.Context(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, "trimmed.mov")
	if out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=1080x1920:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-map", "0:v", "-map", "1:a", "-map", "1:a",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast", "-c:a", "aac", abs).CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize the clip: %v: %s", err, out)
	}
	hideFirstAudio(t, abs)
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		t.Fatal(err)
	}
	if n := mediainfo.FirstDecodableAudio(tech.AudioCodecs); n != 1 {
		t.Fatalf("audio tracks %q: the fixture's first one should be unreadable", tech.AudioCodecs)
	}
	info, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	rec := db.File{ID: db.NewID(), Library: "clips", Path: "trimmed.mov", Type: "video",
		Size: info.Size(), Mtime: 1, LastSeen: 1, Title: "Trimmed",
		Video: &db.VideoMeta{Duration: 1, VideoCodec: "hevc", AudioCodec: "apple_apac"}}
	if err := srv.store.PutFile(t.Context(), rec); err != nil {
		t.Fatal(err)
	}

	for name, url := range map[string]string{
		"live.ts":      "/hls/0.ts",
		"download.mp4": "/stream?transcode=video",
	} {
		t.Run(name, func(t *testing.T) {
			w := adminReq(t, h, "GET", "/api/files/"+rec.ID+url, "")
			if w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			got := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(got, w.Body.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			tech, err := mediainfo.Probe(got)
			if err != nil {
				t.Fatal(err)
			}
			if tech.Width != 1080 || tech.Height != 1920 || strings.Join(tech.AudioCodecs, " ") != "aac" {
				t.Errorf("%dx%d with audio %q, want 1080x1920 with one aac track", tech.Width, tech.Height, tech.AudioCodecs)
			}
		})
	}

	if _, err := waveform.Peaks(t.Context(), abs, 10); err != nil {
		t.Errorf("waveform: %v", err)
	}
}
