package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// requireFFmpeg skips a test that needs a real ffmpeg/ffprobe on PATH,
// mirroring internal/chapterwrite's own tests — this package has no other
// test that shells out to either, so the helper lives here rather than
// being shared.
func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
}

// synthAudio writes a synthetic sine-wave audio file at path, encoded with
// codec at bitrate — the CLAUDE.md-documented way to get real, licensable
// test media without a fixture binary in the repo.
func synthAudio(t *testing.T, path, codec, bitrate string, seconds int) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+strconv.Itoa(seconds),
		"-c:a", codec, "-b:a", bitrate, path).CombinedOutput(); err != nil {
		t.Fatalf("synthesizing %s: %v: %s", path, err, out)
	}
}

// assertWellFormedFragments walks a fragmented MP4's top-level boxes and
// fails on the shape a pipe produced before -frag_duration: one moof whose
// size field is 0 ("to end of file"), which ffprobe's bitrate read tolerates
// but no player does. A 5 s file at 1 s fragments has several moofs.
func assertWellFormedFragments(t *testing.T, b []byte) {
	t.Helper()
	moofs := 0
	for i := 0; i+8 <= len(b); {
		size := int(binary.BigEndian.Uint32(b[i : i+4]))
		kind := string(b[i+4 : i+8])
		if size < 8 {
			t.Fatalf("top-level %q box at offset %d has size %d: not a well-formed fragmented MP4", kind, i, size)
		}
		if kind == "moof" {
			moofs++
		}
		i += size
	}
	if moofs < 2 {
		t.Errorf("capped stream has %d moof fragments, want several (one fragment is the size-0 pipe failure)", moofs)
	}
}

// probeAudio reports a media file's audio stream bitrate (bits/second) via
// ffprobe, for asserting on the actual encoded output rather than trusting
// what the server meant to produce.
func probeAudio(t *testing.T, path string) int64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-of", "json",
		"-show_entries", "stream=codec_type,bit_rate", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			BitRate   string `json:"bit_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatalf("decoding ffprobe output for %s: %v (%s)", path, err, out)
	}
	for _, s := range probe.Streams {
		if s.CodecType != "audio" || s.BitRate == "" {
			continue
		}
		bps, err := strconv.ParseInt(s.BitRate, 10, 64)
		if err == nil {
			return bps
		}
	}
	return 0
}

// listFiles returns every regular file under root, relative to root, for a
// before/after comparison that proves a capped stream never materializes
// anything on disk.
func listFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out = append(out, rel)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestStreamCapsAudioWithoutMaterializingAFile is stage 5's own
// verification: a source over a collection's cap is transcoded straight
// into the response with nothing written to the library, and a source
// already at or under the cap is served as the original bytes (no ffmpeg
// pass at all).
func TestStreamCapsAudioWithoutMaterializingAFile(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	ctx := context.Background()

	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	songsDir := filepath.Join(lib.Path, "songs")
	if err := os.MkdirAll(songsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hiPath := filepath.Join(songsDir, "hi.mp3")
	loPath := filepath.Join(songsDir, "lo.m4a")
	synthAudio(t, hiPath, "libmp3lame", "256k", 5)
	synthAudio(t, loPath, "aac", "96k", 5)
	hiInfo, err := os.Stat(hiPath)
	if err != nil {
		t.Fatal(err)
	}
	loInfo, err := os.Stat(loPath)
	if err != nil {
		t.Fatal(err)
	}

	hi := db.File{ID: db.NewID(), Library: "clips", Path: "songs/hi.mp3", Type: "audio",
		Size: hiInfo.Size(), Mtime: 1, LastSeen: 1, Title: "Hi",
		Audio: &db.AudioMeta{Bitrate: 256_000, Duration: 5}}
	lo := db.File{ID: db.NewID(), Library: "clips", Path: "songs/lo.m4a", Type: "audio",
		Size: loInfo.Size(), Mtime: 1, LastSeen: 1, Title: "Lo",
		Audio: &db.AudioMeta{Bitrate: 96_000, Duration: 5}}
	if err := srv.store.PutFile(ctx, hi); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.PutFile(ctx, lo); err != nil {
		t.Fatal(err)
	}

	before := listFiles(t, lib.Path)

	// Over the cap: transcoded straight into the response.
	start := time.Now()
	w := adminReq(t, h, "GET", "/api/files/"+hi.ID+"/stream?max_bitrate=128k&download=1", "")
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("capped stream: %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "audio/mp4" {
		t.Errorf("Content-Type = %q, want audio/mp4", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !bytes.Contains([]byte(cd), []byte(".m4a")) {
		t.Errorf("Content-Disposition = %q, want a .m4a filename", cd)
	}
	body := w.Body.Bytes()
	if len(body) == 0 {
		t.Fatal("capped stream returned an empty body")
	}

	// Nothing was written to the library while producing that response.
	after := listFiles(t, lib.Path)
	if len(after) != len(before) {
		t.Errorf("library directory changed serving a capped stream: before %v, after %v", before, after)
	}

	// The response is a real, playable, downsized file — verified against
	// the actual ffmpeg output, not just its byte count.
	outPath := filepath.Join(t.TempDir(), "capped.m4a")
	if err := os.WriteFile(outPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	assertWellFormedFragments(t, body)
	gotBps := probeAudio(t, outPath)
	if gotBps <= 0 {
		t.Fatal("could not read a bitrate back from the capped response")
	}
	if gotBps >= 256_000 {
		t.Errorf("capped stream bitrate = %d bps, want well under the 256k source", gotBps)
	}
	// ffmpeg's -b:a is an average target, not an exact byte count — allow
	// generous headroom above 128k rather than pin an exact figure.
	if gotBps > 160_000 {
		t.Errorf("capped stream bitrate = %d bps, want close to the 128k cap", gotBps)
	}
	t.Logf("observed: 5s @256k mp3 source -> capped 128k stream produced in %s (encoded ~%d bps)", elapsed, gotBps)

	// At or under the cap: served as the original bytes, unchanged.
	w2 := adminReq(t, h, "GET", "/api/files/"+lo.ID+"/stream?max_bitrate=128k", "")
	if w2.Code != http.StatusOK {
		t.Fatalf("uncapped stream: %d %s", w2.Code, w2.Body)
	}
	original, err := os.ReadFile(loPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(w2.Body.Bytes(), original) {
		t.Error("a source already under the cap was not served as the original bytes")
	}
}
