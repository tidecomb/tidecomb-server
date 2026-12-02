package ffmpegcompat

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/hoverframes"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/thumbembed"
)

// shape is a way a video file can differ that a thumbnail, a hover frame or a
// cover must survive: container, codec, bit depth, rotation, pixel shape,
// timing. The picture is the same in all of them (a static test card with a
// red box in the top-left corner), so a thumbnail can be compared with the
// source no matter which frame the server picks, and the box says which way up
// it is.
type shape struct {
	name   string
	ext    string
	size   string   // WxH as coded
	vf     string   // extra video filters, before the box
	vargs  []string // encoder and settings
	rotate int      // display rotation to add by remux, degrees
	// loose: the pixels are not judged against a plain decode (HDR may be
	// tone-mapped), only that the picture is there and the right way up.
	loose bool
	// portrait: the displayed picture is taller than wide.
	portrait bool
	// aspectGap names a known problem with the thumbnail's shape for this source:
	// the test then expects it, and fails when it goes away.
	aspectGap string
}

var (
	x264v = []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p"}
	x265v = []string{"-c:v", "libx265", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p", "-tag:v", "hvc1", "-x265-params", "pools=4"}
)

func with(base []string, extra ...string) []string {
	return append(append([]string{}, base...), extra...)
}

var shapes = []shape{
	{name: "mp4-h264", ext: ".mp4", size: "320x240", vargs: x264v},
	{name: "mp4-hevc", ext: ".mp4", size: "320x240", vargs: x265v},
	{name: "mp4-h264-10bit", ext: ".mp4", size: "320x240", vargs: []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p10le"}},
	{name: "mp4-h264-422", ext: ".mp4", size: "320x240", vargs: []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv422p"}},
	{name: "mkv-h264", ext: ".mkv", size: "320x240", vargs: x264v},
	{name: "avi-mpeg4", ext: ".avi", size: "320x240", vargs: []string{"-c:v", "mpeg4", "-q:v", "2"}},
	{name: "mov-h264", ext: ".mov", size: "320x240", vargs: x264v},
	{name: "rotated-90", ext: ".mp4", size: "320x240", vargs: x264v, rotate: 90, portrait: true},
	{name: "rotated-180", ext: ".mp4", size: "320x240", vargs: x264v, rotate: 180},
	{name: "rotated-270", ext: ".mp4", size: "320x240", vargs: x264v, rotate: 270, portrait: true},
	{name: "odd-size", ext: ".mp4", size: "322x242", vargs: x264v},
	{name: "anamorphic", ext: ".mp4", size: "480x360", vf: "setsar=4/3", vargs: x264v,
		aspectGap: "the thumbnail ignores the sample aspect ratio, so an anamorphic video's thumbnail is squashed (4:3 shown for a 16:9 picture)"},
	{name: "vfr", ext: ".mp4", size: "320x240", vf: "select='mod(n,3)'", vargs: with(x264v, "-fps_mode", "vfr")},
	{name: "interlaced", ext: ".mp4", size: "320x240", vf: "interlace=scan=tff", vargs: with(x264v, "-flags", "+ilme+ildct")},
	{name: "hdr10", ext: ".mp4", size: "320x240", loose: true,
		vargs: []string{"-c:v", "libx265", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p10le", "-tag:v", "hvc1", "-x265-params", "pools=4",
			"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc"}},
	{name: "uhd-4k", ext: ".mp4", size: "3840x2160", vargs: with(x264v, "-preset", "ultrafast")},
	{name: "tiny", ext: ".mp4", size: "64x64", vargs: x264v},
}

const cardSecs = 4

// synth writes the shape into dir and returns its file name.
func (s shape) synth(dir string) (string, error) { return s.synthWith(dir, cardSecs) }

// synthWith is synth for a given length and extra encoder arguments (a GOP size
// or forced keyframes), which go after the shape's own.
func (s shape) synthWith(dir string, secs int, extra ...string) (string, error) {
	name := s.name + s.ext
	path := filepath.Join(dir, name)
	vf := "drawbox=x=0:y=0:w=iw/3:h=ih/3:color=red:t=fill"
	if s.vf != "" {
		vf = s.vf + "," + vf
	}
	out := path
	if s.rotate != 0 {
		out = filepath.Join(dir, ".pre-"+name)
	}
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "smptebars=size=" + s.size + ":rate=25:duration=" + strconv.Itoa(secs),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=" + strconv.Itoa(secs), "-vf", vf}
	args = append(args, s.vargs...)
	args = append(args, extra...)
	args = append(args, "-c:a", "aac", "-t", strconv.Itoa(secs), out)
	if o, err := ffmpeg(args...); err != nil {
		return "", fmt.Errorf("%v: %s", err, o)
	}
	if s.rotate != 0 {
		defer os.Remove(out)
		if o, err := ffmpeg("-v", "error", "-y", "-display_rotation", strconv.Itoa(s.rotate), "-i", out, "-c", "copy", path); err != nil {
			return "", fmt.Errorf("rotating: %v: %s", err, o)
		}
	}
	return name, nil
}

// rawJPEG decodes a JPEG's bytes to its size and raw 4:2:0 pixels.
func rawJPEG(dir string, body []byte) (w, h int, px []byte, err error) {
	p := writeTemp(dir, "t.jpg", body)
	defer os.Remove(p)
	if w, h, err = frameSize(p); err != nil {
		return
	}
	var f [][]byte
	if f, err = rawFrames(p, 0, 0, false); err != nil || len(f) == 0 {
		return 0, 0, nil, fmt.Errorf("decoding the image: %v", err)
	}
	return w, h, f[0], nil
}

// referenceFrame is what the source looks like at second t, scaled to w x h,
// the way a player shows it (rotation applied).
func referenceFrame(src string, t float64, w, h int) ([]byte, error) {
	args := []string{"-nostdin", "-v", "error", "-ss", strconv.FormatFloat(t, 'f', 3, 64), "-i", src, "-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:%d:flags=bicubic", w, h), "-pix_fmt", "yuv420p", "-f", "rawvideo", "-"}
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil || len(out) == 0 {
		return nil, fmt.Errorf("reference frame of %s at %gs: %v", filepath.Base(src), t, err)
	}
	return out, nil
}

// displayedPortrait reports whether the source is taller than wide as shown.
func displayedPortrait(src string) bool {
	tech, err := mediainfo.Probe(src)
	if err != nil {
		return false
	}
	w, h := tech.Width, tech.Height
	if tech.Rotation == 90 || tech.Rotation == 270 || tech.Rotation == -90 || tech.Rotation == -270 {
		w, h = h, w
	}
	return h > w
}

// TestThumbnails asks the real server for each shape's thumbnail and checks the
// image is a JPEG of the right size and way up, and shows the source's picture.
func TestThumbnails(t *testing.T) {
	requireFFmpeg(t)
	names := map[string]shape{}
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, s := range shapes {
			name, err := s.synth(dir)
			if err != nil {
				t.Errorf("could not make %s: %v", s.name, err)
				continue
			}
			names[name] = s
		}
	})
	for name, s := range names {
		name, s := name, s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			id := api.id(name)
			src := filepath.Join(api.lib.Path, name)
			gapSeen := false
			defer func() {
				if s.aspectGap != "" && !gapSeen {
					t.Errorf("this source is pinned as a known gap (%s) but its thumbnail is the right shape: unpin it", s.aspectGap)
				}
			}()
			for _, edge := range []int{160, 640} {
				key := fmt.Sprintf("thumb %s w=%d", s.name, edge)
				rec := map[string]any{"kind": "thumb", "source": s.name, "edge": edge}
				code, ct, body := api.get(fmt.Sprintf("/api/files/%s/thumb?w=%d", id, edge))
				rec["status"] = code
				if code != 200 || !strings.Contains(ct, "jpeg") {
					record(key, rec)
					t.Errorf("w=%d: status %d, type %q", edge, code, ct)
					continue
				}
				w, h, px, err := rawJPEG(t.TempDir(), body)
				if err != nil {
					record(key, rec)
					t.Errorf("w=%d: %v", edge, err)
					continue
				}
				rec["width"], rec["height"] = w, h
				long := w
				if h > long {
					long = h
				}
				if long > edge {
					t.Errorf("w=%d: image is %dx%d, over the requested edge", edge, w, h)
				}
				srcLong := 64
				if s.size != "64x64" {
					srcLong = 0 // anything else is larger than the smaller tier
				}
				if srcLong == 0 && edge == 160 && long != 160 {
					t.Errorf("w=160: long edge is %d, want 160", long)
				}
				if (h > w) != s.portrait {
					t.Errorf("w=%d: image is %dx%d, but the video is shown %s", edge, w, h, map[bool]string{true: "portrait", false: "landscape"}[s.portrait])
				}
				ref, err := referenceFrame(src, 1, w, h)
				if err != nil {
					t.Errorf("%v", err)
					continue
				}
				p := framePSNR(px, ref)
				floor := 20.0
				if s.loose {
					floor = 0
				}
				rec["picture_ok"] = p >= floor
				// The red box must be in the corner the source's own decode puts it in:
				// the right way up after any rotation, loose pixels or not.
				got, want := redCorner(px, w, h), redCorner(ref, w, h)
				rec["red_corner"] = got
				if got != want {
					t.Errorf("w=%d: the red box is %s, but the source shows it %s: the thumbnail is the wrong way up", edge, got, want)
				}
				// The shape: the thumbnail's aspect against the displayed one.
				if da := displayAspect(src); da > 0 {
					off := math.Abs(float64(w)/float64(h)/da - 1)
					rec["aspect_ok"] = off <= 0.03
					if off > 0.03 {
						if s.aspectGap != "" {
							t.Logf("known gap (%s): %dx%d against a displayed aspect of %.3f", s.aspectGap, w, h, da)
							gapSeen = true
						} else {
							t.Errorf("w=%d: the image is %dx%d (%.3f), the video is shown at %.3f: the thumbnail is the wrong shape", edge, w, h, float64(w)/float64(h), da)
						}
					}
				}
				record(key, rec)
				if p < floor {
					t.Errorf("w=%d: the image is %.1f dB from the source's picture (floor %.0f)", edge, p, floor)
				}
				if s.loose {
					if blank(px) {
						t.Errorf("w=%d: the image is blank", edge)
					}
				}
			}
		})
	}
}

// blank reports whether a raw 4:2:0 frame is close to one flat colour.
func blank(px []byte) bool {
	var sum, sq float64
	for _, v := range px {
		sum += float64(v)
		sq += float64(v) * float64(v)
	}
	n := float64(len(px))
	return sq/n-(sum/n)*(sum/n) < 25
}

// redCorner names the corner of a raw 4:2:0 frame that is reddest (V high, U
// low): where the test card's red box ended up after any rotation.
func redCorner(px []byte, w, h int) string {
	cw, ch := w/2, h/2
	u := px[w*h:]
	v := px[w*h+cw*ch:]
	red := func(x, y int) float64 { return float64(v[y*cw+x]) - float64(u[y*cw+x]) }
	best, name := math.Inf(-1), ""
	for _, c := range []struct {
		n    string
		x, y int
	}{{"top-left", cw / 8, ch / 8}, {"top-right", cw - 1 - cw/8, ch / 8}, {"bottom-left", cw / 8, ch - 1 - ch/8}, {"bottom-right", cw - 1 - cw/8, ch - 1 - ch/8}} {
		if r := red(c.x, c.y); r > best {
			best, name = r, c.n
		}
	}
	return name
}

// displayAspect is the source's picture shape as a player shows it: coded
// size times the sample aspect ratio, rotation applied.
func displayAspect(src string) float64 {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height,sample_aspect_ratio",
		"-of", "csv=p=0", src).Output()
	if err != nil {
		return 0
	}
	var w, h float64
	var sn, sd float64 = 1, 1
	f := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(f) < 2 {
		return 0
	}
	w, _ = strconv.ParseFloat(f[0], 64)
	h, _ = strconv.ParseFloat(f[1], 64)
	if len(f) > 2 {
		fmt.Sscanf(f[2], "%f:%f", &sn, &sd)
		if sn == 0 || sd == 0 {
			sn, sd = 1, 1
		}
	}
	a := w * sn / sd / h
	if displayedPortrait(src) != (a < 1) {
		a = 1 / a
	}
	return a
}

// TestHoverFrames asks the real server for a clip's hover-preview frames at
// several durations and checks there are exactly the configured number, each a
// JPEG showing the source at the time hoverframes.Offsets names, and a sixth is
// refused.
func TestHoverFrames(t *testing.T) {
	requireFFmpeg(t)
	const count, width = 5, 320
	durations := []float64{2.5, 12, 90}
	api := newAPI(t, config.Library{HoverPreview: true, HoverPreviewFrames: count, HoverPreviewWidth: width}, func(dir string) {
		for _, d := range durations {
			ds := strconv.FormatFloat(d, 'f', -1, 64)
			if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=15:duration="+ds,
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "30", "-pix_fmt", "yuv420p", filepath.Join(dir, "d"+ds+".mp4")); err != nil {
				t.Fatalf("%v: %s", err, o)
			}
		}
	})
	for _, d := range durations {
		d := d
		ds := strconv.FormatFloat(d, 'f', -1, 64)
		t.Run("duration-"+ds, func(t *testing.T) {
			t.Parallel()
			name := "d" + ds + ".mp4"
			id := api.id(name)
			src := filepath.Join(api.lib.Path, name)
			offsets := hoverframes.Offsets(d, count)
			rec := map[string]any{"kind": "hover", "duration": d, "frames": 0}
			var prev []byte
			ok := 0
			for i := 0; i < count; i++ {
				code, ct, body := api.get(fmt.Sprintf("/api/files/%s/preview/%d", id, i))
				if code != 200 || !strings.Contains(ct, "jpeg") {
					t.Errorf("frame %d: status %d, type %q", i, code, ct)
					continue
				}
				w, h, px, err := rawJPEG(t.TempDir(), body)
				if err != nil {
					t.Errorf("frame %d: %v", i, err)
					continue
				}
				if w != width && h != width {
					t.Errorf("frame %d is %dx%d, want the long edge at %d", i, w, h, width)
				}
				// The frame must be the source at its offset: closer to it than to
				// the neighbouring frames of the set.
				best, bestAt := -1.0, 0.0
				for _, dt := range []float64{-0.2, -0.13, -0.07, 0, 0.07, 0.13, 0.2} {
					ref, err := referenceFrame(src, math.Max(0, offsets[i]+dt), w, h)
					if err != nil {
						continue
					}
					if p := framePSNR(px, ref); p > best {
						best, bestAt = p, dt
					}
				}
				if best < 22 {
					t.Errorf("frame %d: best match to the source near %.2fs is %.1f dB: it is not that picture", i, offsets[i], best)
				}
				_ = bestAt
				if prev != nil && len(prev) == len(px) && framePSNR(prev, px) > 45 {
					t.Errorf("frame %d is the same picture as frame %d", i, i-1)
				}
				prev = px
				ok++
			}
			rec["frames"] = ok
			record(fmt.Sprintf("hover duration=%g", d), rec)
			if code, _, _ := api.get(fmt.Sprintf("/api/files/%s/preview/%d", id, count)); code == 200 {
				t.Errorf("frame %d (one past the set) was served", count)
			}
		})
	}
}

// TestEmbeddedCover previews and writes a cover frame into mp4 files of
// several shapes through thumbembed (what the thumbnail picker saves), and
// checks the file is otherwise untouched: same frames, same duration, audio
// kept, a cover stream added, and still decodes without a warning.
func TestEmbeddedCover(t *testing.T) {
	requireFFmpeg(t)
	for _, s := range shapes {
		if s.ext != ".mp4" || s.name == "tiny" || s.name == "uhd-4k" {
			continue
		}
		s := s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			name, err := s.synth(dir)
			if err != nil {
				t.Fatalf("could not make %s: %v", s.name, err)
			}
			src := filepath.Join(dir, name)
			before, _ := frameHashes(src, 0, 0)
			dur := duration(src)
			rec := map[string]any{"kind": "cover", "source": s.name}
			key := "cover " + s.name

			// A half-frame crop of the right-hand side: 640 on the long edge.
			crop := &thumbembed.Rect{X: 0.5, Y: 0, W: 0.5, H: 0.5}
			for _, c := range []*thumbembed.Rect{nil, crop} {
				body, err := thumbembed.Preview(contextBG(), src, 1.0, c)
				if err != nil {
					t.Errorf("Preview (crop %v): %v", c != nil, err)
					continue
				}
				w, h, _, err := rawJPEG(t.TempDir(), body)
				if err != nil {
					t.Errorf("Preview image: %v", err)
					continue
				}
				long := math.Max(float64(w), float64(h))
				if c != nil && long != 640 {
					t.Errorf("a cropped preview is %dx%d, want the long edge at exactly 640", w, h)
				}
				if c == nil && long > 640 {
					t.Errorf("an uncropped preview is %dx%d, over 640", w, h)
				}
				if (h > w) != s.portrait && c == nil {
					t.Errorf("preview is %dx%d, but the video is shown %s", w, h, map[bool]string{true: "portrait", false: "landscape"}[s.portrait])
				}
			}

			idx, err := thumbembed.Apply(contextBG(), src, thumbembed.Options{OffsetSeconds: 1.0, Crop: crop})
			if err != nil {
				record(key, rec)
				t.Fatalf("Apply: %v", err)
			}
			rec["cover_stream_found"] = idx >= 0
			// ffmpeg's mov demuxer says "timescale not set" about the cover's own track.
			// It is noted, not failed, so a comparison shows the day it changes; any
			// other warning is a real problem.
			if w, derr := decodeWarnings(src); derr != nil {
				t.Errorf("after the write the file does not decode: %v %s", derr, w)
			} else if w != "" {
				rec["decode_note"] = regexp.MustCompile(`\[[^\]]*\] `).ReplaceAllString(strings.TrimSpace(w), "")
				for _, line := range strings.Split(w, "\n") {
					if line != "" && !strings.Contains(line, "timescale not set") {
						t.Errorf("after the write the file does not decode cleanly: %s", line)
					}
				}
			}
			after, _ := frameHashes(src, 0, 0)
			if len(after) != len(before) {
				t.Errorf("%d frames after the write, %d before", len(after), len(before))
			}
			for i := range after {
				if i < len(before) && after[i] != before[i] {
					t.Errorf("frame %d changed by the write: a cover must not re-encode the video", i)
					break
				}
			}
			if d := math.Abs(duration(src) - dur); d > 0.05 {
				t.Errorf("duration moved by %.2fs", d)
			}
			n, _ := streamCounts(src)
			rec["audio_kept"] = n["audio"] == 1
			if n["audio"] != 1 {
				t.Errorf("audio streams: %d, want 1", n["audio"])
			}
			record(key, rec)
		})
	}
}

var _ = encodeprofile.CodecH264
