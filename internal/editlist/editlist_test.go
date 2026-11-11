package editlist_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/editlist"
	"github.com/tidecomb/tidecomb-server/internal/editlist/editlisttest"
)

func box(typ string, children ...[]byte) []byte {
	size := 8
	for _, c := range children {
		size += len(c)
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(size))
	b = append(b, typ...)
	for _, c := range children {
		b = append(b, c...)
	}
	return b
}

// header builds an mvhd/mdhd body carrying scale, version 0 or 1.
func header(v1 bool, scale uint32) []byte {
	if v1 {
		b := []byte{1, 0, 0, 0}
		b = append(b, make([]byte, 16)...)
		b = binary.BigEndian.AppendUint32(b, scale)
		return append(b, make([]byte, 8)...)
	}
	b := []byte{0, 0, 0, 0}
	b = append(b, make([]byte, 8)...)
	b = binary.BigEndian.AppendUint32(b, scale)
	return append(b, make([]byte, 4)...)
}

type entry struct {
	dur       uint64
	mediaTime int64
	rate      int16
}

func elst(v1 bool, es ...entry) []byte {
	b := []byte{0, 0, 0, 0}
	if v1 {
		b[0] = 1
	}
	b = binary.BigEndian.AppendUint32(b, uint32(len(es)))
	for _, e := range es {
		if v1 {
			b = binary.BigEndian.AppendUint64(b, e.dur)
			b = binary.BigEndian.AppendUint64(b, uint64(e.mediaTime))
		} else {
			b = binary.BigEndian.AppendUint32(b, uint32(e.dur))
			b = binary.BigEndian.AppendUint32(b, uint32(int32(e.mediaTime)))
		}
		b = binary.BigEndian.AppendUint16(b, uint16(e.rate))
		b = binary.BigEndian.AppendUint16(b, 0)
	}
	return box("elst", b)
}

// file writes an MP4 with movie timescale 1000 and one trak of media
// timescale 90000 carrying es (nil = no edts).
func file(t *testing.T, name string, v1 bool, es ...entry) string {
	t.Helper()
	trak := [][]byte{box("mdia", box("mdhd", header(v1, 90000)))}
	if es != nil {
		trak = append([][]byte{box("edts", elst(v1, es...))}, trak...)
	}
	moov := box("moov", box("mvhd", header(v1, 1000)), box("trak", trak...))
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReplays(t *testing.T) {
	const s = 1000  // one second, movie timescale
	const m = 90000 // one second, media timescale
	cases := []struct {
		name string
		v1   bool
		es   []entry
		want bool
	}{
		{"whole track twice", false, []entry{{246 * s, 0, 1}, {246 * s, 0, 1}}, true},
		{"whole track twice, v1", true, []entry{{246 * s, 0, 1}, {246 * s, 0, 1}}, true},
		{"later edit replays earlier media", false, []entry{{10 * s, 0, 1}, {10 * s, 5 * m, 1}}, true},
		{"single entry", false, []entry{{246 * s, 0, 1}}, false},
		{"start offset", false, []entry{{246 * s, 2 * m / 30, 1}}, false},
		{"empty edit then media", false, []entry{{s, -1, 1}, {246 * s, 0, 1}}, false},
		{"adjacent splice", false, []entry{{10 * s, 0, 1}, {10 * s, 10 * m, 1}}, false},
		{"splice sharing one frame", false, []entry{{10 * s, 0, 1}, {10 * s, 10*m - m/30, 1}}, false},
		{"dwell over played media", false, []entry{{10 * s, 0, 1}, {5 * s, 2 * m, 0}}, false},
		{"no edit list", false, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := editlist.Replays(file(t, "clip.mp4", c.v1, c.es...))
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("Replays = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReplaysIgnoresNonMP4(t *testing.T) {
	// Same bytes as a replaying MP4, but the extension says it is not one.
	path := file(t, "clip.mkv", false, entry{246000, 0, 1}, entry{246000, 0, 1})
	if got, err := editlist.Replays(path); err != nil || got {
		t.Errorf("Replays(.mkv) = %v, %v; want false, nil", got, err)
	}
}

func TestReplaysTruncatedIsFalse(t *testing.T) {
	path := file(t, "clip.mp4", false, entry{246000, 0, 1}, entry{246000, 0, 1})
	b, _ := os.ReadFile(path)
	if err := os.WriteFile(path, b[:len(b)-30], 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _ := editlist.Replays(path); got {
		t.Error("Replays on a truncated moov = true, want false")
	}
}

func TestFixtureReplays(t *testing.T) {
	path := editlisttest.Doubled(t, t.TempDir(), 3)
	if got, err := editlist.Replays(path); err != nil || !got {
		t.Fatalf("Replays(fixture) = %v, %v; want true", got, err)
	}
}
