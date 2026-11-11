// Package editlisttest synthesizes an MP4 whose video edit list plays the
// whole track twice — the shape of TC-0161
// — for tests of every ffmpeg reader that must not double it.
package editlisttest

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// Doubled writes a seconds-long h264+aac clip into dir whose first track's
// edit list has its one entry duplicated, and returns its path. It skips the
// test when ffmpeg is missing or the muxer did not lay the file out as
// expected (moov after mdat, an edts in the first trak).
func Doubled(t *testing.T, dir string, seconds int) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(dir, "doubled.mp4")
	dur := strconv.Itoa(seconds)
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration="+dur,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+dur,
		"-c:v", "libx264", "-bf", "0", "-g", "10", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", path).CombinedOutput(); err != nil {
		t.Skipf("synthesizing clip: %v: %s", err, out)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := duplicateFirstEdit(b)
	if !ok {
		t.Skip("ffmpeg's mp4 layout lacks moov-after-mdat or a first-trak edts; cannot build fixture")
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// duplicateFirstEdit splices a copy of the first trak's first elst entry
// after it, growing elst/edts/trak/moov by one entry. Only valid when moov
// follows every mdat, so no chunk offset moves.
func duplicateFirstEdit(b []byte) ([]byte, bool) {
	moov, ok := child(b, 0, len(b), "moov")
	if !ok || !mdatBefore(b, moov) {
		return nil, false
	}
	trak, ok := child(b, moov+8, moov+size(b, moov), "trak")
	if !ok {
		return nil, false
	}
	edts, ok := child(b, trak+8, trak+size(b, trak), "edts")
	if !ok {
		return nil, false
	}
	elst, ok := child(b, edts+8, edts+size(b, edts), "elst")
	if !ok || b[elst+8] != 0 || binary.BigEndian.Uint32(b[elst+12:]) < 1 {
		return nil, false
	}
	const entry = 12 // version 0
	first := elst + 16
	out := make([]byte, 0, len(b)+entry)
	out = append(out, b[:first+entry]...)
	out = append(out, b[first:first+entry]...)
	out = append(out, b[first+entry:]...)
	binary.BigEndian.PutUint32(out[elst+12:], binary.BigEndian.Uint32(b[elst+12:])+1)
	for _, pos := range []int{moov, trak, edts, elst} {
		binary.BigEndian.PutUint32(out[pos:], uint32(size(b, pos)+entry))
	}
	return out, true
}

func size(b []byte, pos int) int { return int(binary.BigEndian.Uint32(b[pos:])) }

// child finds the first box of typ among the boxes in [start, end).
func child(b []byte, start, end int, typ string) (int, bool) {
	for pos := start; pos+8 <= end; {
		n := size(b, pos)
		if n < 8 || pos+n > end {
			return 0, false
		}
		if string(b[pos+4:pos+8]) == typ {
			return pos, true
		}
		pos += n
	}
	return 0, false
}

func mdatBefore(b []byte, moov int) bool {
	_, ok := child(b, 0, moov, "mdat")
	return ok
}
