package editlist

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

// ErrNotRepairable is Repair's answer for a file whose edit list still
// replays media once every exact duplicate is gone: two entries that overlap
// without being identical, where which one was meant is a guess.
var ErrNotRepairable = errors.New("the edit list overlaps in a way Repair cannot safely undo")

// Repair removes, in place, every playable edit list entry that exactly
// duplicates an earlier one in the same track (same media time, duration and
// rate), and reports how many it removed. It modifies the file it is given
// and never chooses one: callers hand it a copy and commit that (see
// internal/server/repair.go).
//
// Only moov bytes move, and only inside each elst: the rewritten elst is
// shorter, and the bytes it frees become a "free" box immediately after it,
// inside the same edts. Every enclosing box keeps its size and every chunk
// offset stays valid, so nothing else in the file needs rewriting. ISO BMFF
// permits free boxes at any level, and a reader that does not know one skips
// it.
//
// Both shapes seen in real libraries are exact duplicates: two identical
// entries covering the whole track, and a duplicated first segment followed
// by contiguous ones. Anything that still replays afterwards is
// ErrNotRepairable, reported after the edits already made to the copy.
func Repair(path string) (removed int, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	var elsts []box
	err = mp4tags.EachBox(f, 0, info.Size(), func(typ string, body, end int64) error {
		if typ != "moov" {
			return nil
		}
		return mp4tags.EachBox(f, body, end, func(typ string, body, end int64) error {
			if typ != "trak" {
				return nil
			}
			return mp4tags.EachBox(f, body, end, func(typ string, body, end int64) error {
				if typ != "edts" {
					return nil
				}
				return mp4tags.EachBox(f, body, end, func(typ string, body, end int64) error {
					if typ == "elst" {
						elsts = append(elsts, box{body, end})
					}
					return nil
				})
			})
		})
	})
	if err != nil {
		return 0, err
	}
	for _, b := range elsts {
		n, err := dedupe(f, b)
		if err != nil {
			return removed, err
		}
		removed += n
	}
	if removed > 0 {
		if err := f.Sync(); err != nil {
			return removed, err
		}
	}
	if err := f.Close(); err != nil {
		return removed, err
	}
	if still, err := Replays(path); err != nil {
		return removed, err
	} else if still {
		return removed, ErrNotRepairable
	}
	return removed, nil
}

// box is a box's body range, as EachBox reports it.
type box struct{ body, end int64 }

// dedupe rewrites one elst without its exact-duplicate playable entries.
func dedupe(f *os.File, b box) (int, error) {
	start := b.body - 8
	var hdr [16]byte
	if b.end-b.body < 8 {
		return 0, nil
	}
	if _, err := f.ReadAt(hdr[:], start); err != nil {
		return 0, err
	}
	// EachBox hands over the body; a 64-bit header would put the box start
	// 16 bytes back, not 8. Not seen in any real elst, so refuse rather than
	// patch a layout this has never been tested against.
	if string(hdr[4:8]) != "elst" || int64(binary.BigEndian.Uint32(hdr[0:4])) != b.end-start {
		return 0, fmt.Errorf("editlist: unexpected elst header at offset %d", start)
	}
	body := make([]byte, b.end-b.body)
	if _, err := f.ReadAt(body, b.body); err != nil {
		return 0, err
	}
	entry := 12
	if body[0] == 1 {
		entry = 20
	}
	n := int(binary.BigEndian.Uint32(body[4:8]))
	if n > maxEntries || 8+n*entry > len(body) {
		return 0, fmt.Errorf("editlist: elst declares %d entries that do not fit its box", n)
	}

	var kept [][]byte
	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		e := body[8+i*entry : 8+(i+1)*entry]
		if playable(e, entry) {
			if seen[string(e)] {
				continue
			}
			seen[string(e)] = true
		}
		kept = append(kept, e)
	}
	removed := n - len(kept)
	if removed == 0 {
		return 0, nil
	}

	total := int(b.end - start)
	elstSize := 16 + len(kept)*entry
	out := make([]byte, 0, total)
	out = binary.BigEndian.AppendUint32(out, uint32(elstSize))
	out = append(out, "elst"...)
	out = append(out, body[0:4]...) // version + flags
	out = binary.BigEndian.AppendUint32(out, uint32(len(kept)))
	for _, e := range kept {
		out = append(out, e...)
	}
	// Everything the elst no longer holds — the removed entries and any
	// trailing bytes past the declared count — becomes one free box, at
	// least 12 bytes since at least one entry went.
	freeSize := total - elstSize
	out = binary.BigEndian.AppendUint32(out, uint32(freeSize))
	out = append(out, "free"...)
	out = append(out, make([]byte, freeSize-8)...)
	if _, err := f.WriteAt(out, start); err != nil {
		return 0, err
	}
	return removed, nil
}

// playable reports whether a raw elst entry plays media: not an empty edit
// (media time -1) and not a dwell (rate 0), the same rule readElst applies.
func playable(e []byte, entry int) bool {
	if entry == 20 {
		return int64(binary.BigEndian.Uint64(e[8:16])) >= 0 && binary.BigEndian.Uint16(e[16:18]) != 0
	}
	return int32(binary.BigEndian.Uint32(e[4:8])) >= 0 && binary.BigEndian.Uint16(e[8:10]) != 0
}
