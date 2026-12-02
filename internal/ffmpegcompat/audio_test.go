package ffmpegcompat

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/waveform"
)

// The audio tests use one signal: a 440 Hz tone that is loud for 3 s, silent for
// 3 s and quiet for 4 s (amplitudes 0.9, 0 and 0.2). Where the loudness changes
// is easy to read back from any container and codec, so a decoder that drops,
// delays or rescales audio shows up as a wrong shape.

const toneExpr = `aevalsrc=if(lt(t\,3)\,0.9\,if(lt(t\,6)\,0\,0.2))*sin(2*PI*440*t):s=44100:d=10`

// toneRegion is where in a 10 s file each part sits, as a fraction of its length,
// kept away from the edges because lossy codecs smear a step by a frame or two.
var toneRegion = map[string][2]float64{"loud": {0.05, 0.25}, "silent": {0.35, 0.55}, "quiet": {0.65, 0.95}}

type tone struct {
	name  string
	args  []string // encoder arguments for the audio
	pre   []string // extra input arguments (a cover, ...)
	tags  bool     // carries title and artist
	cover bool
	bps   int // bit rate the source is encoded at (0: lossless or n/a)
	video bool
	// tagGap: a known gap, the title and artist do not survive a capped copy.
	// Ogg keeps them on the stream, and the server's -map_metadata 0 carries the
	// file's own tags only, so the artist is lost and the title is left as a track name.
	tagGap bool
}

var tones = []tone{
	{name: "mp3-320.mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "320k"}, tags: true, bps: 320},
	{name: "mp3-320-cover.mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "320k"}, tags: true, cover: true, bps: 320},
	{name: "mp3-mono-256.mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "256k", "-ac", "1"}, tags: true, bps: 256},
	{name: "m4a-256.m4a", args: []string{"-c:a", "aac", "-b:a", "256k"}, tags: true, bps: 256},
	{name: "flac.flac", args: []string{"-c:a", "flac"}, tags: true},
	{name: "flac-51.flac", args: []string{"-c:a", "flac", "-ac", "6"}, tags: true},
	{name: "wav.wav", args: []string{"-c:a", "pcm_s16le"}},
	{name: "opus-192.opus", args: []string{"-c:a", "libopus", "-b:a", "192k"}, tags: true, bps: 192, tagGap: true},
	{name: "vorbis.ogg", args: []string{"-c:a", "libvorbis", "-q:a", "8"}, tags: true},
	{name: "low-64.mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "64k"}, tags: true, bps: 64},
}

func (a tone) make(dir string, coverJPG string) error {
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", toneExpr, "-ac", "2"}
	if a.video {
		args = append(args, "-f", "lavfi", "-i", "smptebars=size=256x144:rate=25:duration=10", "-map", "1:v", "-map", "0:a", "-c:v", "libx264", "-pix_fmt", "yuv420p")
	}
	if a.cover {
		args = append(args, "-i", coverJPG, "-map", "0:a", "-map", "1:v", "-c:v", "mjpeg", "-disposition:v", "attached_pic")
	}
	args = append(args, a.args...)
	if a.tags {
		args = append(args, "-metadata", "title=A Title", "-metadata", "artist=An Artist")
	}
	args = append(args, "-t", "10", filepath.Join(dir, a.name))
	if o, err := ffmpeg(args...); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(o))
	}
	return nil
}

// regionMeans reads a peak envelope into the mean level of each tone region.
func regionMeans(peaks []byte) map[string]float64 {
	out := map[string]float64{}
	for name, r := range toneRegion {
		lo, hi := int(r[0]*float64(len(peaks))), int(r[1]*float64(len(peaks)))
		if hi <= lo {
			continue
		}
		var sum float64
		for _, p := range peaks[lo:hi] {
			sum += float64(p)
		}
		out[name] = sum / float64(hi-lo)
	}
	return out
}

// toneShape says whether a set of region levels is the loud/silent/quiet pattern.
func toneShape(m map[string]float64) string {
	if m["loud"] < 20 {
		return fmt.Sprintf("the loud part is %.0f", m["loud"])
	}
	if m["silent"] > m["loud"]/10 {
		return fmt.Sprintf("the silent part is %.0f against a loud %.0f", m["silent"], m["loud"])
	}
	// 0.9 against 0.2 is 4.5 : 1.
	if r := m["loud"] / math.Max(m["quiet"], 0.001); r < 3 || r > 7 {
		return fmt.Sprintf("loud to quiet is %.1f : 1, want about 4.5 : 1", r)
	}
	return ""
}

func makeCover(dir string) string {
	p := filepath.Join(dir, ".cover.jpg")
	ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", "smptebars=size=300x300:rate=1:duration=1", "-frames:v", "1", p)
	return p
}

func TestWaveform(t *testing.T) {
	requireFFmpeg(t)
	made := map[string]bool{}
	api := newAPI(t, config.Library{Type: config.MediaTypeAudio}, func(dir string) {
		cover := makeCover(dir)
		for _, a := range tones {
			if err := a.make(dir, cover); err != nil {
				t.Logf("%s not made here: %v", a.name, err)
				continue
			}
			made[a.name] = true
		}
		os.Remove(cover)
		// Two audio tracks: the waveform is the first.
		if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", toneExpr, "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-map", "0:a", "-map", "1:a",
			"-c:a", "aac", "-t", "10", filepath.Join(dir, "two-tracks.m4a")); err == nil {
			made["two-tracks.m4a"] = true
		} else {
			t.Logf("two-tracks: %s", o)
		}
	})
	names := []string{}
	for n := range made {
		names = append(names, n)
	}
	for _, n := range names {
		n := n
		t.Run(n, func(t *testing.T) {
			if _, ok := api.idsByPath[n]; !ok {
				t.Skip("not indexed as audio here")
			}
			t.Parallel()
			id := api.id(n)
			rec := map[string]any{"kind": "waveform", "source": n}
			for _, buckets := range []int{200, 2000} {
				path := fmt.Sprintf("/api/files/%s/waveform?buckets=%d", id, buckets)
				code, _, body := api.get(path)
				for i := 0; code == 202 && i < 300; i++ {
					sleepMS(100)
					code, _, body = api.get(path)
				}
				if code != 200 {
					t.Errorf("buckets=%d: status %d: %s", buckets, code, body)
					continue
				}
				var r struct{ Peaks []byte }
				if err := json.Unmarshal(body, &r); err != nil {
					t.Fatal(err)
				}
				if len(r.Peaks) == 0 || len(r.Peaks) > buckets {
					t.Errorf("buckets=%d gave %d peaks", buckets, len(r.Peaks))
					continue
				}
				if len(r.Peaks) < buckets/4 {
					t.Errorf("buckets=%d gave only %d peaks", buckets, len(r.Peaks))
				}
				m := regionMeans(r.Peaks)
				if msg := toneShape(m); msg != "" {
					t.Errorf("buckets=%d: %s", buckets, msg)
				}
				rec[fmt.Sprintf("shape_ok_%d", buckets)] = toneShape(m) == ""
			}
			record("waveform "+n, rec)
		})
	}
	t.Run("refusals", func(t *testing.T) {
		id := api.id("wav.wav")
		for _, q := range []string{"buckets=0", "buckets=abc", "buckets=999999"} {
			if code, _, _ := api.get("/api/files/" + id + "/waveform?" + q); code != 400 {
				t.Errorf("%s: status %d, want 400", q, code)
			}
		}
	})
}

func sleepMS(n int) { time.Sleep(time.Duration(n) * time.Millisecond) }

// A video's waveform is its first audio track, whatever the container.
func TestWaveformVideo(t *testing.T) {
	requireFFmpeg(t)
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, c := range []struct{ name, v, a string }{{"a.mp4", "libx264", "aac"}, {"b.mkv", "libx264", "ac3"}, {"c.avi", "mpeg4", "mp3"}} {
			if o, err := ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", toneExpr, "-f", "lavfi", "-i", "smptebars=size=256x144:rate=25:duration=10",
				"-map", "1:v", "-map", "0:a", "-c:v", c.v, "-pix_fmt", "yuv420p", "-c:a", c.a, "-t", "10", filepath.Join(dir, c.name)); err != nil {
				t.Logf("%s not made: %s", c.name, o)
			}
		}
	})
	for _, n := range []string{"a.mp4", "b.mkv", "c.avi"} {
		if _, ok := api.idsByPath[n]; !ok {
			continue
		}
		path := "/api/files/" + api.id(n) + "/waveform?buckets=400"
		code, _, body := api.get(path)
		for i := 0; code == 202 && i < 300; i++ {
			sleepMS(100)
			code, _, body = api.get(path)
		}
		var r struct{ Peaks []byte }
		json.Unmarshal(body, &r)
		msg := toneShape(regionMeans(r.Peaks))
		record("waveform video "+n, map[string]any{"kind": "waveform-video", "source": n, "status": code, "shape_ok": msg == ""})
		if code != 200 || msg != "" {
			t.Errorf("%s: status %d, %s", n, code, msg)
		}
	}
}

// A file with no audio stream has no waveform: refused before ffmpeg runs.
func TestWaveformNoAudio(t *testing.T) {
	requireFFmpeg(t)
	api := newAPI(t, config.Library{}, func(dir string) {
		ffmpeg("-v", "error", "-y", "-f", "lavfi", "-i", "smptebars=size=256x144:rate=25:duration=3", "-c:v", "libx264", "-pix_fmt", "yuv420p", filepath.Join(dir, "silent.mp4"))
	})
	code, _, _ := api.get("/api/files/" + api.id("silent.mp4") + "/waveform")
	record("waveform no-audio", map[string]any{"kind": "waveform-none", "status": code})
	if code != 404 {
		t.Errorf("status %d, want 404", code)
	}
}

// probeAudio reads the output file's codec, channels, sample rate, tags and
// whether it has a picture stream.
func probeAudio(path string) (codec string, channels, rate int, tags map[string]string, hasVideo bool, err error) {
	out, e := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type,codec_name,channels,sample_rate:format_tags", "-of", "json", path).Output()
	if e != nil {
		return "", 0, 0, nil, false, e
	}
	var j struct {
		Streams []struct {
			Type, Codec string
			Channels    int
			Rate        string
		} `json:"-"`
		Raw []struct {
			CodecType  string `json:"codec_type"`
			CodecName  string `json:"codec_name"`
			Channels   int    `json:"channels"`
			SampleRate string `json:"sample_rate"`
		} `json:"streams"`
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if e := json.Unmarshal(out, &j); e != nil {
		return "", 0, 0, nil, false, e
	}
	tags = map[string]string{}
	for k, v := range j.Format.Tags {
		tags[strings.ToLower(k)] = v
	}
	for _, s := range j.Raw {
		switch s.CodecType {
		case "audio":
			codec, channels = s.CodecName, s.Channels
			rate, _ = strconv.Atoi(s.SampleRate)
		case "video":
			hasVideo = true
		}
	}
	return
}

// TestCappedAudio asks for each source at a sync bitrate cap: AAC in a
// fragmented MP4 that plays, is the right length and shape, keeps the tags and
// stays under the cap; a file already under the cap comes back as it was.
func TestCappedAudio(t *testing.T) {
	requireFFmpeg(t)
	made := map[string]tone{}
	api := newAPI(t, config.Library{Type: config.MediaTypeAudio}, func(dir string) {
		cover := makeCover(dir)
		for _, a := range tones {
			if a.video {
				continue
			}
			if err := a.make(dir, cover); err != nil {
				t.Logf("%s not made here: %v", a.name, err)
				continue
			}
			made[a.name] = a
		}
		os.Remove(cover)
	})
	for _, a := range tones {
		a := a
		if _, ok := made[a.name]; !ok {
			continue
		}
		for _, cap := range []string{"96k", "128k", "192k"} {
			cap := cap
			t.Run(a.name+"/"+cap, func(t *testing.T) {
				t.Parallel()
				id := api.id(a.name)
				capBps, _ := strconv.Atoi(strings.TrimSuffix(cap, "k"))
				rec := map[string]any{"kind": "capped-audio", "source": a.name, "cap": cap}
				code, ct, body := api.get("/api/files/" + id + "/stream?max_bitrate=" + cap + "&download=1")
				if code != 200 {
					record("capped-audio "+a.name+" "+cap, rec)
					t.Fatalf("status %d: %.200s", code, body)
				}
				src, _ := os.ReadFile(filepath.Join(api.lib.Path, a.name))
				// Already at or under the cap (within the server's 5% tolerance): the original bytes.
				if f := api.record(a.name); f.Audio != nil && f.Audio.Bitrate > 0 && f.Audio.Bitrate*100 <= int64(capBps)*1000*105 {
					rec["original_bytes"] = string(body) == string(src)
					record("capped-audio "+a.name+" "+cap, rec)
					if string(body) != string(src) {
						t.Errorf("under the cap, but the server did not return the file as it was")
					}
					return
				}
				if !strings.Contains(ct, "audio/mp4") {
					t.Errorf("type %q, want audio/mp4", ct)
				}
				out := writeTemp(t.TempDir(), "out.m4a", body)
				codec, channels, rate, tags, hasVideo, err := probeAudio(out)
				if err != nil {
					t.Fatal(err)
				}
				rec["codec"], rec["channels"] = codec, channels
				if codec != "aac" {
					t.Errorf("codec %q, want aac", codec)
				}
				if hasVideo {
					t.Errorf("the output carries the cover picture as a stream")
				}
				_, wantCh, wantRate, _, _, _ := probeAudio(filepath.Join(api.lib.Path, a.name))
				if channels != wantCh || rate != wantRate {
					t.Errorf("%d ch %d Hz from a source of %d ch %d Hz", channels, rate, wantCh, wantRate)
				}
				kept := tags["title"] == "A Title" && tags["artist"] == "An Artist"
				rec["tags_kept"] = kept
				switch {
				case a.tags && a.tagGap && kept:
					t.Errorf("%s is pinned as losing its tags in a capped copy, but kept them: unpin it", a.name)
				case a.tags && !a.tagGap && !kept:
					t.Errorf("tags lost: %v", tags)
				}
				// Whole and decodable.
				if w, _ := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", out, "-f", "null", "-").CombinedOutput(); len(strings.TrimSpace(string(w))) > 0 {
					t.Errorf("decode errors: %s", w)
				}
				srcDur := duration(filepath.Join(api.lib.Path, a.name))
				dur := duration(out)
				rec["duration_ok"] = math.Abs(dur-srcDur) < 0.15
				if math.Abs(dur-srcDur) > 0.15 {
					t.Errorf("%.2f s from a %.2f s source", dur, srcDur)
				}
				bps := float64(len(body)) * 8 / dur / 1000
				rec["under_cap"] = bps <= float64(capBps)*1.15
				if bps > float64(capBps)*1.15 {
					t.Errorf("%.0f kbps is over the %s cap", bps, cap)
				}
				// The shape of the sound survived.
				peaks, err := waveform.Peaks(contextBG(), out, 400)
				if err != nil {
					t.Fatal(err)
				}
				m := regionMeans(peaks)
				rec["shape_ok"] = toneShape(m) == ""
				if msg := toneShape(m); msg != "" {
					t.Errorf("%s", msg)
				}
				if cd := resp(api, id, cap); cd != "" && !strings.HasSuffix(cd, `.m4a"`) && !strings.Contains(cd, ".m4a") {
					t.Errorf("download name %q does not end in .m4a", cd)
				}
				record("capped-audio "+a.name+" "+cap, rec)
			})
		}
	}
	t.Run("refusals", func(t *testing.T) {
		id := api.id("mp3-320.mp3")
		if code, _, _ := api.get("/api/files/" + id + "/stream?max_bitrate=64k"); code != 400 {
			t.Errorf("an unknown cap gave %d, want 400", code)
		}
	})
}

// resp is the Content-Disposition of a capped download.
func resp(a *api, id, cap string) string {
	req := httptest.NewRequest("GET", "/api/files/"+id+"/stream?max_bitrate="+cap+"&download=1", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec.Header().Get("Content-Disposition")
}

// A capped request for a video is refused: the cap is for audio.
func TestCappedAudioRefusesVideo(t *testing.T) {
	requireFFmpeg(t)
	api := newAPI(t, config.Library{}, func(dir string) {
		editSource(dir, "v.mp4", "-c:v", "libx264", "-c:a", "aac")
	})
	code, _, _ := api.get("/api/files/" + api.id("v.mp4") + "/stream?max_bitrate=128k")
	if code != 400 {
		t.Errorf("status %d, want 400", code)
	}
}

// vsrc makes a short test-card video in the shape named.
type vsrc struct {
	name string
	args []string // video and audio encoder arguments
	size string
	secs int
}

var vsrcs = []vsrc{
	{name: "h264.mp4", args: []string{"-c:v", "libx264", "-c:a", "aac"}},
	{name: "h264-10bit.mp4", args: []string{"-c:v", "libx264", "-pix_fmt", "yuv420p10le", "-c:a", "aac"}},
	{name: "h264-422.mp4", args: []string{"-c:v", "libx264", "-pix_fmt", "yuv422p", "-c:a", "aac"}},
	{name: "hevc.mp4", args: []string{"-c:v", "libx265", "-tag:v", "hvc1", "-c:a", "aac"}},
	{name: "mpeg4.avi", args: []string{"-c:v", "mpeg4", "-c:a", "mp3"}},
	{name: "h264-ac3.mkv", args: []string{"-c:v", "libx264", "-c:a", "ac3"}},
	{name: "h264-51.mp4", args: []string{"-c:v", "libx264", "-c:a", "aac", "-ac", "6"}},
	{name: "h264-noaudio.mp4", args: []string{"-c:v", "libx264", "-an"}},
	{name: "hevc-1440p.mp4", args: []string{"-c:v", "libx265", "-tag:v", "hvc1", "-c:a", "aac"}, size: "2560x1440", secs: 3},
}

func (v vsrc) make(dir string) error {
	size, secs := v.size, v.secs
	if size == "" {
		size = "256x144"
	}
	if secs == 0 {
		secs = 10
	}
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", fmt.Sprintf("smptebars=size=%s:rate=25:duration=%d", size, secs),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", secs), "-pix_fmt", "yuv420p"}
	args = append(args, v.args...)
	args = append(args, "-t", strconv.Itoa(secs), filepath.Join(dir, v.name))
	if o, err := ffmpeg(args...); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(o))
	}
	return nil
}

// TestTranscodeDownload asks for each video as a download rendition
// (?transcode=video): an MP4 that plays, the right length, no extra streams, and
// the same picture. The 1440p source must come out within the size limit.
func TestTranscodeDownload(t *testing.T) {
	requireFFmpeg(t)
	made := map[string]vsrc{}
	api := newAPI(t, config.Library{}, func(dir string) {
		for _, v := range vsrcs {
			if err := v.make(dir); err != nil {
				t.Logf("%s not made here: %v", v.name, err)
				continue
			}
			made[v.name] = v
		}
	})
	for _, v := range vsrcs {
		v := v
		if _, ok := made[v.name]; !ok {
			continue
		}
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(api.lib.Path, v.name)
			rec := map[string]any{"kind": "transcode-download", "source": v.name}
			code, ct, body := api.get("/api/files/" + api.id(v.name) + "/stream?transcode=video")
			if code != 200 {
				record("transcode-download "+v.name, rec)
				t.Fatalf("status %d: %.200s", code, body)
			}
			if !strings.Contains(ct, "mp4") {
				t.Errorf("type %q", ct)
			}
			out := writeTemp(t.TempDir(), "out.mp4", body)
			vc, ac := probeField(out, "v:0", "codec_name"), probeField(out, "a:0", "codec_name")
			rec["video"], rec["audio"] = vc, ac
			rec["pix_fmt"] = probeField(out, "v:0", "pix_fmt")
			counts, _ := streamCounts(out)
			if counts["subtitle"] != 0 || counts["data"] != 0 || counts["video"] != 1 {
				t.Errorf("streams %v, want one video and at most one audio", counts)
			}
			if v.name == "h264-noaudio.mp4" && counts["audio"] != 0 {
				t.Errorf("a file with no audio gained one: %v", counts)
			} else if v.name != "h264-noaudio.mp4" && counts["audio"] != 1 {
				t.Errorf("audio streams %d, want 1", counts["audio"])
			}
			if w, _ := decodeWarnings(out); w != "" {
				t.Errorf("decode warnings: %s", w)
			}
			srcDur := duration(src)
			rec["duration_ok"] = math.Abs(duration(out)-srcDur) < 0.3
			if math.Abs(duration(out)-srcDur) > 0.3 {
				t.Errorf("%.2f s from a %.2f s source", duration(out), srcDur)
			}
			w, h, _ := frameSize(out)
			rec["width"], rec["height"] = w, h
			if v.size == "" {
				// Same size, so the picture can be compared.
				_, mean, n, err := psnrOnTimeline(out, src, 0, srcDur)
				if err != nil {
					t.Fatal(err)
				}
				rec["picture_ok"] = mean >= 28
				if mean < 28 {
					t.Errorf("the picture is %.1f dB from the source over %d frames", mean, n)
				}
			} else if w > 1920 || h > 1080 {
				t.Errorf("%dx%d is over the size limit", w, h)
			}
			record("transcode-download "+v.name, rec)
		})
	}
}
