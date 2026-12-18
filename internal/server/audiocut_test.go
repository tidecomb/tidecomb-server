package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// audioCutFixture writes a 20 s AAC m4a (tone, title, cover) into the "clips"
// library and indexes it as an audio file, the way cutFixture does for video.
func audioCutFixture(t *testing.T, srv *Server, rel string) (id, abs string) {
	t.Helper()
	codec := map[string][]string{
		".m4a": {"-c:a", "aac"}, ".mp3": {"-c:a", "libmp3lame", "-b:a", "192k"},
		".flac": {"-c:a", "flac"}, ".wav": {"-c:a", "pcm_s16le"},
	}[filepath.Ext(rel)]
	lib, err := srv.store.GetLibrary(context.Background(), "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs = filepath.Join(lib.Path, filepath.FromSlash(rel))
	dir := filepath.Dir(abs)
	cover := filepath.Join(dir, ".fixture-cover.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c=red:s=64x64",
		"-frames:v", "1", cover).CombinedOutput(); err != nil {
		t.Skipf("synthesizing cover: %v: %s", err, out)
	}
	defer os.Remove(cover)
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=20"}
	if filepath.Ext(rel) != ".wav" { // a WAV has nowhere to keep a cover
		args = append(args, "-i", cover, "-map", "0:a", "-map", "1:v", "-c:v", "copy", "-disposition:v", "attached_pic")
	}
	args = append(args, codec...)
	args = append(args, "-metadata", "title=Tone", abs)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("synthesizing audio: %v: %s", err, out)
	}
	rec := db.File{ID: db.NewID(), Library: "clips", Path: rel, Type: "audio",
		Size: 16, Mtime: 1, LastSeen: 1, Title: "Tone",
		Audio: &db.AudioMeta{Duration: 20, AudioCodec: "aac"}}
	if err := srv.store.PutFile(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return rec.ID, abs
}

func probeDuration(t *testing.T, path string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestAudioCutInPlace is "Save cut" for an audio file: no keyframe check, the
// result is the trimmed length, the original is retired to the trash, and the
// job says where the end really landed.
func TestAudioCutInPlace(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs := audioCutFixture(t, srv, "tone.m4a")

	w := send(t, h, "POST", "/api/files/"+id+"/cut", `{"start":3.3,"end":8.85}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("cut: %d %s", w.Code, w.Body)
	}
	job := waitForCut(t, h, id)
	if job.Result == nil || !strings.Contains(job.Result.Notes, "Lossless") {
		t.Errorf("job result should carry the precision note, got %+v", job.Result)
	}
	if d := probeDuration(t, abs); d < 5.55 || d > 5.6 {
		t.Errorf("cut duration = %v, want 5.55 to 5.6", d)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(abs), ".tc-trash", "tone.m4a")); err != nil {
		t.Errorf("original should be retired into .tc-trash: %v", err)
	}
	w = send(t, h, "GET", "/api/files/"+id, "")
	var rec struct {
		Duration float64 `json:"duration"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Duration < 5.55 || rec.Duration > 5.6 {
		t.Errorf("indexed duration = %v, want the trimmed length", rec.Duration)
	}
}

func TestAudioCutSaveAsNew(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id, abs := audioCutFixture(t, srv, "tone.m4a")
	before, _ := os.ReadFile(abs)

	w := send(t, h, "POST", "/api/files/"+id+"/cut", `{"start":1,"end":4,"save_as_new":true}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("cut: %d %s", w.Code, w.Body)
	}
	job := waitForCut(t, h, id)
	if job.Result == nil || job.Result.NewID == "" {
		t.Fatalf("want a new record, got %+v", job.Result)
	}
	after, _ := os.ReadFile(abs)
	if string(before) != string(after) {
		t.Error("the original changed")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(abs), "tone (cut).m4a")); err != nil {
		t.Errorf("the sibling was not written: %v", err)
	}
}

// TestAudioCutRefusals: nothing is started for a request an audio file cannot
// honor, and the reason names it.
func TestAudioCutRefusals(t *testing.T) {
	srv, h, _, _ := newTestServer(t)
	lib, _ := srv.store.GetLibrary(context.Background(), "clips")
	put := func(rel string) string {
		abs := filepath.Join(lib.Path, rel)
		if err := os.WriteFile(abs, []byte("0123456789abcdef"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := db.File{ID: db.NewID(), Library: "clips", Path: rel, Type: "audio", Size: 16, Mtime: 1, LastSeen: 1}
		if err := srv.store.PutFile(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}
	m4a, opus, aac := put("a.m4a"), put("b.opus"), put("c.aac")

	for _, tc := range []struct{ name, id, body, want string }{
		{"smart", m4a, `{"start":1,"end":2,"smart":true,"profile_id":"x"}`, "smart cut is for video"},
		{"profile", m4a, `{"start":1,"end":2,"profile_id":"x"}`, "smart cut is for video"},
		{"opus", opus, `{"start":1,"end":2}`, "Opus, Vorbis"},
		{"unsupported format", aac, `{"start":1,"end":2}`, ".m4a, .mp3, .flac, .wav"},
	} {
		w := send(t, h, "POST", "/api/files/"+tc.id+"/cut", tc.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", tc.name, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: reason %s, want it to contain %q", tc.name, w.Body, tc.want)
		}
	}
}

func TestAudioCutCapabilityAdvertised(t *testing.T) {
	found := false
	for _, c := range capabilities {
		if c == "audio.cut" {
			found = true
		}
	}
	if !found {
		t.Error("audio.cut is not advertised")
	}
}

// TestAudioCutEachFormat is the endpoint end to end for mp3, flac and wav
// (TC-0249 stage 3): the cut length, the title and, for the sample-exact
// formats, the note that says so.
func TestAudioCutEachFormat(t *testing.T) {
	requireFFmpeg(t)
	for _, ext := range []string{".mp3", ".flac", ".wav"} {
		t.Run(ext, func(t *testing.T) {
			srv, h, _, _ := newTestServer(t)
			id, abs := audioCutFixture(t, srv, "tone"+ext)
			w := send(t, h, "POST", "/api/files/"+id+"/cut", `{"start":3.3,"end":8.85}`)
			if w.Code != http.StatusAccepted {
				t.Fatalf("cut: %d %s", w.Code, w.Body)
			}
			job := waitForCut(t, h, id)
			if job.Error != "" {
				t.Fatalf("job failed: %s", job.Error)
			}
			if d := probeDuration(t, abs); d < 5.54 || d > 5.57 {
				t.Errorf("cut duration = %v, want 5.55", d)
			}
			out, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags=title", "-of", "csv=p=0", abs).Output()
			if strings.TrimSpace(string(out)) != "Tone" {
				t.Errorf("title = %q", out)
			}
			if job.Result == nil || !strings.Contains(job.Result.Notes, "Lossless") {
				t.Errorf("no precision note: %+v", job.Result)
			}
		})
	}
}
