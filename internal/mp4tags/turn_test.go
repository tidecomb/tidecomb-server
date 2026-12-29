package mp4tags

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tbox(typ string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	b := binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))
	return append(append(b, typ...), body...)
}

const one = int32(fixedOne)

var upright = matrix{one, 0, 0, 0, one, 0, 0, 0, matrixW}

func tkhd(version byte, id uint32, m matrix, w, h uint32) []byte {
	pre := make([]byte, 40)
	at := 12
	if version == 1 {
		pre, at = make([]byte, 52), 20
	}
	pre[0] = version
	binary.BigEndian.PutUint32(pre[at:], id)
	size := binary.BigEndian.AppendUint32(nil, w<<16)
	return tbox("tkhd", pre, m.bytes(), binary.BigEndian.AppendUint32(size, h<<16))
}

func trak(handler string, tkhd []byte, extra ...[]byte) []byte {
	hdlr := tbox("hdlr", make([]byte, 8), []byte(handler), make([]byte, 12))
	return tbox("trak", append([][]byte{tkhd, tbox("mdia", hdlr)}, extra...)...)
}

func mvhd(m matrix) []byte { return tbox("mvhd", make([]byte, 36), m.bytes(), make([]byte, 28)) }

func ftyp() []byte { return tbox("ftyp", []byte("isom"), []byte{0, 0, 2, 0}, []byte("isomavc1")) }

func writeMovie(t *testing.T, boxes ...[]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, bytes.Join(boxes, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func applyTurn(t *testing.T, path string, degrees int) {
	t.Helper()
	turn, err := PlanTurn(path, degrees)
	if err != nil {
		t.Fatal(err)
	}
	if err := turn.WriteTo(path); err != nil {
		t.Fatal(err)
	}
}

func TestTurned(t *testing.T) {
	const w, h = 640, 360
	fx := func(n int32) int32 { return n * one }
	for _, c := range []struct {
		name     string
		from     matrix
		quarters int
		want     matrix
	}{
		{"right", upright, 1, matrix{0, one, 0, -one, 0, 0, fx(h), 0, matrixW}},
		{"half", upright, 2, matrix{-one, 0, 0, 0, -one, 0, fx(w), fx(h), matrixW}},
		{"left", upright, 3, matrix{0, -one, 0, one, 0, 0, 0, fx(w), matrixW}},
		// ffmpeg writes a turn with no translation; the offset is kept.
		{"untranslated", matrix{0, one, 0, -one, 0, 0, 0, 0, matrixW}, 3, matrix{one, 0, 0, 0, one, 0, fx(-h), 0, matrixW}},
		{"mirrored", matrix{-one, 0, 0, 0, one, 0, fx(w), 0, matrixW}, 1, matrix{0, -one, 0, -one, 0, 0, fx(h), fx(w), matrixW}},
		{"all zero", matrix{}, 1, matrix{0, one, 0, -one, 0, 0, fx(h), 0, matrixW}},
		{"singular", matrix{one, one, 0, one, one, 0, 5, 5, matrixW}, 2, matrix{-one, 0, 0, 0, -one, 0, fx(w), fx(h), matrixW}},
		{"w of zero", matrix{0, one, 0, -one, 0, 0, fx(h), 0, 0}, 1, matrix{-one, 0, 0, 0, -one, 0, fx(w), fx(h), matrixW}},
	} {
		v := videoTrack{m: c.from, width: w << 16, height: h << 16}
		got, err := v.turned(c.quarters)
		if err != nil || got != c.want {
			t.Errorf("%s: %v, %v, want %v", c.name, got, err, c.want)
		}
	}
	for name, m := range map[string]matrix{
		"scaled":      {2 * one, 0, 0, 0, 2 * one, 0, 0, 0, matrixW},
		"skewed":      {one, one / 2, 0, 0, one, 0, 0, 0, matrixW},
		"perspective": {one, 0, 1, 0, one, 0, 0, 0, matrixW},
		"odd w":       {one, 0, 0, 0, one, 0, 0, 0, one},
	} {
		if got, err := (videoTrack{m: m, width: w << 16, height: h << 16}).turned(1); err == nil {
			t.Errorf("%s: turned to %v, want a refusal", name, got)
		}
	}
}

// Only ftyp's version and the picture's matrix change, and four turns restore
// the file.
func TestTurnWritesOnlyTheMatrix(t *testing.T) {
	for _, version := range []byte{0, 1} {
		chap := tbox("tref", tbox("chap", []byte{0, 0, 0, 3, 0, 0, 0, 4}))
		video := tkhd(version, 1, upright, 640, 360)
		path := writeMovie(t, ftyp(), tbox("mdat", make([]byte, 200<<10)), tbox("moov", mvhd(upright),
			trak("soun", tkhd(version, 2, upright, 0, 0)),
			trak("vide", video, chap),
			trak("text", tkhd(version, 3, upright, 0, 0)),
			trak("vide", tkhd(version, 4, upright, 160, 90)), // the chapters' pictures
		), tbox("free", make([]byte, 100<<10)))
		orig, _ := os.ReadFile(path)
		at := bytes.Index(orig, video) + len(video) - 8 - matrixLen

		turn, err := PlanTurn(path, 90)
		if err != nil {
			t.Fatal(err)
		}
		if len(turn.ChapterTracks) != 1 || turn.ChapterTracks[0] != 3 {
			t.Errorf("chapter tracks %v, want [3]", turn.ChapterTracks)
		}
		seen := map[string]bool{string(orig[:signatureSample]): true}
		for i := 1; i <= 4; i++ {
			applyTurn(t, path, 90)
			got, _ := os.ReadFile(path)
			if len(got) != len(orig) {
				t.Fatalf("the size changed: %d, was %d", len(got), len(orig))
			}
			for j := range got {
				if got[j] != orig[j] && j != 12 && (j < at || j >= at+matrixLen) {
					t.Fatalf("version %d turn %d: byte %d changed", version, i, j)
				}
			}
			if i < 4 && seen[string(got[:signatureSample])] {
				t.Errorf("turn %d is not visible in the head of the file", i)
			}
			seen[string(got[:signatureSample])] = true
			if i == 4 && !bytes.Equal(got, orig) {
				t.Error("four turns did not restore the file")
			}
		}
	}
}

func TestPlanTurnRefusals(t *testing.T) {
	video := trak("vide", tkhd(0, 1, upright, 640, 360))
	bad := tkhd(0, 1, upright, 640, 360)
	bad[8] = 2 // an unknown version
	big := tbox("mdat", make([]byte, 100<<10))
	quarter := matrix{0, one, 0, -one, 0, 0, 0, 0, matrixW}
	for _, c := range []struct {
		name, want string
		boxes      [][]byte
	}{
		{"cut short", "incomplete", [][]byte{ftyp(), tbox("moov", mvhd(upright), video), big[:1000]}},
		{"no video", "no video track", [][]byte{ftyp(), tbox("moov", mvhd(upright), trak("soun", tkhd(0, 1, upright, 0, 0)))}},
		{"unknown version", "track header", [][]byte{ftyp(), tbox("moov", mvhd(upright), trak("vide", bad))}},
		{"turned movie", "whole movie", [][]byte{ftyp(), tbox("moov", mvhd(quarter), video)}},
		{"no ftyp, moov in the middle", "ftyp", [][]byte{big, tbox("moov", mvhd(upright), video), big}},
		{"not a movie", "no video track", [][]byte{[]byte("\x00\x00\x00\x10junkjunkjunk")}},
	} {
		_, err := PlanTurn(writeMovie(t, c.boxes...), 90)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want it to mention %q", c.name, err, c.want)
		}
	}
	// Without an ftyp the signature still sees a matrix near either end.
	for _, boxes := range [][][]byte{
		{big, tbox("moov", mvhd(upright), video)},
		{tbox("moov", mvhd(upright), video), big},
	} {
		applyTurn(t, writeMovie(t, boxes...), 90)
	}
}

// failFile fails or garbles chosen writes, counted from 1.
type failFile struct {
	data      []byte
	writes    int
	failAt    int // this write and, when stuck, every later one
	garble    bool
	stuck     bool
	order     []int64
	syncAfter []int
}

func (f *failFile) ReadAt(p []byte, at int64) (int, error) {
	return bytes.NewReader(f.data).ReadAt(p, at)
}
func (f *failFile) Sync() error { f.syncAfter = append(f.syncAfter, f.writes); return nil }
func (f *failFile) WriteAt(p []byte, at int64) (int, error) {
	f.writes++
	f.order = append(f.order, at)
	if f.writes == f.failAt || f.stuck && f.failAt > 0 && f.writes > f.failAt {
		copy(f.data[at:], p[:len(p)/2])
		if f.garble {
			return len(p), nil
		}
		return len(p) / 2, errors.New("disk trouble")
	}
	return copy(f.data[at:], p), nil
}

func TestTurnRestoresOnFailure(t *testing.T) {
	path := writeMovie(t, ftyp(), tbox("moov", mvhd(upright), trak("vide", tkhd(0, 1, upright, 640, 360))))
	orig, _ := os.ReadFile(path)
	turn, err := PlanTurn(path, 90)
	if err != nil {
		t.Fatal(err)
	}

	ok := &failFile{data: bytes.Clone(orig)}
	if err := turn.write(ok, int64(len(orig))); err != nil {
		t.Fatal(err)
	}
	if len(ok.order) != 2 || ok.order[0] != 12 || len(ok.syncAfter) != 2 || ok.syncAfter[0] != 1 {
		t.Errorf("writes at %v, syncs after %v: want ftyp, sync, matrix, sync", ok.order, ok.syncAfter)
	}

	for _, garble := range []bool{false, true} {
		for failAt := 1; failAt <= 2; failAt++ {
			f := &failFile{data: bytes.Clone(orig), failAt: failAt, garble: garble}
			err := turn.write(f, int64(len(orig)))
			// Half of ftyp's version is the half a turn changes.
			if garble && failAt == 1 {
				continue
			}
			if err == nil || errors.Is(err, ErrNotRestored) {
				t.Errorf("write %d, garbled %v: %v", failAt, garble, err)
			}
			if !bytes.Equal(f.data, orig) {
				t.Errorf("write %d, garbled %v: the original was not put back", failAt, garble)
			}
		}
	}
	f := &failFile{data: bytes.Clone(orig), failAt: 2, stuck: true}
	if err := turn.write(f, int64(len(orig))); !errors.Is(err, ErrNotRestored) {
		t.Errorf("a disk that keeps failing: %v, want ErrNotRestored", err)
	}
}
