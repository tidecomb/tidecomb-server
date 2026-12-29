package mp4tags

// Turning a video (TC-0242): its display matrix says which way up to show it,
// so a turn overwrites those 36 bytes in tkhd and moves nothing else. The turn
// is also counted in ftyp, so that a content signature that samples only the
// ends of the file (scan.ContentSignature) changes with it.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

// ErrNotRestored reports a turn that failed and whose original bytes could not
// be put back.
var ErrNotRestored = errors.New("the original bytes could not be put back")

const (
	matrixLen = 36
	fixedOne  = 1 << 16 // 1.0 in the matrix's 16.16 entries
	matrixW   = 1 << 30 // 1.0 in its 2.30 ones
	// signatureSample is scan.ContentSignature's sample of each end of a file.
	signatureSample = 64 << 10
)

// matrix is a display matrix in file order: a b u, c d v, x y w. A point is a
// row vector, so x' = a*x + c*y + tx and y' = b*x + d*y + ty, with y down.
type matrix [9]int32

// Turn is a planned turn of one file: the exact bytes to leave in it. It holds
// values, not offsets, so it can also be written to a remux of the file.
type Turn struct {
	matrices []matrix // one per video track, in file order
	minor    *[4]byte // ftyp's minor version; nil when the file has no ftyp

	// ChapterTracks are the ids of the text tracks that hold chapter titles.
	// ffmpeg writes a new one from the chapters it read, so a remux that also
	// maps the old one keeps it as a dead data track.
	ChapterTracks []uint32
}

// PlanTurn works out how to turn the video at path degrees clockwise (a
// multiple of 90) from how it is shown now, or why it cannot be. It writes
// nothing.
func PlanTurn(path string, degrees int) (*Turn, error) {
	missing, err := MissingBytes(path)
	if err != nil {
		return nil, err
	}
	if missing > 0 {
		return nil, errors.New("this file is incomplete or has stray data at its end; use Repair file first")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	l, err := findTurnFields(f, st.Size())
	if err != nil {
		return nil, err
	}
	quarters := ((degrees/90)%4 + 4) % 4
	t := &Turn{ChapterTracks: l.chapterTracks}
	sampled := false
	for _, v := range l.videos {
		m, err := v.turned(quarters)
		if err != nil {
			return nil, err
		}
		t.matrices = append(t.matrices, m)
		if v.at+matrixLen <= signatureSample || v.at >= st.Size()-signatureSample {
			sampled = true
		}
	}
	switch {
	case l.minorAt >= 0:
		var b [4]byte
		if _, err := f.ReadAt(b[:], l.minorAt); err != nil {
			return nil, err
		}
		// The version is informational. Its top two bits count quarter turns,
		// so four of them restore the file.
		b[0] += byte(quarters) << 6
		t.minor = &b
	case !sampled:
		return nil, errors.New("this old QuickTime file has no type header (ftyp) to record a rotation in, " +
			"so synced copies would never notice it; Convert to MP4 first")
	}
	return t, nil
}

// WriteTo writes the turn into the file at path, in place: ftyp first, then
// the matrices, each synced, then everything read back. A crash in between
// costs a needless re-download; the other order could leave a turned file that
// no synced copy ever notices. On a failure the original bytes are put back.
func (t *Turn) WriteTo(path string) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	return t.write(f, st.Size())
}

type turnFile interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
}

type patch struct {
	at       int64
	old, new []byte
}

func (t *Turn) write(f turnFile, size int64) error {
	l, err := findTurnFields(f, size)
	if err != nil {
		return err
	}
	if len(l.videos) != len(t.matrices) {
		return fmt.Errorf("the file has %d video tracks where %d were expected", len(l.videos), len(t.matrices))
	}
	var steps [2][]patch
	if t.minor != nil {
		if l.minorAt < 0 {
			return errors.New("the file has no type header (ftyp)")
		}
		steps[0] = []patch{{at: l.minorAt, new: t.minor[:]}}
	}
	for i, v := range l.videos {
		steps[1] = append(steps[1], patch{at: v.at, new: t.matrices[i].bytes()})
	}
	all := slices.Concat(steps[0], steps[1])
	for i := range all {
		all[i].old = make([]byte, len(all[i].new))
		if _, err := f.ReadAt(all[i].old, all[i].at); err != nil {
			return err
		}
	}
	err = func() error {
		for _, step := range steps {
			for _, p := range step {
				if _, err := f.WriteAt(p.new, p.at); err != nil {
					return err
				}
			}
			if err := f.Sync(); err != nil {
				return err
			}
		}
		for _, p := range all {
			if !holds(f, p.at, p.new) {
				return errors.New("the rotation did not read back as written")
			}
		}
		return nil
	}()
	if err == nil {
		return nil
	}
	if rerr := restore(f, all); rerr != nil {
		return fmt.Errorf("rotating the video: %w; %w: %w", err, ErrNotRestored, rerr)
	}
	return fmt.Errorf("rotating the video: %w; the file is as it was", err)
}

func holds(f io.ReaderAt, at int64, want []byte) bool {
	got := make([]byte, len(want))
	_, err := f.ReadAt(got, at)
	return err == nil && bytes.Equal(got, want)
}

func restore(f turnFile, all []patch) error {
	changed := false
	for _, p := range all {
		if holds(f, p.at, p.old) {
			continue
		}
		changed = true
		if _, err := f.WriteAt(p.old, p.at); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	if err := f.Sync(); err != nil {
		return err
	}
	for _, p := range all {
		if !holds(f, p.at, p.old) {
			return errors.New("they did not read back")
		}
	}
	return nil
}

func (m matrix) bytes() []byte {
	b := make([]byte, 0, matrixLen)
	for _, v := range m {
		b = binary.BigEndian.AppendUint32(b, uint32(v))
	}
	return b
}

func readMatrix(r io.ReaderAt, at int64) (m matrix, err error) {
	var b [matrixLen]byte
	if _, err := r.ReadAt(b[:], at); err != nil {
		return m, err
	}
	for i := range m {
		m[i] = int32(binary.BigEndian.Uint32(b[4*i:]))
	}
	return m, nil
}

// videoTrack is the part of a tkhd box a turn needs.
type videoTrack struct {
	at            int64 // file offset of the matrix
	m             matrix
	width, height int64 // presentation size, 16.16
}

// turned is the matrix that shows the track quarters further clockwise.
// Mirroring is kept, and the picture's top left corner stays where it was.
func (v videoTrack) turned(quarters int) (matrix, error) {
	a, b, c, d := int64(v.m[0]), int64(v.m[1]), int64(v.m[3]), int64(v.m[4])
	x, y := int64(v.m[6]), int64(v.m[7])
	if a*d == b*c {
		// Nothing can be shown through this, so players ignore it: the
		// picture is unrotated, and gets a clean matrix.
		a, b, c, d, x, y = fixedOne, 0, 0, fixedOne, 0, 0
	} else {
		// w of 0 is as invalid, but players read the rotation without it.
		usual := v.m[2] == 0 && v.m[5] == 0 && (v.m[8] == matrixW || v.m[8] == 0)
		plain := a == 0 && d == 0 && unit(b) && unit(c) || b == 0 && c == 0 && unit(a) && unit(d)
		if !usual || !plain {
			return matrix{}, errors.New("this video is stored scaled or skewed, which rotating does not support")
		}
	}
	left, top := v.corner(a, b, c, d)
	left, top = left+x, top+y
	for range quarters {
		a, b, c, d = -b, a, -d, c
	}
	nl, nt := v.corner(a, b, c, d)
	x, y = left-nl, top-nt
	if int64(int32(x)) != x || int64(int32(y)) != y {
		return matrix{}, errors.New("this video's picture size cannot be rotated")
	}
	return matrix{int32(a), int32(b), 0, int32(c), int32(d), 0, int32(x), int32(y), matrixW}, nil
}

func unit(v int64) bool { return v == fixedOne || v == -fixedOne }

// corner is the top left of the picture as a, b, c, d place it.
func (v videoTrack) corner(a, b, c, d int64) (left, top int64) {
	w, h := v.width, v.height
	return min(0, a/fixedOne*w) + min(0, c/fixedOne*h), min(0, b/fixedOne*w) + min(0, d/fixedOne*h)
}

type turnFields struct {
	minorAt       int64 // offset of ftyp's minor version, -1 without an ftyp
	videos        []videoTrack
	chapterTracks []uint32
}

// findTurnFields locates what a turn overwrites. An embedded cover is not a
// track (it is the covr tag), and the pictures of a chapter track are left
// alone: they are stills like a cover.
func findTurnFields(r io.ReaderAt, size int64) (turnFields, error) {
	l := turnFields{minorAt: -1}
	type track struct {
		handler      string
		tkhd, tkhdTo int64
		id           uint32
	}
	var tracks []track
	chapters := map[uint32]bool{}
	mvhd, mvhdTo, seenMoov := int64(0), int64(0), false
	err := eachBox(r, 0, size, func(typ string, body, end int64) error {
		if typ == "ftyp" && l.minorAt < 0 && end-body >= 8 && body+8 <= signatureSample {
			l.minorAt = body + 4
		}
		if typ != "moov" || seenMoov {
			return nil
		}
		seenMoov = true
		return eachBox(r, body, end, func(typ string, body, end int64) error {
			if typ == "mvhd" {
				mvhd, mvhdTo = body, end
			}
			if typ != "trak" {
				return nil
			}
			var t track
			err := eachBox(r, body, end, func(typ string, body, end int64) error {
				switch typ {
				case "tkhd":
					t.tkhd, t.tkhdTo = body, end
				case "tref":
					return eachBox(r, body, end, func(typ string, body, end int64) error {
						for ; typ == "chap" && body+4 <= end; body += 4 {
							id, err := readUint32(r, body)
							if err != nil {
								return err
							}
							chapters[id] = true
						}
						return nil
					})
				case "mdia":
					return eachBox(r, body, end, func(typ string, body, end int64) error {
						if typ != "hdlr" || end-body < 12 {
							return nil
						}
						var h [4]byte
						_, err := r.ReadAt(h[:], body+8)
						t.handler = string(h[:])
						return err
					})
				}
				return nil
			})
			tracks = append(tracks, t)
			return err
		})
	})
	if err != nil {
		return l, err
	}

	unread := errors.New("this video's track header cannot be read")
	for _, t := range tracks {
		if t.tkhd == 0 {
			if t.handler == "vide" {
				return l, unread
			}
			continue
		}
		version, err := readUint32(r, t.tkhd)
		if err != nil {
			return l, err
		}
		// Version 1 has 64-bit times and duration.
		idAt, matrixAt, length := int64(12), int64(40), int64(84)
		if version>>24 == 1 {
			idAt, matrixAt, length = 20, 52, 96
		}
		if version>>24 > 1 || t.tkhdTo-t.tkhd != length {
			if t.handler == "vide" {
				return l, unread
			}
			continue
		}
		if t.id, err = readUint32(r, t.tkhd+idAt); err != nil {
			return l, err
		}
		if chapters[t.id] {
			if t.handler != "vide" {
				l.chapterTracks = append(l.chapterTracks, t.id)
			}
			continue
		}
		if t.handler != "vide" {
			continue
		}
		v := videoTrack{at: t.tkhd + matrixAt}
		if v.m, err = readMatrix(r, v.at); err != nil {
			return l, err
		}
		w, err := readUint32(r, v.at+matrixLen)
		if err != nil {
			return l, err
		}
		h, err := readUint32(r, v.at+matrixLen+4)
		if err != nil {
			return l, err
		}
		v.width, v.height = int64(w), int64(h)
		l.videos = append(l.videos, v)
	}
	if len(l.videos) == 0 {
		return l, errors.New("this file has no video track to rotate")
	}

	// The movie has a matrix of its own, applied after every track's. Writers
	// leave it at identity; a turn does not compose with anything else there.
	version, err := readUint32(r, mvhd)
	if err != nil {
		return l, err
	}
	matrixAt, length := int64(36), int64(100)
	if version>>24 == 1 {
		matrixAt, length = 48, 112
	}
	if mvhd == 0 || version>>24 > 1 || mvhdTo-mvhd != length {
		return l, errors.New("this video's movie header cannot be read")
	}
	m, err := readMatrix(r, mvhd+matrixAt)
	if err != nil {
		return l, err
	}
	m[6], m[7] = 0, 0
	if m != (matrix{fixedOne, 0, 0, 0, fixedOne, 0, 0, 0, matrixW}) {
		return l, errors.New("this video is rotated or scaled as a whole movie, which rotating does not support")
	}
	return l, nil
}

func readUint32(r io.ReaderAt, at int64) (uint32, error) {
	var b [4]byte
	_, err := r.ReadAt(b[:], at)
	return binary.BigEndian.Uint32(b[:]), err
}

// CoverCount is how many pictures the file's cover art tag (covr) holds.
func CoverCount(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	n := 0
	var down func(at, end int64, path ...string) error
	down = func(at, end int64, path ...string) error {
		return eachBox(f, at, end, func(typ string, body, end int64) error {
			if typ != path[0] {
				return nil
			}
			if len(path) == 1 {
				n++
				return nil
			}
			if typ == "meta" {
				body = metaChildStart(f, body, end)
			}
			return down(body, end, path[1:]...)
		})
	}
	err = down(0, st.Size(), "moov", "udta", "meta", "ilst", "covr", "data")
	return n, err
}

// FreeformTag is one freeform ("----") tag under its name as stored. ParseFile
// upper-cases the names, which suits reading but not writing one back.
type FreeformTag struct{ Name, Value string }

// FreeformTags lists the file's freeform tags in file order.
func FreeformTags(path string) ([]FreeformTag, error) {
	t, err := ParseFile(path)
	if err != nil {
		return nil, err
	}
	return t.freeform, nil
}
