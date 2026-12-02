package ffmpegcompat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// The thumbnail shapes (rotation, anamorphic, variable frame rate, interlaced,
// HDR, 4K, odd and tiny sizes) are the ways a real file differs from a plain
// 16:9 clip. Here the same files go through the commands that rewrite video:
// Encode, HLS and smart cut. Each result is judged the way a viewer would: it
// decodes, it is the same picture the same way up, in the same shape, with the
// colour it was tagged with.

// shapesExcept is the shapes minus the named ones (the ones a test already covers).
func shapesExcept(names ...string) []shape {
	var out []shape
	for _, s := range shapes {
		skip := false
		for _, n := range names {
			skip = skip || n == s.name
		}
		if !skip {
			out = append(out, s)
		}
	}
	return out
}

// shapeGaps are the known gaps, keyed "test shape" or "test shape cut". A gap is
// expected to show up: the case fails when it does not, so a fix is not silent.
var shapeGaps = map[string]string{}

// judge reports problems for key. A known gap is logged; a gap that no longer
// happens, or a problem with no gap, fails.
func judge(t *testing.T, key string, problems []string) {
	t.Helper()
	gap, pinned := shapeGaps[key]
	switch {
	case len(problems) == 0 && pinned:
		t.Errorf("%s is pinned as a known gap (%s) but is fine: unpin it", key, gap)
	case len(problems) > 0 && pinned:
		t.Logf("known gap (%s): %s", gap, strings.Join(problems, "; "))
	default:
		for _, p := range problems {
			t.Errorf("%s: %s", key, p)
		}
	}
}

// sarOf is the sample aspect ratio the stream carries, 1 when none.
func sarOf(path string) float64 {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=sample_aspect_ratio", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 1
	}
	var n, d float64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%f:%f", &n, &d); err != nil || n == 0 || d == 0 {
		return 1
	}
	return n / d
}

// rotationOf is the display rotation a stream carries, in degrees, 0 when none.
func rotationOf(path string) int {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream_side_data=rotation", "-of", "json", path).Output()
	if err != nil {
		return 0
	}
	var j struct {
		Streams []struct {
			SideData []struct{ Rotation float64 } `json:"side_data_list"`
		}
	}
	if json.Unmarshal(out, &j) != nil || len(j.Streams) == 0 || len(j.Streams[0].SideData) == 0 {
		return 0
	}
	return int(j.Streams[0].SideData[0].Rotation)
}

// colourOf is primaries, transfer and matrix as tagged.
func colourOf(path string) [3]string {
	var c [3]string
	for i, f := range []string{"color_primaries", "color_transfer", "color_space"} {
		c[i] = probeField(path, "v:0", f)
	}
	return c
}

func untagged(v string) bool { return v == "" || v == "unknown" || v == "unspecified" || v == "N/A" }

// colourProblems: every colour tag the source had must still be there.
func colourProblems(out, src string) []string {
	var p []string
	o, s := colourOf(out), colourOf(src)
	for i, n := range []string{"primaries", "transfer", "matrix"} {
		if !untagged(s[i]) && o[i] != s[i] {
			p = append(p, fmt.Sprintf("colour %s was %s and is now %q: the picture will look wrong in a player", n, s[i], o[i]))
		}
	}
	return p
}

// shownFrame decodes the frame at t as a player shows it (rotation applied):
// its size and raw 4:2:0 pixels.
func shownFrame(dir, path string, t float64) (w, h int, px []byte, err error) {
	png := filepath.Join(dir, fmt.Sprintf(".frame-%d.png", int(t*1000)+1))
	defer os.Remove(png)
	args := []string{"-v", "error", "-y"}
	if t >= 0 {
		args = append(args, "-ss", strconv.FormatFloat(t, 'f', 3, 64))
	}
	if o, e := ffmpeg(append(args, "-i", path, "-frames:v", "1", "-update", "1", png)...); e != nil {
		return 0, 0, nil, fmt.Errorf("%v: %s", e, o)
	}
	return rawJPEG(dir, mustRead(png))
}

func mustRead(p string) []byte { b, _ := os.ReadFile(p); return b }

// shapeProblems judges out's picture at outT against the source's at srcT: not
// blank, the same corner red (so the same way up), the same shape as shown
// (coded size times sample aspect, rotation applied), no larger than the limit
// (0: none) and, unless the shape is loose, the same pixels.
func shapeProblems(dir, out string, outT float64, src string, srcT float64, s shape, maxW, maxH int) []string {
	ow, oh, opx, err := shownFrame(dir, out, outT)
	if err != nil {
		return []string{"cannot decode the result: " + err.Error()}
	}
	sw, sh, spx, err := shownFrame(dir, src, srcT)
	if err != nil {
		return []string{"cannot decode the source: " + err.Error()}
	}
	var p []string
	if blank(opx) {
		return []string{"the picture is blank"}
	}
	if got, want := redCorner(opx, ow, oh), redCorner(spx, sw, sh); got != want {
		p = append(p, fmt.Sprintf("the red box is %s, the source's is %s: the picture is the wrong way up", got, want))
	}
	oa, sa := float64(ow)/float64(oh)*sarOf(out), float64(sw)/float64(sh)*sarOf(src)
	if math.Abs(oa/sa-1) > 0.03 {
		p = append(p, fmt.Sprintf("shown %dx%d (sar %.2f) is %.3f wide for its height, the source's %dx%d (sar %.2f) is %.3f", ow, oh, sarOf(out), oa, sw, sh, sarOf(src), sa))
	}
	if maxW > 0 && (ow > maxW || oh > maxH) {
		p = append(p, fmt.Sprintf("%dx%d is over the %dx%d limit", ow, oh, maxW, maxH))
	}
	if !s.loose {
		if ref, err := referenceFrame(src, srcT, ow, oh); err == nil {
			if ps := framePSNR(opx, ref); ps < 20 {
				p = append(p, fmt.Sprintf("the picture is %.1f dB from the source's", ps))
			}
		}
	}
	return p
}

// recordShape adds what a comparison across machines should see.
func recordShape(rec map[string]any, out string) {
	w, h, _ := frameSize(out)
	rec["width"], rec["height"] = w, h
	rec["sar"] = math.Round(sarOf(out)*100) / 100
	rec["rotation"] = rotationOf(out)
	rec["pix_fmt"] = probeField(out, "v:0", "pix_fmt")
	c := colourOf(out)
	rec["colour"] = strings.Join(c[:], "/")
}

// ---------------------------------------------------------------- Encode

func TestShapesEncode(t *testing.T) {
	requireFFmpeg(t)
	for _, s := range shapesExcept("mp4-h264", "mp4-hevc", "mp4-h264-10bit", "mp4-h264-422", "mov-h264", "avi-mpeg4", "mkv-h264") {
		for _, p := range encodeProfiles {
			s, p := s, p
			t.Run(s.name+"/"+p.Name, func(t *testing.T) {
				t.Parallel()
				encodeShapeCase(t, s, p)
			})
		}
	}
}

func encodeShapeCase(t *testing.T, s shape, p encodeprofile.Profile) {
	if !hasEncoder(map[string]string{"h265": "libx265", "h264": "libx264"}[p.Name]) {
		t.Skip("encoder missing")
	}
	ctx := context.Background()
	store := mtest.Store(t)
	lib := config.Library{ID: "videos", Name: "videos", Path: t.TempDir(), Type: config.MediaTypeVideo}
	if err := store.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	name, err := s.synth(lib.Path)
	if err != nil {
		t.Skipf("could not make %s: %v", s.name, err)
	}
	if _, err := scan.Scan(ctx, store, lib); err != nil {
		t.Fatal(err)
	}
	files, err := store.SearchFiles(ctx, "", nil, "", 0, 0)
	if err != nil || len(files) != 1 {
		t.Fatalf("index: %v, %d files", err, len(files))
	}
	_ = name
	out, err := scan.ApplyProfileFile(ctx, store, lib, files[0].ID, p, false, "", scan.ApplyProfileOptions{})
	key := "shapes-encode " + s.name + " " + p.Name
	rec := map[string]any{"kind": "shapes-encode", "source": s.name, "profile": p.Name}
	if err != nil || out.Status != "applied" {
		rec["outcome"] = "not applied"
		record(key, rec)
		judge(t, key, []string{fmt.Sprintf("not applied: %v %s %s", err, out.Status, out.Reason)})
		return
	}
	rec["outcome"] = "applied"
	dst, orig := out.OutputAbs, out.OriginalAbs
	recordShape(rec, dst)
	var problems []string
	if w, derr := decodeWarnings(dst); w != "" || derr != nil {
		problems = append(problems, fmt.Sprintf("does not decode cleanly: %v %s", derr, w))
	}
	if c, _ := streamCounts(dst); c["video"] != 1 || c["audio"] != 1 {
		problems = append(problems, fmt.Sprintf("streams %v", c))
	}
	if d := math.Abs(duration(dst) - duration(orig)); d > 0.2 {
		problems = append(problems, fmt.Sprintf("duration differs by %.2fs", d))
	}
	// A variable-frame-rate source is made constant by -fps_mode cfr, so it has
	// more frames afterwards by design; the timeline is what must hold.
	if s.name != "vfr" {
		if d := frameCount(t, dst) - frameCount(t, orig); d < -1 || d > 1 {
			problems = append(problems, fmt.Sprintf("%d frames from %d", frameCount(t, dst), frameCount(t, orig)))
		}
	}
	problems = append(problems, shapeProblems(t.TempDir(), dst, 1.0, orig, 1.0, s, 0, 0)...)
	problems = append(problems, colourProblems(dst, orig)...)
	rec["ok"] = len(problems) == 0
	record(key, rec)
	judge(t, key, problems)
}

// ---------------------------------------------------------------- HLS

func TestShapesHLS(t *testing.T) {
	requireFFmpeg(t)
	for _, s := range shapesExcept("mp4-h264-10bit", "avi-mpeg4") {
		s := s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gop := "50"
			extra := []string{"-g", gop}
			if s.name == "vfr" {
				// A third of the frames: a frame count cannot say where a 4 s segment starts.
				extra = []string{"-force_key_frames", "expr:gte(t,n_forced*2)"}
			}
			name, err := s.synthWith(dir, 26, extra...)
			if err != nil {
				t.Skipf("could not make %s: %v", s.name, err)
			}
			src := filepath.Join(dir, name)
			vc, ac := probeField(src, "v:0", "codec_name"), probeField(src, "a:0", "codec_name")
			// What the server does before it starts a session (hlsFile): a rotated
			// video cannot be copied into MPEG-TS. TestShapesHLSServer checks the server does it.
			plan := hls.PlanFor(vc, ac).WithRotation(rotationOf(src))
			sess, err := hls.New(contextBG(), hls.Options{Src: src, Dir: filepath.Join(dir, "session"), Duration: duration(src), Plan: plan})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			for _, n := range []int{0, 1, 5} {
				key := fmt.Sprintf("shapes-hls %s segment %d", s.name, n)
				rec := map[string]any{"kind": "shapes-hls", "source": s.name, "segment": n, "plan": fmt.Sprintf("video=%s audio=%s", plan.Video, plan.Audio)}
				path, err := sess.Segment(contextBG(), n)
				if err != nil {
					rec["outcome"] = "error"
					record(key, rec)
					judge(t, key, []string{err.Error()})
					continue
				}
				recordShape(rec, path)
				var problems []string
				if w, derr := decodeWarnings(path); w != "" || derr != nil {
					problems = append(problems, fmt.Sprintf("does not decode cleanly: %v %s", derr, w))
				}
				if probeField(path, "a:0", "codec_name") == "" {
					problems = append(problems, "no audio")
				}
				start := float64(n) * hls.SegmentDuration
				if first := firstPTS(t, path); math.Abs(first-start) > 0.5 {
					problems = append(problems, fmt.Sprintf("starts at %.2fs, want %.2fs", first, start))
				}
				limitW, limitH := 0, 0
				if plan.Video == hls.Encode { // a copy cannot be scaled
					limitW, limitH = 1920, 1080
				}
				problems = append(problems, shapeProblems(t.TempDir(), path, -1, src, start+0.5, s, limitW, limitH)...)
				problems = append(problems, colourProblems(path, src)...)
				rec["ok"] = len(problems) == 0
				record(key, rec)
				judge(t, key, problems)
			}
		})
	}
}

// ---------------------------------------------------------------- smart cut

func TestShapesSmartCut(t *testing.T) {
	requireFFmpeg(t)
	for _, s := range shapesExcept("avi-mpeg4", "mkv-h264") { // smart cut takes MP4-family files only
		s := s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			name, err := s.synthWith(dir, clipSecs, "-force_key_frames", keyframes)
			if err != nil {
				t.Skipf("could not make %s: %v", s.name, err)
			}
			src := filepath.Join(dir, name)
			if w, _ := decodeWarnings(src); w != "" {
				t.Fatalf("the source does not decode cleanly: %s", w)
			}
			for _, r := range cuts {
				key := fmt.Sprintf("shapes-smartcut %s %g-%g", s.name, r.Start, r.End)
				rec := map[string]any{"kind": "shapes-smartcut", "source": s.name, "from": r.Start, "to": r.End}
				dst := filepath.Join(dir, fmt.Sprintf("cut-%g-%g.mp4", r.Start, r.End))
				_, err := smartcut.Write(contextBG(), src, dst, r, profile, nil, smartcut.WriteOptions{})
				if err != nil {
					rec["outcome"] = "refused"
					rec["reason"] = refusalKind(err)
					record(key, rec)
					judge(t, key, []string{"refused: " + err.Error()})
					continue
				}
				rec["outcome"] = "cut"
				recordShape(rec, dst)
				var problems []string
				if w, derr := decodeWarnings(dst); w != "" || derr != nil {
					problems = append(problems, fmt.Sprintf("does not decode cleanly: %v %s", derr, w))
				}
				if d := math.Abs(duration(dst) - (r.End - r.Start)); d > 0.2 {
					problems = append(problems, fmt.Sprintf("is %.2fs long, want %.2fs", duration(dst), r.End-r.Start))
				}
				{
					// The source's own frame rate: vfr and interlaced shapes have fewer frames a second.
					srcFPS := float64(frameCount(t, src)) / duration(src)
					want := int(math.Round((r.End - r.Start) * srcFPS))
					if got := frameCount(t, dst); got-want < -2 || got-want > 2 {
						problems = append(problems, fmt.Sprintf("%d frames, want %d", got, want))
					}
				}
				// Start, middle and end: a copied middle and re-encoded edges are different
				// code paths and can disagree about which way up the picture is.
				length := r.End - r.Start
				for _, at := range []float64{0.5, length / 2, length - 0.5} {
					for _, pr := range shapeProblems(t.TempDir(), dst, at, src, r.Start+at, s, 0, 0) {
						problems = append(problems, fmt.Sprintf("at %.1fs into the cut: %s", at, pr))
					}
				}
				problems = append(problems, colourProblems(dst, src)...)
				rec["ok"] = len(problems) == 0
				record(key, rec)
				judge(t, key, problems)
				os.Remove(dst)
			}
		})
	}
}

// TestShapesHLSServer asks the real server for the first HLS segments of the
// rotated shapes: whatever plan it makes, they must play the right way up.
func TestShapesHLSServer(t *testing.T) {
	requireFFmpeg(t)
	var rotated []shape
	for _, s := range shapes {
		if s.rotate != 0 {
			rotated = append(rotated, s)
		}
	}
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, s := range rotated {
			// An AC-3 track makes the plan "copy the video, re-encode the audio": the
			// case a rotation used to be lost in.
			if _, err := s.synthWith(dir, 14, "-g", "50"); err != nil {
				t.Logf("%s not made: %v", s.name, err)
			}
		}
		for _, s := range rotated {
			p := filepath.Join(dir, s.name+s.ext)
			if _, err := os.Stat(p); err != nil {
				continue
			}
			if o, err := ffmpeg("-v", "error", "-y", "-i", p, "-map", "0:v", "-map", "0:a", "-c:v", "copy", "-c:a", "ac3", filepath.Join(dir, s.name+"-ac3.mkv")); err != nil {
				t.Logf("ac3 copy of %s: %s", s.name, o)
			}
			os.Remove(p)
		}
	})
	for _, s := range rotated {
		name := s.name + "-ac3.mkv"
		if _, ok := api.idsByPath[name]; !ok {
			continue
		}
		code, _, body := api.get("/api/files/" + api.id(name) + "/hls/0.ts")
		if code != 200 {
			t.Errorf("%s: status %d: %.200s", name, code, body)
			continue
		}
		seg := writeTemp(t.TempDir(), "0.ts", body)
		problems := shapeProblems(t.TempDir(), seg, -1, filepath.Join(api.lib.Path, name), 0.5, s, 1920, 1080)
		record("shapes-hls-server "+s.name, map[string]any{"kind": "shapes-hls-server", "source": s.name, "ok": len(problems) == 0})
		for _, p := range problems {
			t.Errorf("%s: %s", name, p)
		}
		// The offline download (?transcode=video) copies the video into an MP4,
		// which does carry a rotation.
		code, _, body = api.get("/api/files/" + api.id(name) + "/stream?transcode=video")
		if code != 200 {
			t.Errorf("%s download: status %d: %.200s", name, code, body)
			continue
		}
		dl := writeTemp(t.TempDir(), "dl.mp4", body)
		dp := shapeProblems(t.TempDir(), dl, 0.5, filepath.Join(api.lib.Path, name), 0.5, s, 1920, 1080)
		record("shapes-download "+s.name, map[string]any{"kind": "shapes-download", "source": s.name, "ok": len(dp) == 0})
		for _, p := range dp {
			t.Errorf("%s download: %s", name, p)
		}
	}
}

// A cut that starts less than one frame before a keyframe has no frame to
// re-encode ahead of it: the first frame at or after the start is the keyframe.
// At 25 frames a second that window is 40 ms, at 12.5 it is 80, and a variable
// frame rate source has a wider one. All of them must cut, and be the length
// asked for to within a frame.
func TestSmartCutStartJustBeforeKeyframe(t *testing.T) {
	requireFFmpeg(t)
	for _, name := range []string{"mp4-h264", "vfr", "interlaced"} {
		var s shape
		for _, c := range shapes {
			if c.name == name {
				s = c
			}
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			f, err := s.synthWith(dir, clipSecs, "-force_key_frames", keyframes)
			if err != nil {
				t.Skipf("could not make %s: %v", name, err)
			}
			src := filepath.Join(dir, f)
			// Keyframes are at 3.0 (3.04 for the frame grids of the slower shapes).
			for _, start := range []float64{2.99, 2.97, 3.0, 3.01} {
				key := fmt.Sprintf("smartcut-edge %s %g", name, start)
				dst := filepath.Join(dir, fmt.Sprintf("edge-%g.mp4", start))
				_, err := smartcut.Write(contextBG(), src, dst, videocut.Range{Start: start, End: 8}, profile, nil, smartcut.WriteOptions{})
				rec := map[string]any{"kind": "smartcut-edge", "source": name, "start": start}
				if err != nil {
					rec["outcome"] = "refused"
					record(key, rec)
					t.Errorf("start %g: refused: %v", start, err)
					continue
				}
				rec["outcome"] = "cut"
				record(key, rec)
				if w, derr := decodeWarnings(dst); w != "" || derr != nil {
					t.Errorf("start %g: does not decode cleanly: %v %s", start, derr, w)
				}
				if d := math.Abs(duration(dst) - (8 - start)); d > 0.2 {
					t.Errorf("start %g: %.2fs long, want %.2fs", start, duration(dst), 8-start)
				}
				os.Remove(dst)
			}
		})
	}
}

// A start that falls between two frames has a head holding whole frames, shorter
// than "keyframe minus requested start". The join is placed by the head's real
// length, so the seam stays on the frame grid and the result decodes without a
// duplicate-timestamp warning. (It once did not: TC-0212 row 10.)
func TestSmartCutOffGridStart(t *testing.T) {
	requireFFmpeg(t)
	for _, name := range []string{"mp4-h264", "vfr", "interlaced"} {
		var s shape
		for _, c := range shapes {
			if c.name == name {
				s = c
			}
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			f, err := s.synthWith(dir, clipSecs, "-force_key_frames", keyframes)
			if err != nil {
				t.Skipf("could not make %s: %v", name, err)
			}
			for _, start := range []float64{2.43, 2.5, 2.57, 2.6, 2.71} {
				dst := filepath.Join(dir, fmt.Sprintf("off-%g.mp4", start))
				_, err := smartcut.Write(contextBG(), filepath.Join(dir, f), dst, videocut.Range{Start: start, End: 8}, profile, nil, smartcut.WriteOptions{})
				rec := map[string]any{"kind": "smartcut-off-grid", "source": name, "start": start}
				if err != nil {
					rec["outcome"] = "refused"
					record(fmt.Sprintf("smartcut-off-grid %s %g", name, start), rec)
					t.Errorf("start %g: refused: %v", start, err)
					continue
				}
				w, _ := decodeWarnings(dst)
				rec["outcome"], rec["clean"] = "cut", w == ""
				record(fmt.Sprintf("smartcut-off-grid %s %g", name, start), rec)
				if w != "" {
					t.Errorf("start %g: %s", start, w)
				}
				if d := math.Abs(duration(dst) - (8 - start)); d > 0.2 {
					t.Errorf("start %g: %.2fs long, want %.2fs", start, duration(dst), 8-start)
				}
				os.Remove(dst)
			}
		})
	}
}
