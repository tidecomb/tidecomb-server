package audiocut

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

const sampleRate = 44100

func need(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

func run(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return out
}

// synth writes a 20 s AAC m4a of two summed tones with a title, an artist and a
// cover, so a decoded copy can be compared sample for sample against it.
func synth(t *testing.T, dir string, extra ...string) string {
	t.Helper()
	cover := filepath.Join(dir, "cover.jpg")
	run(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", cover)
	path := filepath.Join(dir, "src.m4a")
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "aevalsrc=0.4*sin(2*PI*440*t)+0.3*sin(2*PI*1234*t):s=44100:d=20",
		"-i", cover}
	args = append(args, extra...)
	args = append(args, "-map", "0:a", "-map", "1:v", "-c:a", "aac", "-b:a", "128k", "-c:v", "copy",
		"-disposition:v", "attached_pic", "-metadata", "title=Tone", "-metadata", "artist=Synth", path)
	run(t, "ffmpeg", args...)
	return path
}

// pcm decodes the first audio stream to mono float samples.
func pcm(t *testing.T, path string) []float32 {
	t.Helper()
	out := run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:a:0", "-f", "f32le", "-ac", "1", "-")
	s := make([]float32, len(out)/4)
	for i := range s {
		s[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[i*4:]))
	}
	return s
}

func probe(t *testing.T, path string, args ...string) string {
	t.Helper()
	a := append([]string{"-v", "error"}, args...)
	return strings.TrimSpace(string(run(t, "ffprobe", append(a, path)...)))
}

// TestCutStartIsSampleExact is the warm-up-click measurement (package comment):
// a plain "-ss" copy decodes its first frame without its predecessor and is wrong
// for ~1000 samples, so the first thousand samples are compared with the source,
// not just the steady state.
func TestCutStartIsSampleExact(t *testing.T) {
	need(t)
	dir := t.TempDir()
	src := synth(t, dir)
	full := pcm(t, src)

	// 0.05 is inside the preroll, 3.3 and 11.77 sit mid-frame, 0 is the file start.
	for _, start := range []float64{0, 0.05, 3.3, 11.77, 19.0} {
		end := math.Min(start+5.55, 20)
		dst := filepath.Join(dir, "cut.m4a")
		if err := Write(context.Background(), src, dst, Range{Start: start, End: end}, nil); err != nil {
			t.Fatalf("start %v: %v", start, err)
		}
		got := pcm(t, dst)
		off := int(math.Round(start * sampleRate))
		n := 4096
		if len(got) < n {
			n = len(got)
		}
		var worst float64
		for i := 0; i < n; i++ {
			if d := math.Abs(float64(got[i] - full[off+i])); d > worst {
				worst = d
			}
		}
		if worst > 1e-4 {
			t.Errorf("start %v: first %d samples differ from the source by up to %.4f (a click)", start, n, worst)
		}
		// The end is the end of the frame holding it: never short, at most one
		// frame (23 ms) plus a rounding sample late.
		want := end - start
		length := float64(len(got)) / sampleRate
		if length < want-0.0001 || length > want+0.0235 {
			t.Errorf("start %v: cut is %.4fs, want %.4fs to %.4fs", start, length, want, want+0.0235)
		}
	}
}

func TestCutKeepsTagsAndCover(t *testing.T) {
	need(t)
	dir := t.TempDir()
	src := synth(t, dir)
	dst := filepath.Join(dir, "cut.m4a")
	if err := Write(context.Background(), src, dst, Range{Start: 2, End: 6}, nil); err != nil {
		t.Fatal(err)
	}
	if got := probe(t, dst, "-show_entries", "format_tags=title,artist", "-of", "csv=p=0"); got != "Tone,Synth" {
		t.Errorf("tags = %q, want Tone,Synth", got)
	}
	if got := probe(t, dst, "-show_entries", "stream=codec_name", "-of", "csv=p=0"); got != "aac\nmjpeg" {
		t.Errorf("streams = %q, want the audio and the cover", got)
	}
}

func TestCutRestoresRating(t *testing.T) {
	need(t)
	dir := t.TempDir()
	src := synth(t, dir)
	three := 3
	if err := tagwrite.Write(src, tagwrite.Fields{Rating: &three}); err != nil {
		t.Skipf("cannot write a rating here (kid3-cli?): %v", err)
	}
	dst := filepath.Join(dir, "cut.m4a")
	if err := Write(context.Background(), src, dst, Range{Start: 2, End: 6}, &three); err != nil {
		t.Fatal(err)
	}
	tags, err := mp4tags.ParseFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if tags.Rating != "60" {
		t.Errorf("rating atom = %q, want 60 (3 stars)", tags.Rating)
	}
}

func TestCutRefusesChapters(t *testing.T) {
	need(t)
	dir := t.TempDir()
	meta := filepath.Join(dir, "chapters.txt")
	if err := os.WriteFile(meta, []byte(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=10000\ntitle=One\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=10000\nEND=20000\ntitle=Two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := synth(t, dir, "-i", meta, "-map_chapters", "2")
	if probe(t, src, "-show_entries", "chapter=id", "-of", "csv=p=0") == "" {
		t.Fatal("fixture has no chapters")
	}
	dst := filepath.Join(dir, "cut.m4a")
	err := Write(context.Background(), src, dst, Range{Start: 2, End: 6}, nil)
	if !errors.Is(err, ErrHasChapters) {
		t.Fatalf("err = %v, want ErrHasChapters", err)
	}
	if _, statErr := os.Stat(dst); statErr == nil {
		t.Error("a refused cut left an output file")
	}
}

func TestSupported(t *testing.T) {
	for path, want := range map[string]bool{
		"a.m4a": true, "A.M4A": true, "a.mp3": true, "a.flac": true, "a.wav": true, "a.aac": false, "a.m4b": false, "a.opus": false, "a.mp4": false,
	} {
		if Supported(path) != want {
			t.Errorf("Supported(%q) = %v, want %v", path, !want, want)
		}
	}
}

func TestSrcArgs(t *testing.T) {
	join := func(a []string) string { return strings.Join(a, " ") }
	cases := []struct {
		start float64
		want  string
	}{
		{0, ""},
		{0.05, "-ss 0.000000 -itsoffset -0.050000"},
		{3.3, "-ss 3.200000 -itsoffset -0.100000"},
	}
	for _, c := range cases {
		if got := join(SrcArgs(Range{Start: c.start, End: c.start + 1})); got != c.want {
			t.Errorf("SrcArgs(%v) = %q, want %q", c.start, got, c.want)
		}
	}
}
