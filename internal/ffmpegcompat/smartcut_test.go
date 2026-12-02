package ffmpegcompat

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// source is one synthetic input: how to make it, and what the server is
// expected to do with it.
type source struct {
	name   string
	codec  string   // ffmpeg encoder
	args   []string // encoder settings, chosen on purpose
	pixfmt string
	tag    string // container tag, "" for the default
	apple  bool   // made by Apple's encoder: macOS only
	// expect names the outcome of a cut where it is not a clean cut: "refused"
	// (Write declines it) or "warns" (Write writes a file that does not decode
	// cleanly). Keys are "from-to" or "*". These are known gaps, pinned so that
	// a fix, or a new break, shows up as a failure to read, not a silent change.
	expect map[string]string
}

func (s source) want(r videocut.Range) string {
	if w, ok := s.expect[fmt.Sprintf("%g-%g", r.Start, r.End)]; ok {
		return w
	}
	if w, ok := s.expect["*"]; ok {
		return w
	}
	return "cut"
}

// x265 builds an x265 source with the given -x265-params. Every one names its
// pool size so it also gets WPP where libx265 would otherwise build no pool
// (a container under Docker's default seccomp profile).
func x265(name, params string, extra ...string) source {
	args := append([]string{"-preset", "veryfast", "-crf", "20", "-x265-params", "pools=4:" + params}, extra...)
	return source{name: name, codec: "libx265", args: args, pixfmt: "yuv420p", tag: "hvc1"}
}

// sources is the matrix. Each row is a property real files differ in and a
// bump of ffmpeg, x264 or x265 could change the handling of. Add a row when a
// real file teaches us another one.
var sources = []source{
	{name: "h264-default", codec: "libx264", args: []string{"-preset", "veryfast", "-crf", "20"}, pixfmt: "yuv420p"},
	{name: "h264-no-bframes", codec: "libx264", args: []string{"-preset", "veryfast", "-crf", "20", "-bf", "0"}, pixfmt: "yuv420p"},
	{name: "h264-high10", codec: "libx264", args: []string{"-preset", "veryfast", "-crf", "20", "-profile:v", "high10"}, pixfmt: "yuv420p10le"},
	// The regression of 0.1.6: a source's WPP setting that the re-encoded edges
	// did not follow, in both directions.
	x265("hevc-wpp-on", "wpp=1"),
	x265("hevc-wpp-off", "wpp=0"),
	x265("hevc-closed-gop", "no-open-gop=1:wpp=1"),
	x265("hevc-open-gop", "open-gop=1:wpp=1"),
	x265("hevc-ctu16", "ctu=16:min-cu-size=8:wpp=1"),
	x265("hevc-ctu32", "ctu=32:wpp=1"),
	x265("hevc-ctu64", "ctu=64:wpp=1"),
	x265("hevc-no-bframes", "bframes=0:wpp=1"),
	x265("hevc-many-bframes", "bframes=8:b-adapt=2:wpp=1"),
	x265("hevc-slices", "slices=4:wpp=0"),
	x265("hevc-no-sao", "no-sao=1:wpp=1"),
	// More SPS/PPS tools an encoder may set differently from the edges.
	x265("hevc-no-signhide", "no-signhide=1:wpp=1"),
	x265("hevc-no-weightp", "no-weightp=1:no-weightb=1:wpp=1"),
	x265("hevc-tskip", "tskip=1:wpp=1"),
	x265("hevc-no-strong-intra", "no-strong-intra-smoothing=1:wpp=1"),
	x265("hevc-constrained-intra", "constrained-intra=1:wpp=1"),
	x265("hevc-no-aq", "aq-mode=0:wpp=1"),
	x265("hevc-tu-depth", "tu-intra-depth=3:tu-inter-depth=3:wpp=1"),
	x265("hevc-one-ref", "ref=1:wpp=1"),
	x265("hevc-many-refs", "ref=5:wpp=1"),
	x265("hevc-no-tmvp", "no-temporal-mvp=1:wpp=1"),
	x265("hevc-no-pyramid", "no-b-pyramid=1:wpp=1"),
	x265("hevc-scaling-list", "scaling-list=default:wpp=1"),
	x265("hevc-cb-offset", "cbqpoffs=3:crqpoffs=3:wpp=1"),
	x265("hevc-no-deblock", "no-deblock=1:wpp=1"),
	// Everything unlike the edges' defaults at once.
	x265("hevc-everything-different", "wpp=0:ctu=16:min-cu-size=8:no-sao=1:no-signhide=1:no-weightp=1:no-weightb=1:tskip=1:"+
		"no-strong-intra-smoothing=1:constrained-intra=1:aq-mode=0:no-temporal-mvp=1:bframes=0:cbqpoffs=-2:crqpoffs=2:ref=5"),
	x265("hevc-no-amp", "no-amp=1:rect=0:wpp=1"),
	{name: "hevc-main10", codec: "libx265", pixfmt: "yuv420p10le", tag: "hvc1",
		args: []string{"-preset", "veryfast", "-crf", "20", "-x265-params", "pools=4:wpp=1"}},
	x265("hevc-hev1-tag", "wpp=1"),
	// What a phone makes. Only on a Mac, and a known limitation (video-cutter
	// rule): the cut is refused, and what matters is that it stays so, or
	// stops being so, on purpose.
	{name: "hevc-apple-videotoolbox", codec: "hevc_videotoolbox", pixfmt: "yuv420p", tag: "hvc1", apple: true,
		args:   []string{"-q:v", "60", "-allow_sw", "1", "-realtime", "0"},
		expect: map[string]string{"2-8": "refused", "3-8": "refused"}},
}

// gap sets what a source is known to do on cuts matching key.
func gap(s source, key, outcome string) source {
	s.expect = map[string]string{key: outcome}
	return s
}

func init() {
	for i := range sources {
		if sources[i].name == "hevc-hev1-tag" {
			sources[i].tag = "hev1"
		}
	}
}

// cuts: the first needs a re-encoded head and tail, the second only a tail
// (it starts on a keyframe), the third only a head.
var cuts = []videocut.Range{{Start: 2.0, End: 8.0}, {Start: 3.0, End: 8.0}, {Start: 2.0, End: 9.52}}

// synthesize writes the source into dir. The picture is testsrc2 (moving,
// detailed, deterministic) and the sound a tone; nothing comes from a library.
func synthesize(t *testing.T, dir string, s source) (string, error) {
	t.Helper()
	path := filepath.Join(dir, s.name+".mp4")
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=" + clipSize + ":rate=" + strconv.Itoa(fps) + ":duration=" + strconv.Itoa(clipSecs),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=" + strconv.Itoa(clipSecs),
		"-force_key_frames", keyframes,
		"-c:v", s.codec, "-pix_fmt", s.pixfmt}
	if s.tag != "" {
		args = append(args, "-tag:v", s.tag)
	}
	args = append(args, s.args...)
	args = append(args, "-c:a", "aac", "-t", strconv.Itoa(clipSecs), path)
	if out, err := ffmpeg(args...); err != nil {
		return "", fmt.Errorf("%v: %s", err, out)
	}
	return path, nil
}

var profile = encodeprofile.Profile{Name: "compat", Codec: encodeprofile.CodecH264, CRF: 22, AudioBitrate: encodeprofile.AudioBitrate128}

// TestSmartCut cuts every source in the matrix at three ranges with the real
// smartcut.Write, and checks the result as a viewer would see it: it decodes
// without a single warning, has the frames the range asks for, and matches
// the source's own pictures. A cut that decodes but is a frame out fails the
// picture check; one that Write refuses is judged against what the source is
// known to do.
func TestSmartCut(t *testing.T) {
	requireFFmpeg(t)
	for _, s := range sources {
		s := s
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			if s.apple && runtime.GOOS != "darwin" {
				t.Skip("Apple's encoder is on macOS only")
			}
			if !hasEncoder(s.codec) {
				t.Skipf("this ffmpeg has no %s", s.codec)
			}
			dir := t.TempDir()
			src, err := synthesize(t, dir, s)
			if err != nil {
				t.Skipf("could not make the source (%s is not usable here): %v", s.name, err)
			}
			if w, _ := decodeWarnings(src); w != "" {
				t.Fatalf("the synthetic source does not decode cleanly, so no cut of it can be judged: %s", w)
			}
			for _, r := range cuts {
				r := r
				key := fmt.Sprintf("smartcut %s %g-%g", s.name, r.Start, r.End)
				dst := filepath.Join(dir, fmt.Sprintf("cut-%g-%g.mp4", r.Start, r.End))
				plan, err := smartcut.Write(contextBG(), src, dst, r, profile, nil, smartcut.WriteOptions{})
				rec := map[string]any{"kind": "smartcut", "source": s.name, "from": r.Start, "to": r.End}
				want := s.want(r)
				if err != nil {
					rec["outcome"] = "refused"
					rec["reason"] = refusalKind(err)
					record(key, rec)
					if want != "refused" {
						t.Errorf("%g-%g: refused, but expected %q: %v", r.Start, r.End, want, err)
					}
					continue
				}
				if want == "refused" {
					rec["outcome"] = "cut"
					record(key, rec)
					t.Errorf("%g-%g: the cut worked, but this is a pinned known gap (refused): fix the video-cutter rule and this row together", r.Start, r.End)
					continue
				}
				rec["outcome"] = "cut"
				rec["plan"] = plan.Describe()

				if w, derr := decodeWarnings(dst); w != "" || derr != nil {
					rec["outcome"] = "warns"
					record(key, rec)
					if want != "warns" {
						t.Errorf("%g-%g: result does not decode cleanly: %v %s", r.Start, r.End, derr, w)
					}
					continue
				}
				if want == "warns" {
					record(key, rec)
					t.Errorf("%g-%g: decodes cleanly now, but this is a pinned known gap (warns): fix the row", r.Start, r.End)
					continue
				}
				got, err := frameHashes(dst, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				wantFrames := int(math.Round((r.End - r.Start) * fps))
				rec["frames"] = len(got)
				if d := len(got) - wantFrames; d < -1 || d > 1 {
					t.Errorf("%g-%g: %d frames, want %d (±1)", r.Start, r.End, len(got), wantFrames)
				}
				// The pictures must be the source's own, in order, from the cut
				// point. Lossy edges differ a little from the source; a wrong
				// frame, or a frame early or late, differs a lot.
				min, n, err := minPSNR(dst, src, r.Start, r.End-r.Start, dir)
				if err != nil {
					t.Errorf("%g-%g: %v", r.Start, r.End, err)
					continue
				}
				rec["psnr_floor_ok"] = min >= minFramePSNR
				record(key, rec)
				if min < minFramePSNR {
					t.Errorf("%g-%g: worst frame is %.1f dB from the source (floor %d dB over %d frames): the cut is not the picture it should be", r.Start, r.End, min, minFramePSNR, n)
				}
				_ = os.Remove(dst)
			}
		})
	}
}

// minFramePSNR separates "re-encoded at crf 22" (well above) from "wrong
// frame" (testsrc2 changes every frame; well below).
const minFramePSNR = 30

// refusalKind names why a cut was refused, in words that do not depend on the
// ffmpeg wording so a comparison reads as a change in behaviour.
func refusalKind(err error) string {
	switch {
	case errors.Is(err, smartcut.ErrVerificationFailed):
		return "verification failed"
	case errors.Is(err, smartcut.ErrNothingToCopy):
		return "nothing to copy"
	}
	return "error"
}
