package mp4tags

import (
	"encoding/binary"
	"io"
	"os"
)

// Integrity is Inspect's verdict on one MP4: whether its media is all there,
// and if not, how much is gone — told apart from the far more common case of
// a few stray bytes appended after complete media.
//
// MissingBytes alone cannot tell those apart: it reads whatever follows the
// last box as a box header, so 40 bytes of appended XMP text ("<x:x...")
// "declare" a box of a gigabyte. Of 30 files one library flagged as
// incomplete, 19 were exactly that — every sample present, playing fine —
// and "restore it from a backup" was the wrong advice for all of them.
type Integrity struct {
	// Missing is how far the top-level box chain overruns the file — the
	// MissingBytes figure — when the media itself is short. Zero for a whole
	// file and for one with only trailing junk.
	Missing int64
	// MissingSeconds is the playing time whose samples lie past the end of
	// the file, from the longest-affected track. Zero when Missing is zero,
	// or when the sample tables could not be read (moov itself cut off);
	// callers then fall back to Missing.
	MissingSeconds float64
	// TrailingJunk is the byte count after the last complete top-level box
	// when every sample lies before it: stray data after complete media.
	// Removing it loses nothing.
	TrailingJunk int64
}

// Whole reports whether the file needs nothing at all.
func (i Integrity) Whole() bool { return i.Missing == 0 && i.TrailingJunk == 0 }

// maxSampleCount bounds per-track table reads so a corrupt count cannot
// allocate without limit. Real files run to a few hundred thousand.
const maxSampleCount = 50_000_000

// Inspect checks path's completeness. It reads box headers and moov's sample
// tables — no media — so it is affordable anywhere MissingBytes is. An
// unreadable file is an error, not a verdict.
func Inspect(path string) (Integrity, error) {
	f, err := os.Open(path)
	if err != nil {
		return Integrity{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Integrity{}, err
	}
	size := info.Size()

	// The top-level walk, as MissingBytes does it, keeping where the last
	// complete box ended and where the one complete moov is.
	var hdr [16]byte
	var lastEnd, overrun int64
	moovBody, moovEnd := int64(-1), int64(-1)
	for pos := int64(0); pos+8 <= size; {
		if _, err := f.ReadAt(hdr[:8], pos); err != nil {
			return Integrity{}, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		hdrLen := int64(8)
		switch boxSize {
		case 0:
			boxSize = size - pos
		case 1:
			if _, err := f.ReadAt(hdr[8:16], pos+8); err != nil {
				return Integrity{}, err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrLen = 16
		}
		if boxSize < hdrLen {
			// Not a box chain; nothing this can judge.
			return Integrity{}, nil
		}
		if pos+boxSize > size {
			overrun = pos + boxSize - size
			break
		}
		if string(hdr[4:8]) == "moov" && moovBody < 0 {
			moovBody, moovEnd = pos+hdrLen, pos+boxSize
		}
		pos += boxSize
		lastEnd = pos
	}
	if overrun == 0 {
		return Integrity{}, nil
	}
	if moovBody < 0 {
		// The sample tables are in the part that is missing (moov at the end
		// of a cut-off file): certainly truncated, length unknown.
		return Integrity{Missing: overrun}, nil
	}

	var maxEnd int64
	var worst float64
	readable := true
	_ = EachBox(f, moovBody, moovEnd, func(typ string, body, end int64) error {
		if typ != "trak" {
			return nil
		}
		t, ok := readTrackSamples(f, body, end, size)
		if !ok {
			readable = false
			return nil
		}
		if t.maxEnd > maxEnd {
			maxEnd = t.maxEnd
		}
		if t.missingSeconds > worst {
			worst = t.missingSeconds
		}
		return nil
	})
	if !readable {
		return Integrity{Missing: overrun}, nil
	}
	if maxEnd <= lastEnd {
		// Every sample lies inside complete boxes: what overruns is not
		// media, it is whatever was appended after it.
		return Integrity{TrailingJunk: size - lastEnd}, nil
	}
	return Integrity{Missing: overrun, MissingSeconds: worst}, nil
}

// trackSamples is what Inspect needs from one track's sample tables.
type trackSamples struct {
	maxEnd         int64   // file offset where the track's last sample ends
	missingSeconds float64 // duration of samples ending past EOF
}

// readTrackSamples resolves one trak's sample layout: chunk offsets
// (stco/co64), samples per chunk (stsc), sample sizes (stsz) and durations
// (stts), in the media timescale (mdhd). ok is false when a table is absent
// or malformed — the caller then cannot tell junk from truncation and must
// assume the worse.
func readTrackSamples(r io.ReaderAt, body, end, fileSize int64) (trackSamples, bool) {
	var scale uint32
	var stbl [2]int64
	var handler [4]byte
	_ = EachBox(r, body, end, func(typ string, b, e int64) error {
		if typ != "mdia" {
			return nil
		}
		return EachBox(r, b, e, func(typ string, b, e int64) error {
			switch typ {
			case "hdlr":
				if b+12 <= e {
					_, _ = r.ReadAt(handler[:], b+8)
				}
			case "mdhd":
				scale = fullBoxTimescale(r, b, e)
			case "minf":
				return EachBox(r, b, e, func(typ string, b, e int64) error {
					if typ == "stbl" {
						stbl = [2]int64{b, e}
					}
					return nil
				})
			}
			return nil
		})
	})
	if scale == 0 || stbl[1] == 0 {
		return trackSamples{}, false
	}
	tables := map[string][]byte{}
	_ = EachBox(r, stbl[0], stbl[1], func(typ string, b, e int64) error {
		switch typ {
		case "stco", "co64", "stsc", "stsz", "stts":
			if e-b > 1<<30 {
				return nil
			}
			buf := make([]byte, e-b)
			if _, err := r.ReadAt(buf, b); err == nil {
				tables[typ] = buf
			}
		}
		return nil
	})

	offsets, ok := chunkOffsets(tables)
	if !ok {
		return trackSamples{}, false
	}
	sizes, ok := sampleSizes(tables["stsz"])
	if !ok {
		return trackSamples{}, false
	}
	stsc, ok := entries(tables["stsc"], 12)
	if !ok || len(stsc) == 0 {
		return trackSamples{}, false
	}
	stts, ok := entries(tables["stts"], 8)
	if !ok {
		return trackSamples{}, false
	}

	var out trackSamples
	var missingTicks uint64
	sample := 0
	durIdx, durLeft := 0, uint32(0)
	nextDur := func() uint32 {
		for durLeft == 0 && durIdx < len(stts) {
			durLeft = binary.BigEndian.Uint32(stts[durIdx][0:4])
			durIdx++
		}
		if durLeft == 0 {
			return 0
		}
		durLeft--
		return binary.BigEndian.Uint32(stts[durIdx-1][4:8])
	}
	run := 0
	for ci, off := range offsets {
		chunk := uint32(ci + 1)
		for run+1 < len(stsc) && binary.BigEndian.Uint32(stsc[run+1][0:4]) <= chunk {
			run++
		}
		perChunk := int(binary.BigEndian.Uint32(stsc[run][4:8]))
		pos := off
		for k := 0; k < perChunk && sample < len(sizes); k++ {
			e := pos + int64(sizes[sample])
			d := nextDur()
			if e > out.maxEnd {
				out.maxEnd = e
			}
			if e > fileSize {
				missingTicks += uint64(d)
			}
			pos = e
			sample++
		}
	}
	// Hint tracks (RTP streaming instructions) still bound where media ends,
	// but nobody watches them: missing time is what a viewer loses.
	if string(handler[:]) != "hint" {
		out.missingSeconds = float64(missingTicks) / float64(scale)
	}
	return out, true
}

// fullBoxTimescale reads the timescale of an mvhd/mdhd body (version 0:
// 32-bit times, version 1: 64-bit).
func fullBoxTimescale(r io.ReaderAt, body, end int64) uint32 {
	var v [1]byte
	if _, err := r.ReadAt(v[:], body); err != nil {
		return 0
	}
	off := body + 12
	if v[0] == 1 {
		off = body + 20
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

// entries splits a FullBox table (version/flags, u32 count, count entries of
// width bytes) into its entries.
func entries(t []byte, width int) ([][]byte, bool) {
	if len(t) < 8 {
		return nil, false
	}
	n := int(binary.BigEndian.Uint32(t[4:8]))
	if n < 0 || n > maxSampleCount || 8+n*width > len(t) {
		return nil, false
	}
	out := make([][]byte, n)
	for i := range out {
		out[i] = t[8+i*width : 8+(i+1)*width]
	}
	return out, true
}

func chunkOffsets(tables map[string][]byte) ([]int64, bool) {
	if t, ok := tables["stco"]; ok {
		es, ok := entries(t, 4)
		if !ok {
			return nil, false
		}
		out := make([]int64, len(es))
		for i, e := range es {
			out[i] = int64(binary.BigEndian.Uint32(e))
		}
		return out, true
	}
	if t, ok := tables["co64"]; ok {
		es, ok := entries(t, 8)
		if !ok {
			return nil, false
		}
		out := make([]int64, len(es))
		for i, e := range es {
			out[i] = int64(binary.BigEndian.Uint64(e))
		}
		return out, true
	}
	return nil, false
}

func sampleSizes(t []byte) ([]uint32, bool) {
	if len(t) < 12 {
		return nil, false
	}
	fixed := binary.BigEndian.Uint32(t[4:8])
	n := int(binary.BigEndian.Uint32(t[8:12]))
	if n < 0 || n > maxSampleCount {
		return nil, false
	}
	if fixed != 0 {
		out := make([]uint32, n)
		for i := range out {
			out[i] = fixed
		}
		return out, true
	}
	if 12+4*n > len(t) {
		return nil, false
	}
	out := make([]uint32, n)
	for i := range out {
		out[i] = binary.BigEndian.Uint32(t[12+4*i:])
	}
	return out, true
}
