package ffmpegcompat

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// The keyframe index, chapter writing and subtitle editing all read or rewrite
// a file's container, so they depend on how this ffmpeg's muxers and demuxers
// behave: where a keyframe lands, what a remux keeps, how a text track is
// written. Each is driven through the real server.

// editSource makes a 10 s video with audio, keyframes forced at known times, in
// the given container and codec.
func editSource(dir, name string, extra ...string) error {
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "smptebars=size=256x144:rate=25:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=10",
		"-force_key_frames", "0,1.52,3.0,3.2,6.0,9.52", "-pix_fmt", "yuv420p"}
	args = append(args, extra...)
	args = append(args, "-shortest", filepath.Join(dir, name))
	if o, err := ffmpeg(args...); err != nil {
		return fmt.Errorf("%v: %s", err, o)
	}
	return nil
}

var editWant = []float64{0, 1.52, 3.0, 3.2, 6.0, 9.52}

// editSources are the containers and codecs the cutter indexes.
var editSources = []struct {
	name string
	args []string
}{
	{"h264.mp4", []string{"-c:v", "libx264", "-c:a", "aac"}},
	{"hevc.mp4", []string{"-c:v", "libx265", "-tag:v", "hvc1", "-c:a", "aac"}},
	{"h264.mkv", []string{"-c:v", "libx264", "-c:a", "aac"}},
	{"h264.mov", []string{"-c:v", "libx264", "-c:a", "aac"}},
	{"h264-bframes.mp4", []string{"-c:v", "libx264", "-bf", "3", "-c:a", "aac"}},
	{"mpeg4.avi", []string{"-c:v", "mpeg4", "-g", "250", "-c:a", "mp3"}},
}

func TestKeyframeIndex(t *testing.T) {
	requireFFmpeg(t)
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, s := range editSources {
			if err := editSource(dir, s.name, s.args...); err != nil {
				t.Logf("%s not made: %v", s.name, err)
			}
		}
	})
	for _, s := range editSources {
		s := s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			if _, ok := api.idsByPath[s.name]; !ok {
				t.Skip("not made here")
			}
			id := api.id(s.name)
			get := func(q string) []float64 {
				// 202 means the index is being built: ask again, as the clients do.
				code, _, body := api.get("/api/files/" + id + "/keyframes" + q)
				for i := 0; code == 202 && i < 300; i++ {
					time.Sleep(100 * time.Millisecond)
					code, _, body = api.get("/api/files/" + id + "/keyframes" + q)
				}
				if code != 200 {
					t.Fatalf("keyframes%s: status %d: %s", q, code, body)
				}
				var r struct{ Times []float64 }
				if err := json.Unmarshal(body, &r); err != nil {
					t.Fatal(err)
				}
				return r.Times
			}
			rec := map[string]any{"kind": "keyframes", "source": s.name}
			all := get("")
			rec["count"] = len(all)
			// The index lists the keyframes the encoder was told to make. An encoder
			// may add more (MPEG-4's own GOP), never fewer, and each forced one must be there.
			for _, w := range editWant {
				if s.name == "hevc.mp4" && w == 3.2 {
					continue // x265's min-keyint (a tenth of the GOP) turns a forced keyframe 5 frames after another into a plain one
				}
				found := false
				for _, g := range all {
					if math.Abs(g-w) < 0.05 {
						found = true
					}
				}
				if !found {
					t.Errorf("no keyframe near %.2f in %v", w, all)
				}
			}
			for i := 1; i < len(all); i++ {
				if all[i] <= all[i-1] {
					t.Errorf("keyframes are not increasing: %v", all)
					break
				}
			}
			// A window is the keyframes inside it plus the one just before it: the
			// cutter wants the keyframe that brackets its in-point (see keyframes.Window).
			win := get("?from=2&to=7")
			var want []float64
			before := -1
			for i, g := range all {
				if g < 2-0.05 {
					before = i
				}
			}
			if before >= 0 {
				want = append(want, all[before])
			}
			for _, g := range all {
				if g >= 2-0.05 && g <= 7+0.05 {
					want = append(want, g)
				}
			}
			rec["window_matches"] = len(win) == len(want)
			if len(win) != len(want) {
				t.Errorf("window 2..7 gave %v, the full index restricted to it is %v", win, want)
			}
			// The second answer, from the server's cache, is the first.
			if again := get(""); !reflect.DeepEqual(again, all) {
				t.Errorf("a cached index differs: %v vs %v", again, all)
			}
			rec["forced_found"] = !t.Failed()
			record("keyframes "+s.name, rec)
		})
	}
}

// chaptersOf reads a file's chapters with ffprobe: start, end (ms) and title.
type chapterRead struct {
	Start, End int64
	Title      string
}

func chaptersOf(path string) ([]chapterRead, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_chapters", "-of", "json", path).Output()
	if err != nil {
		return nil, err
	}
	var j struct {
		Chapters []struct {
			Start     int64  `json:"start"`
			End       int64  `json:"end"`
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
			Tags      map[string]string
		}
	}
	if err := json.Unmarshal(out, &j); err != nil {
		return nil, err
	}
	var res []chapterRead
	for _, c := range j.Chapters {
		var s, e float64
		fmt.Sscanf(c.StartTime, "%f", &s)
		fmt.Sscanf(c.EndTime, "%f", &e)
		res = append(res, chapterRead{int64(math.Round(s * 1000)), int64(math.Round(e * 1000)), c.Tags["title"]})
	}
	return res, nil
}

func TestChapterWrite(t *testing.T) {
	requireFFmpeg(t)
	names := []string{"h264.mp4", "hevc.mp4", "h264.mov", "h264-bframes.mp4"}
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, s := range editSources {
			for _, n := range names {
				if s.name == n {
					if err := editSource(dir, s.name, s.args...); err != nil {
						t.Logf("%s not made: %v", s.name, err)
					}
				}
			}
		}
	})
	list := []map[string]any{
		{"start": 0.0, "title": "Opening"},
		{"start": 2.5, "title": `a=b; #c \ d`},
		{"start": 5.0, "title": "Ünïcödé — 日本語"},
		{"start": 7.25, "title": ""},
	}
	for _, n := range names {
		n := n
		t.Run(n, func(t *testing.T) {
			if _, ok := api.idsByPath[n]; !ok {
				t.Skip("not made here")
			}
			id := api.id(n)
			path := filepath.Join(api.lib.Path, n)
			before, err := frameHashes(path, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			countsBefore, _ := streamCounts(path)
			rec := map[string]any{"kind": "chapters", "source": n}

			code, body := api.send("PUT", "/api/files/"+id+"/chapters", map[string]any{"chapters": list})
			if code != 200 {
				record("chapters "+n, rec)
				t.Fatalf("PUT chapters: status %d: %s", code, body)
			}
			got, err := chaptersOf(path)
			if err != nil {
				t.Fatal(err)
			}
			rec["chapters_written"] = len(got)
			if len(got) != len(list) {
				t.Fatalf("file has %d chapters, want %d: %+v", len(got), len(list), got)
			}
			for i, c := range got {
				want := int64(math.Round(list[i]["start"].(float64) * 1000))
				if c.Start != want {
					t.Errorf("chapter %d starts at %d ms, want %d", i, c.Start, want)
				}
				if title := list[i]["title"].(string); title != "" && c.Title != title {
					t.Errorf("chapter %d title %q, want %q", i, c.Title, title)
				}
				if i+1 < len(got) && c.End != got[i+1].Start {
					t.Errorf("chapter %d ends at %d, the next starts at %d", i, c.End, got[i+1].Start)
				}
			}
			if last := got[len(got)-1]; math.Abs(float64(last.End)/1000-duration(path)) > 0.1 {
				t.Errorf("the last chapter ends at %d ms, the file is %.2f s", last.End, duration(path))
			}
			// The picture, the audio and the other streams are as they were.
			after, err := frameHashes(path, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			rec["frames_unchanged"] = reflect.DeepEqual(before, after)
			if !reflect.DeepEqual(before, after) {
				t.Errorf("the chapter write changed the picture (%d frames before, %d after)", len(before), len(after))
			}
			if w, _ := decodeWarnings(path); w != "" {
				t.Errorf("decode warnings after a chapter write: %s", w)
			}
			countsAfter, _ := streamCounts(path)
			// The only new stream is the chapter track, and only when there are chapters.
			if countsAfter["video"] != countsBefore["video"] || countsAfter["audio"] != countsBefore["audio"] || countsAfter["data"] > 1 {
				t.Errorf("streams changed: %v -> %v", countsBefore, countsAfter)
			}
			// The index says what the file says.
			if f := api.record(n); f.Video == nil || len(f.Video.Chapters) != len(list) || f.Video.Chapters[1].Title != list[1]["title"] {
				t.Errorf("the index disagrees with the file: %+v", f.Video)
			}

			// Replacing them replaces; an empty list clears.
			if code, body := api.send("PUT", "/api/files/"+id+"/chapters", map[string]any{"chapters": list[:2]}); code != 200 {
				t.Fatalf("second PUT: %d %s", code, body)
			}
			if got, _ := chaptersOf(path); len(got) != 2 {
				t.Errorf("a second write left %d chapters, want 2 (the old track must not stay beside the new)", len(got))
			}
			if code, body := api.send("PUT", "/api/files/"+id+"/chapters", map[string]any{"chapters": []any{}}); code != 200 {
				t.Fatalf("clearing: %d %s", code, body)
			}
			if got, _ := chaptersOf(path); len(got) != 0 {
				t.Errorf("clearing left %d chapters", len(got))
			}
			if final, _ := frameHashes(path, 0, 0); !reflect.DeepEqual(before, final) {
				t.Errorf("three chapter writes changed the picture")
			}
			record("chapters "+n, rec)
		})
	}
}

// A chapter edit refuses what it would damage or cannot write, and leaves the
// file as it was.
func TestChapterRefusals(t *testing.T) {
	requireFFmpeg(t)
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, s := range editSources {
			if s.name == "h264.mkv" || s.name == "h264.mp4" {
				editSource(dir, s.name, s.args...)
			}
		}
	})
	for _, c := range []struct {
		name string
		file string
		body any
		want int
	}{
		{"mkv is refused", "h264.mkv", map[string]any{"chapters": []map[string]any{{"start": 1.0, "title": "x"}}}, 422},
		{"start past the end", "h264.mp4", map[string]any{"chapters": []map[string]any{{"start": 99.0, "title": "x"}}}, 400},
		{"negative start", "h264.mp4", map[string]any{"chapters": []map[string]any{{"start": -1.0}}}, 400},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			if _, ok := api.idsByPath[c.file]; !ok {
				t.Skip("not made here")
			}
			path := filepath.Join(api.lib.Path, c.file)
			before, _ := os.ReadFile(path)
			code, body := api.send("PUT", "/api/files/"+api.id(c.file)+"/chapters", c.body)
			record("chapter-refusal "+c.name, map[string]any{"kind": "chapter-refusal", "status": code})
			if code != c.want {
				t.Errorf("status %d, want %d: %s", code, c.want, body)
			}
			if after, _ := os.ReadFile(path); string(before) != string(after) {
				t.Errorf("a refused edit changed the file")
			}
		})
	}
}

// A chapter write remuxes the file, and ffmpeg's mov muxer drops the star
// rating atom and (in .mov) an attached cover. The server puts the rating back
// (the .mov refusal is a guard for files that arrive with a cover; ffmpeg
// cannot make one here to test it).
func TestChapterKeepsRatingAndCover(t *testing.T) {
	requireFFmpeg(t)
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
	api := newAPI(t, config.Library{}, func(dir string) {
		editSource(dir, "rated.mp4", "-c:v", "libx264", "-c:a", "aac")
		editSource(dir, "covered.mp4", "-c:v", "libx264", "-c:a", "aac")
		for _, n := range []string{"rated.mp4"} {
			if out, err := exec.Command("kid3-cli", "-c", "set rating 80", filepath.Join(dir, n)).CombinedOutput(); err != nil {
				t.Logf("kid3 rating: %v %s", err, out)
			}
		}
		// A cover on the mp4 and the mov.
		png := filepath.Join(dir, ".cover.png")
		ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", "smptebars=size=200x200:rate=1:duration=1", "-frames:v", "1", png)
		for _, n := range []string{"covered.mp4"} {
			p := filepath.Join(dir, n)
			tmp := p + ".tmp.mp4"
			if out, err := ffmpeg("-v", "error", "-y", "-i", p, "-i", png, "-map", "0", "-map", "1", "-c", "copy", "-disposition:v:1", "attached_pic", tmp); err == nil {
				os.Rename(tmp, p)
			} else {
				t.Logf("cover on %s: %s", n, out)
			}
		}
		os.Remove(png)
	})
	chapters := map[string]any{"chapters": []map[string]any{{"start": 0.0, "title": "One"}, {"start": 5.0, "title": "Two"}}}

	t.Run("rating", func(t *testing.T) {
		id := api.id("rated.mp4")
		if err := scanRefresh(api, id); err != nil {
			t.Fatal(err)
		}
		before := api.record("rated.mp4").Rating
		if before == nil {
			t.Skip("the rating could not be written here")
		}
		if code, body := api.send("PUT", "/api/files/"+id+"/chapters", chapters); code != 200 {
			t.Fatalf("PUT: %d %s", code, body)
		}
		if err := scanRefresh(api, id); err != nil {
			t.Fatal(err)
		}
		after := api.record("rated.mp4").Rating
		record("chapters rating", map[string]any{"kind": "chapters-rating", "kept": after != nil && *after == *before})
		if after == nil || *after != *before {
			t.Errorf("the rating was %v before a chapter write and %v after", before, after)
		}
	})
	t.Run("cover in mp4", func(t *testing.T) {
		path := filepath.Join(api.lib.Path, "covered.mp4")
		if streams, _ := streamCounts(path); streams["video"] < 2 {
			t.Skip("cover not made here")
		}
		if code, body := api.send("PUT", "/api/files/"+api.id("covered.mp4")+"/chapters", chapters); code != 200 {
			t.Fatalf("PUT: %d %s", code, body)
		}
		streams, _ := streamCounts(path)
		record("chapters cover mp4", map[string]any{"kind": "chapters-cover", "video_streams": streams["video"]})
		if streams["video"] != 2 {
			t.Errorf("the cover was lost: %v", streams)
		}
	})
}

// scanRefresh re-reads one file's metadata into the index, as the server does
// after it writes.
func scanRefresh(a *api, id string) error {
	_, _, err := scan.RefreshFile(contextBG(), a.store, a.lib, id)
	return err
}
