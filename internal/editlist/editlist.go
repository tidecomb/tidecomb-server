// Package editlist finds, and repairs, MP4/MOV files whose edit list plays
// the same media more than once.
//
// An edit list (moov/trak/edts/elst) maps a track's stored media onto the
// presentation timeline: "play media from A for N seconds, then from B for
// M". It dates from QuickTime's non-destructive editing, and nearly every
// real file uses it for mundane reasons — a start offset for B-frame
// reordering, AAC encoder priming, a phone's "trim" that writes an edit
// instead of rewriting the media. Those are correct and ffmpeg must keep
// honoring them.
//
// What the format also allows, and nothing in a media library wants, is two
// playable entries covering the same media. ffmpeg honors that literally: a
// 246 s video whose edit list names media 0-246 s twice demuxes as 492 s of
// video, and every file this server writes through ffmpeg — an encode, a
// stream-copy remux, a chapter or tag write — bakes the repeat in. The movie
// header still says 246 s, so the index, macOS and most players never show
// it. See TC-0161.
//
// Nothing reads such a file with "-ignore_editlist": that option is
// demuxer-wide and would also discard the legitimate offsets these same
// files carry, and wiring it into every ffmpeg call was judged the wrong
// trade for a condition this rare. Instead the scan/Validate integrity check
// reports it (Replays) and the dashboard's Repair file action removes the
// duplicate entries (Repair). See docs/user/repair.md.
package editlist

import (
	"encoding/binary"
	"io"
	"os"
	"sort"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

// minOverlap is how much media, in seconds, two edits must share before
// they count as a replay. Movie-timescale rounding can make adjacent
// splices overlap by a fraction of a tick, and an editor may overlap cuts
// by a frame; neither is a repeat worth discarding the edit list over. The
// case this exists for repeats whole files.
const minOverlap = 1.0

// maxEntries bounds how many elst entries are read per track, so a corrupt
// count cannot make the read unbounded.
const maxEntries = 4096

// Replays reports whether any track in path has two playable edit list
// entries covering at least minOverlap seconds of the same media. Files
// that are not MP4 containers, and MP4s with absent or malformed boxes,
// report false: this only ever narrows what ffmpeg is told.
func Replays(path string) (bool, error) {
	if !mp4tags.IsContainer(path) {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	return replays(f, info.Size())
}

// edit is one playable elst entry, in its own timescales.
type edit struct {
	dur       uint64 // movie timescale
	mediaTime int64  // media timescale
}

// trak is what replays needs from one track.
type trak struct {
	mediaScale uint32
	edits      []edit
}

func replays(r io.ReaderAt, size int64) (bool, error) {
	var movieScale uint32
	var traks []trak
	err := mp4tags.EachBox(r, 0, size, func(typ string, body, end int64) error {
		if typ != "moov" {
			return nil
		}
		return mp4tags.EachBox(r, body, end, func(typ string, body, end int64) error {
			switch typ {
			case "mvhd":
				movieScale = timescale(r, body, end)
			case "trak":
				traks = append(traks, readTrak(r, body, end))
			}
			return nil
		})
	})
	if err != nil || movieScale == 0 {
		return false, err
	}
	for _, t := range traks {
		if t.mediaScale != 0 && overlaps(t, movieScale) {
			return true, nil
		}
	}
	return false, nil
}

func readTrak(r io.ReaderAt, body, end int64) trak {
	var t trak
	_ = mp4tags.EachBox(r, body, end, func(typ string, body, end int64) error {
		switch typ {
		case "edts":
			_ = mp4tags.EachBox(r, body, end, func(typ string, body, end int64) error {
				if typ == "elst" {
					t.edits = readElst(r, body, end)
				}
				return nil
			})
		case "mdia":
			_ = mp4tags.EachBox(r, body, end, func(typ string, body, end int64) error {
				if typ == "mdhd" {
					t.mediaScale = timescale(r, body, end)
				}
				return nil
			})
		}
		return nil
	})
	return t
}

// timescale reads the timescale field shared by mvhd and mdhd: after
// version/flags and two creation/modification times, 32-bit in version 0
// and 64-bit in version 1. Zero means unreadable.
func timescale(r io.ReaderAt, body, end int64) uint32 {
	var v [1]byte
	if _, err := r.ReadAt(v[:], body); err != nil {
		return 0
	}
	off := body + 4 + 8
	if v[0] == 1 {
		off = body + 4 + 16
	}
	if off+4 > end {
		return 0
	}
	var b [4]byte
	if _, err := r.ReadAt(b[:], off); err != nil {
		return 0
	}
	return binary.BigEndian.Uint32(b[:])
}

// readElst returns the playable entries: empty edits (media_time -1, a
// delay) and dwells (rate 0, a held frame) play no media range and are
// skipped.
func readElst(r io.ReaderAt, body, end int64) []edit {
	var hdr [8]byte
	if body+8 > end {
		return nil
	}
	if _, err := r.ReadAt(hdr[:], body); err != nil {
		return nil
	}
	v1 := hdr[0] == 1
	n := binary.BigEndian.Uint32(hdr[4:8])
	entry := int64(12)
	if v1 {
		entry = 20
	}
	if n > maxEntries {
		n = maxEntries
	}
	var edits []edit
	buf := make([]byte, entry)
	for i, pos := uint32(0), body+8; i < n && pos+entry <= end; i, pos = i+1, pos+entry {
		if _, err := r.ReadAt(buf, pos); err != nil {
			break
		}
		var e edit
		var rate int16
		if v1 {
			e.dur = binary.BigEndian.Uint64(buf[0:8])
			e.mediaTime = int64(binary.BigEndian.Uint64(buf[8:16]))
			rate = int16(binary.BigEndian.Uint16(buf[16:18]))
		} else {
			e.dur = uint64(binary.BigEndian.Uint32(buf[0:4]))
			e.mediaTime = int64(int32(binary.BigEndian.Uint32(buf[4:8])))
			rate = int16(binary.BigEndian.Uint16(buf[8:10]))
		}
		if e.mediaTime < 0 || rate == 0 {
			continue
		}
		edits = append(edits, e)
	}
	return edits
}

// overlaps reports whether two of t's playable edits share at least
// minOverlap seconds of media.
func overlaps(t trak, movieScale uint32) bool {
	if len(t.edits) < 2 {
		return false
	}
	type span struct{ start, end float64 } // seconds of media
	spans := make([]span, len(t.edits))
	for i, e := range t.edits {
		start := float64(e.mediaTime) / float64(t.mediaScale)
		spans[i] = span{start, start + float64(e.dur)/float64(movieScale)}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	reach := spans[0].end
	for _, s := range spans[1:] {
		if min(reach, s.end)-s.start >= minOverlap {
			return true
		}
		reach = max(reach, s.end)
	}
	return false
}
