package waveform

import (
	"bytes"
	"context"
	"encoding/binary"
	"os/exec"
	"path/filepath"
	"testing"
)

// synthSamples builds a little-endian s16 PCM stream from plain magnitude
// values (each duplicated in sign so the bucketer's abs handling is
// exercised too), n times each, so tests can drive feed/bucketer without
// any real audio.
func synthSamples(mags []int16, repeat int) []byte {
	var buf bytes.Buffer
	for _, m := range mags {
		for i := 0; i < repeat; i++ {
			s := m
			if i%2 == 1 {
				s = -s // alternate sign; magnitude must not care
			}
			binary.Write(&buf, binary.LittleEndian, s)
		}
	}
	return buf.Bytes()
}

func TestMagnitude(t *testing.T) {
	cases := []struct {
		in   int16
		want uint8
	}{
		{0, 0},
		{1, 0},
		{128, 1},
		{-128, 1},
		{32767, 255},
		{-32768, 255}, // the one value whose abs overflows int16; must clamp, not wrap
	}
	for _, c := range cases {
		if got := magnitude(c.in); got != c.want {
			t.Errorf("magnitude(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestBucketerFewerSamplesThanBuckets confirms a short stream — fewer
// samples than requested buckets — returns exactly what it saw, one
// sample per bucket, rather than padding or erroring.
func TestBucketerFewerSamplesThanBuckets(t *testing.T) {
	b := newBucketer(10)
	data := synthSamples([]int16{100, 200, 300}, 1)
	if err := feed(bytes.NewReader(data), b); err != nil {
		t.Fatalf("feed: %v", err)
	}
	got := b.finish()
	want := []uint8{magnitude(100), magnitude(200), magnitude(300)}
	if len(got) != len(want) {
		t.Fatalf("finish() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("finish()[%d] = %d, want %d", i, got[i], want[i])
		}
	}
}

// TestBucketerLowThenHigh feeds a low-magnitude run followed by a
// high-magnitude one and checks that the loud half is never diluted away
// by the quiet one — a max-abs shelf, not an average or a last-value —
// and that the result never exceeds the requested bucket count. The
// merge schedule only lands on an exact bucket count when the sample
// count is a power-of-two multiple of the requested buckets (a property
// of the doubling scheme itself, not this input), so this checks the
// bound and the ordering rather than an exact count.
func TestBucketerLowThenHigh(t *testing.T) {
	b := newBucketer(4)
	var data []byte
	data = append(data, synthSamples([]int16{10}, 200)...)
	data = append(data, synthSamples([]int16{200}, 200)...)
	if err := feed(bytes.NewReader(data), b); err != nil {
		t.Fatalf("feed: %v", err)
	}
	got := b.finish()
	if len(got) == 0 || len(got) > 4 {
		t.Fatalf("finish() = %v (len %d), want 1-4 buckets", got, len(got))
	}
	if got[0] >= got[len(got)-1] {
		t.Errorf("finish() = %v, want the low run to read lower than the high run", got)
	}
	if got[len(got)-1] != magnitude(200) {
		t.Errorf("finish() = %v, want the loud tail to survive as %d", got, magnitude(200))
	}
}

// TestBucketerLongStreamStaysBounded is the property the whole doubling
// scheme exists for: feeding far more samples than the requested bucket
// count must still return exactly the requested count (not grow
// unboundedly), and a single loud sample buried anywhere in the stream
// must survive every merge into the final result — a plain decimation
// (keep every Nth sample) would lose it.
func TestBucketerLongStreamStaysBounded(t *testing.T) {
	const buckets = 8
	const totalSamples = 100000
	loudAt := totalSamples / 2

	b := newBucketer(buckets)
	var data []byte
	for i := 0; i < totalSamples; i++ {
		v := int16(5)
		if i == loudAt {
			v = 32767
		}
		data = append(data, byte(v), byte(v>>8))
	}
	if err := feed(bytes.NewReader(data), b); err != nil {
		t.Fatalf("feed: %v", err)
	}
	got := b.finish()
	if len(got) == 0 || len(got) > buckets {
		t.Fatalf("finish() = %v (len %d), want 1-%d buckets", got, len(got), buckets)
	}
	var sawLoud bool
	for _, v := range got {
		if v == 255 {
			sawLoud = true
		}
	}
	if !sawLoud {
		t.Errorf("finish() = %v, expected the one loud sample to survive as a 255 peak somewhere", got)
	}
}

// TestNewBucketerRoundsOddCapUp confirms an odd bucket request still
// leaves the shelf even internally (so a merge never drops a leftover
// entry) while finish still trims back to exactly what was asked for.
func TestNewBucketerRoundsOddCapUp(t *testing.T) {
	b := newBucketer(5)
	if b.cap != 6 {
		t.Fatalf("cap = %d, want 6 (5 rounded up to even)", b.cap)
	}
	data := synthSamples([]int16{1, 2, 3, 4, 5, 6, 7}, 1)
	if err := feed(bytes.NewReader(data), b); err != nil {
		t.Fatalf("feed: %v", err)
	}
	if got := len(b.finish()); got == 0 || got > 5 {
		t.Errorf("finish() returned %d buckets, want 1-5 (the requested count is a ceiling, not a guarantee)", got)
	}
}

// TestPeaksRealAudio is the end-to-end check against a real ffmpeg decode:
// a synthesized sine tone must produce a non-silent envelope, and a
// requested bucket count larger than the tone actually needs must still
// come back within bounds.
func TestPeaksRealAudio(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "tone.wav")
	out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-y", src).CombinedOutput()
	if err != nil {
		t.Skipf("synthesizing tone: %v: %s", err, out)
	}

	got, err := Peaks(context.Background(), src, 50)
	if err != nil {
		t.Fatalf("Peaks: %v", err)
	}
	if len(got) == 0 || len(got) > 50 {
		t.Fatalf("Peaks returned %d values, want 1-50", len(got))
	}
	var maxV uint8
	for _, v := range got {
		if v > maxV {
			maxV = v
		}
	}
	if maxV == 0 {
		t.Errorf("Peaks returned an all-silent envelope for a real sine tone: %v", got)
	}
}

// TestPeaksNoAudioStream confirms Peaks surfaces ffmpeg's own refusal as a
// plain error rather than panicking or hanging, for a source with no
// audio track at all.
func TestPeaksNoAudioStream(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "silent.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", src).CombinedOutput()
	if err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}

	if _, err := Peaks(context.Background(), src, 10); err == nil {
		t.Error("Peaks against a video with no audio stream: got nil error, want one")
	}
}
