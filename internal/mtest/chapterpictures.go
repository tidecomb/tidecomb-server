package mtest

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"slices"
	"testing"
)

// ChapterPicturesMP4 writes a 6-second H.264 MP4 with a keyframe every second
// whose second track is the pictures of its chapters, which ffprobe also reports
// as a cover. ffmpeg cannot write such a reference, so it is added by hand.
func ChapterPicturesMP4(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=6",
		"-f", "lavfi", "-i", "testsrc2=size=64x64:rate=1:duration=6", "-map", "0", "-map", "1", "-g", "10",
		"-c:v:0", "libx264", "-pix_fmt:v:0", "yuv420p", "-c:v:1", "mjpeg", "-pix_fmt:v:1", "yuvj420p",
		"-f", "mp4", path).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A tref at the end of the first trak. moov is last, so nothing else moves.
	tref := []byte("\x00\x00\x00\x14tref\x00\x00\x00\x0cchap\x00\x00\x00\x02")
	moov := bytes.LastIndex(b, []byte("moov")) - 4
	trak := moov + bytes.Index(b[moov:], []byte("trak")) - 4
	end := trak + int(binary.BigEndian.Uint32(b[trak:]))
	for _, at := range []int{moov, trak} {
		binary.BigEndian.PutUint32(b[at:], binary.BigEndian.Uint32(b[at:])+uint32(len(tref)))
	}
	if err := os.WriteFile(path, slices.Concat(b[:end], tref, b[end:]), 0o600); err != nil {
		t.Fatal(err)
	}
}
