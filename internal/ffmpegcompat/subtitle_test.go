package ffmpegcompat

import (
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
)

// Subtitle tracks are text streams ffmpeg reads and writes: mov_text in MP4,
// SRT in Matroska, and picture formats it can decode but not turn into text.
// These go through the real server's read, edit and delete endpoints.

const sampleSRT = `1
00:00:00,500 --> 00:00:02,000
First line

2
00:00:02,500 --> 00:00:04,250
Two lines
second one

3
00:00:05,000 --> 00:00:07,500
Ünïcödé — 日本語, "quoted" and <b>tagged</b>

`

func writeSRT(dir, name, body string) string {
	p := filepath.Join(dir, name)
	os.WriteFile(p, []byte(body), 0o644)
	return p
}

// subSource makes a 10 s video with audio and the given subtitle files as
// tracks (language, srt path), in the container the name implies.
func subSource(dir, name, codec string, subs ...[2]string) error {
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "smptebars=size=256x144:rate=25:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=10"}
	for _, s := range subs {
		args = append(args, "-i", s[1])
	}
	args = append(args, "-map", "0:v", "-map", "1:a")
	for i := range subs {
		args = append(args, "-map", fmt.Sprintf("%d:s", i+2))
	}
	args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", codec)
	for i, s := range subs {
		args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "language="+s[0])
	}
	args = append(args, "-t", "10", filepath.Join(dir, name))
	if o, err := ffmpeg(args...); err != nil {
		return fmt.Errorf("%v: %s", err, o)
	}
	return nil
}

type cueOut struct {
	Start, End time.Duration
	Text       string
}

// cuesOf reads a track back through the server as SRT.
func (a *api) cuesOf(id string, track int) ([]subwrite.Cue, int) {
	a.t.Helper()
	code, _, body := a.get(fmt.Sprintf("/api/files/%s/subtitles?track=%d&format=srt", id, track))
	if code != 200 {
		return nil, code
	}
	return subwrite.ParseSRT(string(body)), code
}

func sameCues(got, want []subwrite.Cue) string {
	if len(got) != len(want) {
		return fmt.Sprintf("%d cues, want %d", len(got), len(want))
	}
	for i := range got {
		if d := got[i].Start - want[i].Start; d > 15*time.Millisecond || d < -15*time.Millisecond {
			return fmt.Sprintf("cue %d starts at %v, want %v", i, got[i].Start, want[i].Start)
		}
		if d := got[i].End - want[i].End; d > 15*time.Millisecond || d < -15*time.Millisecond {
			return fmt.Sprintf("cue %d ends at %v, want %v", i, got[i].End, want[i].End)
		}
		if got[i].Text != want[i].Text {
			return fmt.Sprintf("cue %d text %q, want %q", i, got[i].Text, want[i].Text)
		}
	}
	return ""
}

const frenchSRT = "1\n00:00:01,000 --> 00:00:03,000\nBonjour\n\n2\n00:00:04,000 --> 00:00:06,000\nAu revoir\n\n"

func TestSubtitleRead(t *testing.T) {
	requireFFmpeg(t)
	want := subwrite.ParseSRT(sampleSRT)
	api := newAPI(t, config.Library{}, func(dir string) {
		en := writeSRT(dir, ".en.srt", sampleSRT)
		fr := writeSRT(dir, ".fr.srt", frenchSRT)
		for _, f := range []struct{ name, codec string }{{"a.mp4", "mov_text"}, {"a.mkv", "srt"}, {"a.mov", "mov_text"}} {
			if err := subSource(dir, f.name, f.codec, [2]string{"eng", en}, [2]string{"fra", fr}); err != nil {
				t.Logf("%s not made: %v", f.name, err)
			}
		}
	})
	for _, n := range []string{"a.mp4", "a.mkv", "a.mov"} {
		n := n
		t.Run(n, func(t *testing.T) {
			if _, ok := api.idsByPath[n]; !ok {
				t.Skip("not made here")
			}
			id := api.id(n)
			rec := map[string]any{"kind": "subtitle-read", "source": n}
			f := api.record(n)
			if f.Video == nil || len(f.Video.Subtitles) != 2 {
				t.Fatalf("the index has %+v, want two tracks", f.Video)
			}
			for i, lang := range []string{"eng", "fra"} {
				if f.Video.Subtitles[i].Language != lang {
					t.Errorf("track %d language %q, want %q", i, f.Video.Subtitles[i].Language, lang)
				}
				if f.Video.Subtitles[i].Bitmap {
					t.Errorf("track %d is flagged as bitmap", i)
				}
			}
			got, code := api.cuesOf(id, 0)
			if code != 200 {
				t.Fatalf("srt: status %d", code)
			}
			if msg := sameCues(got, want); msg != "" {
				_, _, raw := api.get("/api/files/" + id + "/subtitles?track=0&format=srt")
				t.Errorf("track 0 as SRT: %s\n%s", msg, raw)
			}
			rec["track0_ok"] = sameCues(got, want) == ""
			if fr, _ := api.cuesOf(id, 1); len(fr) != 2 || fr[0].Text != "Bonjour" {
				t.Errorf("track 1 as SRT: %+v", fr)
			}
			code, ct, body := api.get("/api/files/" + id + "/subtitles?track=0&format=vtt")
			rec["vtt_ok"] = code == 200 && strings.HasPrefix(string(body), "WEBVTT") && strings.Contains(string(body), "00:00.500 --> 00:02.000")
			if !(code == 200 && strings.HasPrefix(string(body), "WEBVTT")) {
				t.Errorf("vtt: status %d, type %q, body %.60q", code, ct, body)
			} else if !strings.Contains(string(body), "00:00.500 --> 00:02.000") {
				t.Errorf("vtt timing: %.200q", body)
			}
			if code, _, _ := api.get("/api/files/" + id + "/subtitles?track=5&format=srt"); code < 400 || code >= 500 {
				t.Errorf("a track that does not exist gave status %d", code)
			}
			record("subtitle-read "+n, rec)
		})
	}
}

func TestSubtitleEdit(t *testing.T) {
	requireFFmpeg(t)
	if !subwrite.Available() {
		t.Skip("subtitle writing unavailable")
	}
	api := newAPI(t, config.Library{}, func(dir string) {
		en := writeSRT(dir, ".en.srt", sampleSRT)
		fr := writeSRT(dir, ".fr.srt", frenchSRT)
		if err := subSource(dir, "edit.mp4", "mov_text", [2]string{"eng", en}, [2]string{"fra", fr}); err != nil {
			t.Logf("not made: %v", err)
		}
		subSource(dir, "edit.mkv", "srt", [2]string{"eng", en})
		subSource(dir, "delete.mp4", "mov_text", [2]string{"eng", en}, [2]string{"fra", fr})
	})
	if _, ok := api.idsByPath["edit.mp4"]; !ok {
		t.Skip("not made here")
	}
	id := api.id("edit.mp4")
	path := filepath.Join(api.lib.Path, "edit.mp4")
	picture, _ := frameHashes(path, 0, 0)
	audioHash := func() string {
		out, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pts,size", "-of", "csv=p=0", path).Output()
		return fmt.Sprintf("%x", sha256.Sum256(out))
	}
	audioBefore := audioHash()
	english, _ := api.cuesOf(id, 0)
	edited := []map[string]any{
		{"start": 1.0, "end": 2.5, "text": "Edited one"},
		{"start": 3.0, "end": 4.0, "text": "Two\nlines --> arrow"},
		{"start": 6.25, "end": 6.2, "text": "Reversed span"}, // ends before it starts
		{"start": 8.0, "end": 9.0, "text": "Ünïcödé 日本語"},
	}
	rec := map[string]any{"kind": "subtitle-edit"}

	// A track this server did not write is not replaced without the confirm.
	if code, body := api.send("PUT", "/api/files/"+id+"/subtitles", map[string]any{"track": 1, "cues": edited}); code != 409 {
		t.Errorf("editing a foreign track without the confirm: status %d, want 409: %s", code, body)
	}
	if after, _ := os.ReadFile(path); len(after) == 0 {
		t.Fatal("the file is gone")
	}
	if got, _ := api.cuesOf(id, 1); len(got) != 2 {
		t.Errorf("a refused edit changed track 1: %+v", got)
	}

	code, body := api.send("PUT", "/api/files/"+id+"/subtitles", map[string]any{"track": 1, "cues": edited, "replace_foreign": true})
	if code != 200 {
		record("subtitle-edit", rec)
		t.Fatalf("PUT track 1: status %d: %s", code, body)
	}
	got, _ := api.cuesOf(id, 1)
	rec["cues_written"] = len(got)
	if len(got) != 4 {
		t.Fatalf("track 1 has %d cues after the edit, want 4: %+v", len(got), got)
	}
	if got[0].Text != "Edited one" || got[1].Text != "Two\nlines --> arrow" && got[1].Text != "Two\nlines ‒> arrow" && !strings.HasPrefix(got[1].Text, "Two\nlines") || got[3].Text != "Ünïcödé 日本語" {
		t.Errorf("edited text did not round-trip: %+v", got)
	}
	if got[2].End <= got[2].Start {
		t.Errorf("a cue that ended before it began still does: %v..%v", got[2].Start, got[2].End)
	}
	if d := math.Abs((got[0].Start - time.Second).Seconds()); d > 0.02 {
		t.Errorf("cue 0 starts at %v, want 1s", got[0].Start)
	}
	// The other track, the picture and the audio are as they were.
	if now, _ := api.cuesOf(id, 0); sameCues(now, english) != "" {
		t.Errorf("editing track 1 changed track 0: %s", sameCues(now, english))
	}
	if now, _ := frameHashes(path, 0, 0); !reflect.DeepEqual(now, picture) {
		t.Errorf("the picture changed (%d frames before, %d after)", len(picture), len(now))
	}
	if audioHash() != audioBefore {
		t.Errorf("the audio changed: %s -> %s", audioBefore, audioHash())
	}
	if w, _ := decodeWarnings(path); w != "" {
		t.Errorf("decode warnings: %s", w)
	}
	// The language is kept, and the track is still not ours.
	f := api.record("edit.mp4")
	if f.Video == nil || len(f.Video.Subtitles) != 2 {
		t.Fatalf("index: %+v", f.Video)
	}
	if f.Video.Subtitles[1].Language != "fra" {
		t.Errorf("language %q after an edit, want fra", f.Video.Subtitles[1].Language)
	}
	if f.Video.Subtitles[1].Ours {
		t.Errorf("an edited foreign track is now marked as written by this server")
	}
	rec["language_kept"] = f.Video.Subtitles[1].Language == "fra"
	record("subtitle-edit", rec)

	t.Run("delete", func(t *testing.T) {
		did := api.id("delete.mp4")
		dp := filepath.Join(api.lib.Path, "delete.mp4")
		pic, _ := frameHashes(dp, 0, 0)
		if code, body := api.send("DELETE", "/api/files/"+did+"/subtitles?track=0", nil); code != 200 && code != 204 {
			t.Fatalf("DELETE: status %d: %s", code, body)
		}
		left := api.record("delete.mp4")
		record("subtitle-delete", map[string]any{"kind": "subtitle-delete", "tracks_left": len(left.Video.Subtitles)})
		if len(left.Video.Subtitles) != 1 || left.Video.Subtitles[0].Language != "fra" {
			t.Errorf("tracks after deleting track 0: %+v", left.Video.Subtitles)
		}
		if got, _ := api.cuesOf(did, 0); len(got) != 2 || got[0].Text != "Bonjour" {
			t.Errorf("the remaining track reads %+v", got)
		}
		if now, _ := frameHashes(dp, 0, 0); !reflect.DeepEqual(now, pic) {
			t.Errorf("the picture changed")
		}
	})

	t.Run("matroska is refused", func(t *testing.T) {
		if _, ok := api.idsByPath["edit.mkv"]; !ok {
			t.Skip("not made here")
		}
		p := filepath.Join(api.lib.Path, "edit.mkv")
		before, _ := os.ReadFile(p)
		code, body := api.send("PUT", "/api/files/"+api.id("edit.mkv")+"/subtitles", map[string]any{"track": 0, "cues": edited, "replace_foreign": true})
		record("subtitle-edit-mkv", map[string]any{"kind": "subtitle-edit-mkv", "status": code})
		if code < 400 || code >= 500 {
			t.Errorf("status %d, want a refusal: %s", code, body)
		}
		if after, _ := os.ReadFile(p); string(before) != string(after) {
			t.Errorf("a refused edit changed the file")
		}
	})
}

// The transcript this server writes (speech to text) is a mov_text track it
// marks as its own, so a later transcription replaces it and never a user's.
func TestSubtitleWriteOurs(t *testing.T) {
	requireFFmpeg(t)
	if !subwrite.Available() {
		t.Skip("subtitle writing unavailable")
	}
	api := newAPI(t, config.Library{}, func(dir string) {
		if err := subSource(dir, "t.mp4", "mov_text", [2]string{"eng", writeSRT(dir, ".en.srt", sampleSRT)}); err != nil {
			t.Logf("%v", err)
		}
		editSource(dir, "plain.mp4", "-c:v", "libx264", "-c:a", "aac")
	})
	// A file with a foreign track is not overwritten by a transcript.
	path := filepath.Join(api.lib.Path, "t.mp4")
	cues := []subwrite.Cue{{Start: time.Second, End: 2 * time.Second, Text: "Spoken"}}
	err := subwrite.Write(contextBG(), path, cues, subwrite.Options{Language: "en"})
	record("subtitle-write-foreign", map[string]any{"kind": "subtitle-write-foreign", "refused": err != nil})
	if err == nil {
		t.Errorf("a transcript was written over a foreign subtitle track")
	}
	// A file with none gets one, marked ours, and a second write replaces it.
	plain := filepath.Join(api.lib.Path, "plain.mp4")
	pic, _ := frameHashes(plain, 0, 0)
	for i, text := range []string{"Spoken", "Spoken again"} {
		if err := subwrite.Write(contextBG(), plain, []subwrite.Cue{{Start: time.Second, End: 2 * time.Second, Text: text}}, subwrite.Options{Language: "en"}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if err := scanRefresh(api, api.id("plain.mp4")); err != nil {
		t.Fatal(err)
	}
	f := api.record("plain.mp4")
	ours := f.Video != nil && len(f.Video.Subtitles) == 1 && f.Video.Subtitles[0].Ours
	record("subtitle-write-ours", map[string]any{"kind": "subtitle-write-ours", "ours_one_track": ours})
	if !ours {
		t.Errorf("index: %+v, want one track written by this server", f.Video)
	}
	if got, _ := api.cuesOf(api.id("plain.mp4"), 0); len(got) != 1 || got[0].Text != "Spoken again" {
		t.Errorf("the transcript reads %+v after a rewrite", got)
	}
	if now, _ := frameHashes(plain, 0, 0); !reflect.DeepEqual(now, pic) {
		t.Errorf("the picture changed")
	}
}
