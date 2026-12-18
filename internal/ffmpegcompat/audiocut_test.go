package ffmpegcompat

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/audiocut"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// The audio cutter's per-format matrix (TC-0249): a tone that is loud for 3 s,
// silent for 3 s and quiet for 4 s is cut from 2.0 to 8.0 s, so the result is 1 s
// loud, 3 s silent, 2 s quiet. Each format also has to keep its tags, its cover
// and its rating, and has a quirk of its own that internal/audiocut's package
// comment explains: m4a and mp3 are stream copies primed for the decoder
// (mp3 by hand, its Xing/Info frame counted), flac and wav are re-encoded to the
// same codec so the header (STREAMINFO, the RIFF sizes) tells the truth.

type cutCase struct {
	name   string
	ext    string
	args   []string
	cover  bool
	exact  bool    // sample-exact at the end; otherwise up to slack late
	slack  float64 // seconds the end may run late for a copy
	rating bool    // a rating can be written and must survive
	stream string  // codec_name of the audio stream
}

var cutCases = []cutCase{
	{name: "m4a", ext: ".m4a", args: []string{"-c:a", "aac", "-b:a", "192k"}, cover: true, slack: 0.0235, rating: true, stream: "aac"},
	{name: "mp3-cbr", ext: ".mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "192k"}, cover: true, slack: 0.0015, rating: true, stream: "mp3"},
	{name: "mp3-vbr", ext: ".mp3", args: []string{"-c:a", "libmp3lame", "-q:a", "2"}, cover: true, slack: 0.0015, rating: true, stream: "mp3"},
	{name: "mp3-mono-22k", ext: ".mp3", args: []string{"-c:a", "libmp3lame", "-b:a", "48k", "-ac", "1", "-ar", "22050"}, slack: 0.0015, stream: "mp3"},
	{name: "flac-16", ext: ".flac", args: []string{"-c:a", "flac", "-sample_fmt", "s16"}, cover: true, exact: true, rating: true, stream: "flac"},
	{name: "flac-24", ext: ".flac", args: []string{"-c:a", "flac", "-sample_fmt", "s32", "-bits_per_raw_sample", "24"}, exact: true, stream: "flac"},
	{name: "wav-16", ext: ".wav", args: []string{"-c:a", "pcm_s16le"}, exact: true, stream: "pcm_s16le"},
	{name: "wav-24", ext: ".wav", args: []string{"-c:a", "pcm_s24le"}, exact: true, stream: "pcm_s24le"},
}

// rms is the root-mean-square level of mono samples between two times.
func rms(s []float32, rate int, from, to float64) float64 {
	a, b := int(from*float64(rate)), int(to*float64(rate))
	if b > len(s) {
		b = len(s)
	}
	var sum float64
	for _, v := range s[a:b] {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(b-a))
}

func decodeMono(path string, rate int) ([]float32, error) {
	out, err := runTool(false, "ffmpeg", "-nostdin", "-v", "error", "-i", path, "-map", "0:a:0", "-f", "f32le", "-ac", "1", "-ar", fmt.Sprint(rate), "-")
	if err != nil {
		return nil, err
	}
	s := make([]float32, len(out)/4)
	for i := range s {
		s[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[i*4:]))
	}
	return s, nil
}

func TestAudioCutFormats(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	cover := makeCover(dir)
	for _, c := range cutCases {
		t.Run(c.name, func(t *testing.T) {
			src := filepath.Join(dir, c.name+"-src"+c.ext)
			args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", toneExpr, "-ac", "2"}
			if c.cover {
				args = append(args, "-i", cover, "-map", "0:a", "-map", "1:v", "-c:v", "mjpeg", "-disposition:v", "attached_pic")
			}
			args = append(args, c.args...)
			args = append(args, "-metadata", "title=A Title", "-metadata", "artist=An Artist", "-t", "10", src)
			if o, err := ffmpeg(args...); err != nil {
				t.Skipf("%s not made here: %s", c.name, strings.TrimSpace(o))
			}
			stars := 4
			haveRating := false
			if c.rating {
				if err := tagwrite.Write(src, tagwrite.Fields{Rating: &stars}); err == nil {
					haveRating = true
				} else {
					t.Logf("no rating check (kid3-cli?): %v", err)
				}
			}
			wantRating, _ := tagwrite.ReadRating(src)

			dst := filepath.Join(dir, c.name+"-cut"+c.ext)
			rec := map[string]any{"format": c.name}
			defer func() { record("audiocut "+c.name, rec) }()
			if err := audiocut.Write(context.Background(), src, dst, audiocut.Range{Start: 2, End: 8}, &stars); err != nil {
				rec["error"] = err.Error()
				t.Fatalf("cut: %v", err)
			}

			rate := 44100
			if strings.Contains(c.name, "22k") {
				rate = 22050
			}
			pcm, err := decodeMono(dst, rate)
			if err != nil {
				t.Fatalf("decoding the cut: %v", err)
			}
			length := float64(len(pcm)) / float64(rate)
			rec["length_ms"] = int(math.Round(length * 1000))
			if length < 6-0.0001 || length > 6+c.slack+0.0001 {
				t.Errorf("cut decodes to %.4f s, want 6 s (to %.4f)", length, 6+c.slack)
			}
			if c.exact && math.Abs(length-6) > 1e-6 {
				t.Errorf("a sample-exact format decodes to %.6f s", length)
			}
			if d := duration(dst); math.Abs(d-length) > 0.002 {
				t.Errorf("the header says %.4f s, the audio decodes to %.4f s", d, length)
			}

			// The shape: 1 s loud, 3 s silent, 2 s quiet, judged away from the edges.
			loud, silent, quiet := rms(pcm, rate, 0.1, 0.9), rms(pcm, rate, 1.3, 3.7), rms(pcm, rate, 4.3, 5.9)
			if silent > loud/20 || loud < 0.3 || quiet < 0.05 || quiet > loud/3 {
				t.Errorf("shape wrong: loud %.3f, silent %.3f, quiet %.3f", loud, silent, quiet)
			}
			// The loud part starts at the start: nothing before the mark leaks in
			// (the tone is loud until 3 s, so a late start would cut it short, and
			// an early one would show a quiet or silent lead-in).
			if lead := rms(pcm, rate, 0, 0.02); lead < loud*0.5 {
				t.Errorf("the first 20 ms is %.3f against a loud %.3f", lead, loud)
			}

			if got := probeField(dst, "a:0", "codec_name"); got != c.stream {
				t.Errorf("audio codec %q, want %q", got, c.stream)
			}
			tags, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags=title,artist", "-of", "default=nw=1", dst).Output()
			if !strings.Contains(string(tags), "A Title") || !strings.Contains(string(tags), "An Artist") {
				t.Errorf("tags after the cut: %q", tags)
			}
			if c.cover && probeField(dst, "v:0", "codec_name") != "mjpeg" {
				t.Error("the cover did not survive")
			}
			if haveRating {
				if got, _ := tagwrite.ReadRating(dst); got == "" || got != wantRating {
					t.Errorf("rating after the cut %q, source %q", got, wantRating)
				}
			}
			checkQuirk(t, c, src, dst, rec)
			rec["has_cover"] = c.cover
		})
	}
}

// checkQuirk is the part that differs by format.
func checkQuirk(t *testing.T, c cutCase, src, dst string, rec map[string]any) {
	t.Helper()
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	switch c.ext {
	case ".mp3":
		// The Xing/Info frame's frame count is the number of frames after it, and
		// the tag at the front is the source's ID3v2 (title and cover checked above).
		i := indexOf(b, "Info")
		if i < 0 {
			i = indexOf(b, "Xing")
		}
		if i < 0 {
			t.Fatal("no Xing/Info frame in the cut")
		}
		frames := int(binary.BigEndian.Uint32(b[i+8:]))
		// ffprobe counts packets: the Info frame is not one.
		out, _ := exec.Command("ffprobe", "-v", "error", "-count_packets", "-select_streams", "a:0", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", dst).Output()
		if got := strings.TrimSpace(string(out)); got != fmt.Sprint(frames) {
			t.Errorf("Info says %d frames, ffprobe reads %s packets", frames, got)
		}
		rec["xing_frames"] = frames
	case ".flac":
		// STREAMINFO total samples (36 bits at byte 21 of the block) is the cut's.
		if string(b[:4]) != "fLaC" {
			t.Fatal("not a flac")
		}
		total := uint64(b[21]&0x0F)<<32 | uint64(binary.BigEndian.Uint32(b[22:26]))
		rate := uint64(b[18])<<12 | uint64(b[19])<<4 | uint64(b[20])>>4
		if total != 6*rate {
			t.Errorf("STREAMINFO says %d samples, want %d", total, 6*rate)
		}
		rec["streaminfo_samples"] = total
	case ".wav":
		// Walk the chunks: they must tile the RIFF exactly, and "data" must hold
		// the cut's samples (not the source's).
		if riff := int(binary.LittleEndian.Uint32(b[4:])); riff != len(b)-8 {
			t.Errorf("RIFF size %d, the file is %d bytes", riff, len(b))
		}
		pos, data := 12, -1
		for pos+8 <= len(b) {
			n := int(binary.LittleEndian.Uint32(b[pos+4:]))
			if string(b[pos:pos+4]) == "data" {
				data = n
			}
			pos += 8 + n + n%2
		}
		if pos != len(b) && pos != len(b)+1 {
			t.Errorf("the chunks end at %d, the file at %d", pos, len(b))
		}
		if want := 6 * 44100 * map[string]int{"wav-16": 4, "wav-24": 6}[c.name]; data != want {
			t.Errorf("data chunk is %d bytes, want %d", data, want)
		}
		rec["data_bytes"] = data
	}
}

func indexOf(b []byte, s string) int { return strings.Index(string(b), s) }
