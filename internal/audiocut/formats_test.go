package audiocut

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

func tagwriteRating(path string, stars int) error {
	return tagwrite.Write(path, tagwrite.Fields{Rating: &stars})
}

func tagwriteReadRating(path string) (string, error) { return tagwrite.ReadRating(path) }

// Stage 3 (TC-0249): each format's own measurement. The signal is a sweep, not a
// tone, so a wrong alignment cannot hide behind the signal's periodicity.

const sweep = "aevalsrc=0.5*sin(2*PI*(300*t+400*t*t)):s=44100:d=20"

// synthFmt makes a 20 s stereo file of the sweep with a title, an artist and, for
// mp3 and flac, a cover.
func synthFmt(t *testing.T, dir, ext string, codec ...string) string {
	t.Helper()
	cover := filepath.Join(dir, "cover.jpg")
	run(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", cover)
	path := filepath.Join(dir, "src"+ext)
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", sweep, "-ac", "2"}
	withCover := ext == ".mp3" || ext == ".flac"
	if withCover {
		args = append(args, "-i", cover, "-map", "0:a", "-map", "1:v", "-c:v", "mjpeg", "-disposition:v", "attached_pic")
	}
	args = append(args, codec...)
	args = append(args, "-metadata", "title=Sweep", "-metadata", "artist=Synth", path)
	run(t, "ffmpeg", args...)
	return path
}

// sameAudio compares the decoded cut with the source from sample off, over n
// samples, and returns the worst difference.
func sameAudio(got, full []float32, off, n int) float64 {
	if n > len(got) {
		n = len(got)
	}
	var worst float64
	for i := 0; i < n; i++ {
		if d := math.Abs(float64(got[i] - full[off+i])); d > worst {
			worst = d
		}
	}
	return worst
}

func cutTo(t *testing.T, src, dst string, start, end float64) {
	t.Helper()
	if err := Write(context.Background(), src, dst, Range{Start: start, End: end}, nil); err != nil {
		t.Fatalf("cut %v to %v: %v", start, end, err)
	}
}

// tags is the title and artist, in a fixed order (a container may list them either way).
func tags(t *testing.T, path string) string {
	title := probe(t, path, "-show_entries", "format_tags=title", "-of", "csv=p=0")
	artist := probe(t, path, "-show_entries", "format_tags=artist", "-of", "csv=p=0")
	return title + "," + artist
}

// TestMP3CutIsSampleExactAtTheStart is the priming measurement for mp3: the
// first decoded samples of the cut equal the source's, where a plain ffmpeg copy
// is wrong for ~1700 of them.
func TestMP3CutIsSampleExactAtTheStart(t *testing.T) {
	need(t)
	dir := t.TempDir()
	for name, codec := range map[string][]string{
		"cbr192": {"-c:a", "libmp3lame", "-b:a", "192k"},
		"vbr":    {"-c:a", "libmp3lame", "-q:a", "2"},
		"low64":  {"-c:a", "libmp3lame", "-b:a", "64k"},
		"mono32": {"-c:a", "libmp3lame", "-b:a", "32k", "-ac", "1", "-ar", "22050"},
	} {
		t.Run(name, func(t *testing.T) {
			sub := filepath.Join(dir, name)
			os.Mkdir(sub, 0o755)
			src := synthFmt(t, sub, ".mp3", codec...)
			sr := 44100
			if name == "mono32" {
				sr = 22050
			}
			full := pcmRate(t, src, sr)
			for _, start := range []float64{0, 0.3, 3.3, 11.77, 19.0} {
				end := math.Min(start+5.55, 20)
				dst := filepath.Join(sub, "cut.mp3")
				cutTo(t, src, dst, start, end)
				got := pcmRate(t, dst, sr)
				off := int(math.Round(start * float64(sr)))
				if worst := sameAudio(got, full, off, 8192); worst > 1e-4 {
					t.Errorf("start %v: first samples differ from the source by up to %.4f (a click or a shift)", start, worst)
				}
				// The end: the header's padding trims the last frame, and a
				// player that ignores it is at most one frame late.
				want := end - start
				length := float64(len(got)) / float64(sr)
				if math.Abs(length-want) > 0.0015 {
					t.Errorf("start %v: decodes to %.4fs, want %.4fs", start, length, want)
				}
				if d := durationOf(t, dst); math.Abs(d-want) > 0.0015 {
					t.Errorf("start %v: ffprobe says %.4fs, want %.4fs", start, d, want)
				}
			}
		})
	}
}

// pcmRate decodes at the given rate (the decoder keeps the file's own).
func pcmRate(t *testing.T, path string, sr int) []float32 {
	t.Helper()
	out := run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:a:0", "-f", "f32le", "-ac", "1", "-ar", strconv.Itoa(sr), "-")
	s := make([]float32, len(out)/4)
	for i := range s {
		s[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[i*4:]))
	}
	return s
}

func durationOf(t *testing.T, path string) float64 {
	t.Helper()
	d, err := strconv.ParseFloat(probe(t, path, "-show_entries", "format=duration", "-of", "csv=p=0"), 64)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestMP3CutHeaderAndTags checks the quirks: the Xing/Info frame count and byte
// count match the frames that follow, the ID3v2 tag (title, artist, cover) is
// the source's, and a stale TLEN is gone.
func TestMP3CutHeaderAndTags(t *testing.T) {
	need(t)
	dir := t.TempDir()
	src := synthFmt(t, dir, ".mp3", "-c:a", "libmp3lame", "-b:a", "192k", "-metadata", "TLEN=20000")
	dst := filepath.Join(dir, "cut.mp3")
	cutTo(t, src, dst, 3.3, 8.85)

	if got := tags(t, dst); got != "Sweep,Synth" {
		t.Errorf("tags = %q", got)
	}
	if got := probe(t, dst, "-show_entries", "stream=codec_name", "-of", "csv=p=0"); got != "mp3\nmjpeg" {
		t.Errorf("streams = %q, want the audio and the cover", got)
	}
	m, err := scanMP3(dst)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dst)
	i := bytes.Index(b, []byte("Info"))
	if i < 0 {
		t.Fatal("no Info frame")
	}
	if frames := int(binary.BigEndian.Uint32(b[i+8:])); frames != len(m.frames) {
		t.Errorf("Info says %d frames, the file holds %d", frames, len(m.frames))
	}
	last := m.frames[len(m.frames)-1]
	if size := int64(binary.BigEndian.Uint32(b[i+12:])); size != last.off+int64(last.size)-m.id3 {
		t.Errorf("Info says %d bytes, the audio is %d", size, last.off+int64(last.size)-m.id3)
	}
	if bytes.Contains(b[:m.id3], []byte("TLEN")) {
		t.Error("a TLEN frame survived the cut")
	}
}

func TestMP3CutKeepsRating(t *testing.T) {
	need(t)
	dir := t.TempDir()
	src := synthFmt(t, dir, ".mp3", "-c:a", "libmp3lame", "-b:a", "192k")
	if !setRating(t, src, 4) {
		t.Skip("cannot write a rating here (kid3-cli?)")
	}
	dst := filepath.Join(dir, "cut.mp3")
	cutTo(t, src, dst, 2, 6)
	if got := readRating(t, dst); got == "" || got != readRating(t, src) {
		t.Errorf("rating after the cut = %q, source %q", got, readRating(t, src))
	}
}

// TestFLACCutIsSampleExact: a re-encoded FLAC is bit-exact PCM, exact at both
// ends, with a STREAMINFO that says what the file holds, and 16 and 24 bit alike.
func TestFLACCutIsSampleExact(t *testing.T) {
	need(t)
	dir := t.TempDir()
	for name, codec := range map[string][]string{
		"16bit": {"-c:a", "flac", "-sample_fmt", "s16"},
		"24bit": {"-c:a", "flac", "-sample_fmt", "s32", "-bits_per_raw_sample", "24"},
	} {
		t.Run(name, func(t *testing.T) {
			sub := filepath.Join(dir, name)
			os.Mkdir(sub, 0o755)
			src := synthFmt(t, sub, ".flac", codec...)
			full := pcm(t, src)
			bits := probe(t, src, "-show_entries", "stream=bits_per_raw_sample", "-of", "csv=p=0")
			for _, start := range []float64{0, 3.3, 11.77} {
				end := start + 5.55
				dst := filepath.Join(sub, "cut.flac")
				cutTo(t, src, dst, start, end)
				got := pcm(t, dst)
				if worst := sameAudio(got, full, int(math.Round(start*sampleRate)), len(got)); worst != 0 {
					t.Errorf("start %v: differs from the source by %v", start, worst)
				}
				if len(got) != int(math.Round(5.55*sampleRate)) {
					t.Errorf("start %v: %d samples, want %d", start, len(got), int(math.Round(5.55*sampleRate)))
				}
				if d := durationOf(t, dst); math.Abs(d-5.55) > 1e-6 {
					t.Errorf("start %v: STREAMINFO says %.6fs, want 5.55", start, d)
				}
				if b := probe(t, dst, "-show_entries", "stream=bits_per_raw_sample", "-of", "csv=p=0"); b != bits {
					t.Errorf("bit depth %q, source %q", b, bits)
				}
			}
			dst := filepath.Join(sub, "cut.flac")
			if got := tags(t, dst); got != "Sweep,Synth" {
				t.Errorf("tags = %q", got)
			}
			if got := probe(t, dst, "-show_entries", "stream=codec_name", "-of", "csv=p=0"); got != "flac\nmjpeg" {
				t.Errorf("streams = %q, want the audio and the cover", got)
			}
		})
	}
}

func TestFLACCutKeepsRating(t *testing.T) {
	need(t)
	dir := t.TempDir()
	src := synthFmt(t, dir, ".flac", "-c:a", "flac")
	if !setRating(t, src, 4) {
		t.Skip("cannot write a rating here (kid3-cli?)")
	}
	dst := filepath.Join(dir, "cut.flac")
	cutTo(t, src, dst, 2, 6)
	if got := readRating(t, dst); got == "" || got != readRating(t, src) {
		t.Errorf("rating after the cut = %q, source %q", got, readRating(t, src))
	}
}

// TestWAVCutIsSampleExact: the start and the end, the RIFF and data sizes, and
// the bit depth, for 16, 24 bit and float.
func TestWAVCutIsSampleExact(t *testing.T) {
	need(t)
	dir := t.TempDir()
	for _, codec := range []string{"pcm_s16le", "pcm_s24le", "pcm_f32le"} {
		t.Run(codec, func(t *testing.T) {
			sub := filepath.Join(dir, codec)
			os.Mkdir(sub, 0o755)
			src := synthFmt(t, sub, ".wav", "-c:a", codec)
			full := pcm(t, src)
			dst := filepath.Join(sub, "cut.wav")
			cutTo(t, src, dst, 3.3, 8.85)
			got := pcm(t, dst)
			if worst := sameAudio(got, full, int(math.Round(3.3*sampleRate)), len(got)); worst != 0 {
				t.Errorf("differs from the source by %v", worst)
			}
			if want := int(math.Round(5.55 * sampleRate)); len(got) != want {
				t.Errorf("%d samples, want %d", len(got), want)
			}
			if c := probe(t, dst, "-show_entries", "stream=codec_name", "-of", "csv=p=0"); c != codec {
				t.Errorf("codec %q, want %q", c, codec)
			}
			b, _ := os.ReadFile(dst)
			if riff := int(binary.LittleEndian.Uint32(b[4:])); riff != len(b)-8 {
				t.Errorf("RIFF size %d, file is %d bytes", riff, len(b))
			}
			i := bytes.Index(b, []byte("data"))
			if data := int(binary.LittleEndian.Uint32(b[i+4:])); i+8+data != len(b) {
				t.Errorf("data chunk says %d bytes, %d follow", data, len(b)-i-8)
			}
			if got := tags(t, dst); got != "Sweep,Synth" {
				t.Errorf("tags = %q", got)
			}
		})
	}
}

func TestRefusalsAndNotes(t *testing.T) {
	for _, p := range []string{"a.opus", "a.ogg", "a.oga"} {
		if Supported(p) || !strings.Contains(Refusal(p), "Opus, Vorbis") {
			t.Errorf("%s: supported=%v refusal=%q", p, Supported(p), Refusal(p))
		}
	}
	if Refusal("a.mp3") != "" || !strings.Contains(Refusal("a.aac"), ".m4a, .mp3, .flac, .wav") {
		t.Errorf("refusals: %q, %q", Refusal("a.mp3"), Refusal("a.aac"))
	}
	if !strings.Contains(Note("a.flac"), "sample") || !strings.Contains(Note("a.wav"), "sample") || strings.Contains(Note("a.mp3"), "to the sample") {
		t.Error("notes do not distinguish the exact formats")
	}
}

func setRating(t *testing.T, path string, stars int) bool {
	t.Helper()
	return tagwriteRating(path, stars) == nil
}

func readRating(t *testing.T, path string) string {
	t.Helper()
	v, err := tagwriteReadRating(path)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
