package mp4tags

// Adding and removing tracks without rewriting the others (TC-0256). ffmpeg
// loses or damages tracks it does not know: a camera's telemetry, a phone's
// motion data, the pictures of chapters. So it writes only the new track, and
// here that is joined to the original's own boxes.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
)

// TrackEdit says which tracks of a file go.
type TrackEdit struct {
	// Drop are track ids.
	Drop []uint32
	// Chapters replaces the chapter list: the old titles go, and with no new
	// ones the chapters' pictures too.
	Chapters bool
}

// track is one trak box, taken apart as far as an edit needs it.
type track struct {
	box     []byte // whole
	id      uint32
	handler string
	enabled bool
	chap    []uint32 // the tracks holding its chapters
	chunks  []chunk
}

type chunk struct{ at, size int64 }

const boxHeader = 8

// tracks takes the file's tracks apart. ok is false for a file EditTracks
// cannot work on.
func (c *container) tracks() (out []track, ok bool) {
	seen := map[uint32]bool{}
	for _, b := range c.in {
		if b.typ != "trak" {
			continue
		}
		if b.body-b.start != boxHeader {
			return nil, false
		}
		t := track{box: c.moov[b.start:b.to]}
		tables := map[string][]byte{}
		r := bytes.NewReader(t.box)
		var walk func(typ string, body, end int64) error
		walk = func(typ string, body, end int64) error {
			b := t.box[body:end]
			switch typ {
			case "mdia", "minf", "stbl", "tref":
				return eachBox(r, body, end, walk)
			case "stco", "co64", "stsc", "stsz", "stz2", "saio":
				tables[typ] = b
			case "chap":
				for ; len(b) >= 4; b = b[4:] {
					t.chap = append(t.chap, binary.BigEndian.Uint32(b))
				}
			case "hdlr":
				if len(b) >= 12 && t.handler == "" { // QuickTime has a second one, in minf
					t.handler = string(b[8:12])
				}
			case "tkhd":
				if at := tkhdID(b); len(b) >= at+4 {
					t.id = binary.BigEndian.Uint32(b[at:])
					t.enabled = b[3]&1 != 0
				}
			}
			return nil
		}
		if err := eachBox(r, boxHeader, int64(len(t.box)), walk); err != nil {
			return nil, false
		}
		if t.id == 0 || seen[t.id] || tables["saio"] != nil {
			return nil, false
		}
		seen[t.id] = true
		if t.chunks, ok = readChunks(tables); !ok {
			return nil, false
		}
		out = append(out, t)
	}
	return out, len(out) > 0
}

// tkhdID is where a track header has the track's id.
func tkhdID(tkhd []byte) int {
	if len(tkhd) > 0 && tkhd[0] == 1 { // 64-bit times come first
		return 20
	}
	return 12
}

// readChunks resolves where a track's media is. The size is -1 when only the
// place can be told.
func readChunks(tables map[string][]byte) ([]chunk, bool) {
	offsets, ok := chunkOffsets(tables)
	if !ok {
		return nil, false
	}
	out := make([]chunk, len(offsets))
	for i, at := range offsets {
		out[i] = chunk{at, -1}
	}
	sizes, ok := sampleSizes(tables["stsz"])
	stsc, ok2 := entries(tables["stsc"], 12)
	if !ok || !ok2 || len(stsc) == 0 {
		return out, true
	}
	run, sample := 0, 0
	for i := range out {
		for run+1 < len(stsc) && binary.BigEndian.Uint32(stsc[run+1]) <= uint32(i+1) {
			run++
		}
		out[i].size = 0
		for n := binary.BigEndian.Uint32(stsc[run][4:]); n > 0 && sample < len(sizes); n-- {
			out[i].size += int64(sizes[sample])
			sample++
		}
	}
	return out, true
}

// CanEditTracks reports whether EditTracks can work on the file at path: a
// complete, unfragmented and unencrypted MP4. Another one has to be written
// anew by ffmpeg first.
func CanEditTracks(path string) bool {
	if m, err := MissingBytes(path); err != nil || m != 0 {
		return false
	}
	c, err := openContainer(path, os.O_RDONLY)
	if err != nil {
		return false
	}
	defer c.f.Close()
	st, err := c.f.Stat()
	if err != nil || c.top[len(c.top)-1].to != st.Size() {
		return false
	}
	moovs := 0
	for _, b := range c.top {
		var size [4]byte
		if _, err := c.f.ReadAt(size[:], b.start); err != nil || binary.BigEndian.Uint32(size[:]) == 0 {
			return false // "to the end of the file"; nothing can follow it
		}
		switch b.typ {
		case "moov":
			moovs++
		case "moof":
			return false
		}
	}
	_, ok := c.tracks()
	return ok && moovs == 1
}

// EditTracks writes to dst the file at src without the tracks e names and with
// those of the file at add ("" for none), which are the chapter titles if e is
// about chapters and else all of them. Every other box stays as it is, but for
// the places of the media, which moves: moov comes first, then the new media,
// then the rest. CanEditTracks must hold for src.
//
// A new track takes the id of one that goes, so what refers to that still does.
func EditTracks(src, add, dst string, e TrackEdit) (err error) {
	from, err := openContainer(src, os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("reading the original: %w", err)
	}
	defer from.f.Close()
	all, ok := from.tracks()
	if !ok {
		return errors.New("the original's tracks cannot be read")
	}
	var fresh []track
	var chpl, media []byte
	scale := movieScale(from)
	if add != "" {
		if fresh, chpl, media, err = newTracks(add, e.Chapters, scale); err != nil {
			return err
		}
	}

	// What goes, and what the new tracks are called.
	drop := slices.Clone(e.Drop)
	if e.Chapters {
		var named []uint32
		for _, t := range all {
			named = append(named, t.chap...)
		}
		for _, t := range all {
			if slices.Contains(named, t.id) && (t.handler != "vide" || len(fresh) == 0) {
				drop = append(drop, t.id)
			}
		}
	}
	var kept, gone []track
	last := uint32(0)
	for _, t := range all {
		last = max(last, t.id)
		if slices.Contains(drop, t.id) {
			gone = append(gone, t)
		} else {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return errors.New("no track would be left")
	}
	lost := map[uint32]bool{}
	for _, t := range gone {
		lost[t.id] = true
	}
	for i := range fresh {
		if i < len(gone) {
			fresh[i].id = gone[i].id
			delete(lost, fresh[i].id)
		} else {
			last++
			fresh[i].id = last
		}
		tkhd := find(fresh[i].box, "tkhd")
		binary.BigEndian.PutUint32(tkhd[tkhdID(tkhd):], fresh[i].id)
		if !e.Chapters {
			// Shown by default only if no other of its kind is.
			tkhd[3] |= 1
			if slices.ContainsFunc(kept, func(t track) bool { return t.handler == fresh[i].handler && t.enabled }) {
				tkhd[3] &^= 1
			}
		}
	}

	// moov, with the media still where it was.
	var moov []byte
	var keptAt, freshAt [2]int
	put := func(at *[2]int, boxes ...[]byte) {
		at[0] = len(moov)
		for _, b := range boxes {
			moov = append(moov, b...)
		}
		at[1] = len(moov)
	}
	var boxesKept, boxesFresh [][]byte
	var pictures []uint32
	for _, t := range kept {
		pictures = append(pictures, t.chap...)
	}
	for _, t := range kept {
		var chapters []uint32
		if e.Chapters && len(fresh) > 0 && (t.handler == "vide" || t.handler == "soun") && !slices.Contains(pictures, t.id) {
			chapters = []uint32{fresh[0].id}
		}
		b, err := refer(t.box, lost, chapters)
		if err != nil {
			return err
		}
		boxesKept = append(boxesKept, b)
	}
	for _, t := range fresh {
		boxesFresh = append(boxesFresh, t.box)
	}
	wrote, described := false, false
	for _, b := range from.in {
		box := from.moov[b.start:b.to]
		switch {
		case b.typ == "trak":
			if !wrote {
				put(&keptAt, boxesKept...)
				put(&freshAt, boxesFresh...)
				wrote = true
			}
		case b.typ == "mvhd":
			box = slices.Clone(box)
			extend(box[b.body-b.start:], last+1, fresh)
			moov = append(moov, box...)
		case b.typ == "udta" && e.Chapters:
			if !described {
				rest, _, err := from.udta("chpl")
				if err != nil {
					return err
				}
				if described = true; len(chpl)+len(rest) > 0 {
					moov = appendBox(moov, "udta", chpl, rest)
				}
			}
		default:
			moov = append(moov, box...)
		}
	}
	if e.Chapters && !described && len(chpl) > 0 {
		moov = appendBox(moov, "udta", chpl)
	}
	size := int64(len(moov)) + boxHeader
	if size > math.MaxUint32 || int64(len(media))+boxHeader > math.MaxUint32 {
		return errors.New("the movie header is too large")
	}

	// The layout. Media that only tracks now gone had, which is that of an
	// earlier edit, goes with them.
	var head []byte
	rest := from.top
	if rest[0].typ == "ftyp" {
		head = make([]byte, rest[0].to)
		if _, err := from.f.ReadAt(head, 0); err != nil {
			return err
		}
		rest = rest[1:]
	}
	at := int64(len(head)) + size
	mediaAt := at + boxHeader
	if len(media) > 0 {
		at = mediaAt + int64(len(media))
	}
	var moves []move
	for _, b := range rest {
		if b.typ == "moov" || b.typ == "mdat" && holdsMedia(gone, b) && !holdsMedia(kept, b) {
			continue
		}
		moves = append(moves, move{b.start, b.to, at})
		at += b.to - b.start
	}
	if err := moveChunks(moov[keptAt[0]:keptAt[1]], func(v int64) (int64, bool) {
		for _, m := range moves {
			if v >= m.from && v < m.to {
				return v - m.from + m.at, true
			}
		}
		return v, false
	}); err != nil {
		return err
	}
	if err := moveChunks(moov[freshAt[0]:freshAt[1]], func(v int64) (int64, bool) { return v + mediaAt, true }); err != nil {
		return err
	}

	to, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, to.Close()) }()
	if _, err := to.Write(appendBox(head, "moov", moov)); err != nil {
		return err
	}
	if len(media) > 0 {
		if _, err := to.Write(appendBox(nil, "mdat", media)); err != nil {
			return err
		}
	}
	for _, m := range moves {
		if _, err := io.Copy(to, io.NewSectionReader(from.f, m.from, m.to-m.from)); err != nil {
			return err
		}
	}
	if m, err := MissingBytes(dst); err != nil || m != 0 {
		return fmt.Errorf("the new file failed its integrity check (missing %d bytes, %v)", m, err)
	}
	return to.Sync()
}

// move is a stretch of the original and where it starts in the new file.
type move struct{ from, to, at int64 }

// holdsMedia reports whether any media of the tracks is in box b.
func holdsMedia(tracks []track, b span) bool {
	return slices.ContainsFunc(tracks, func(t track) bool {
		return slices.ContainsFunc(t.chunks, func(c chunk) bool { return c.at >= b.start && c.at < b.to })
	})
}

// newTracks reads the tracks to add from the file at path, fitted to a movie of
// the given time scale: their boxes, with the places counted from the start of
// media, which is all their media in one, and the file's chapter list.
func newTracks(path string, chapters bool, scale uint32) (out []track, chpl, media []byte, err error) {
	c, err := openContainer(path, os.O_RDONLY)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading the new track: %w", err)
	}
	defer c.f.Close()
	all, ok := c.tracks()
	own := movieScale(c)
	if !ok || own == 0 || scale == 0 {
		return nil, nil, nil, errors.New("the new track cannot be read")
	}
	if chapters {
		_, had, err := c.udta("chpl")
		if err != nil {
			return nil, nil, nil, err
		}
		chpl = had["chpl"]
	}
	var named []uint32
	for _, t := range all {
		named = append(named, t.chap...)
	}
	for _, t := range all {
		if chapters && !slices.Contains(named, t.id) {
			continue
		}
		places := map[int64]int64{}
		for _, ch := range t.chunks {
			if ch.size < 0 {
				return nil, nil, nil, errors.New("the new track cannot be read")
			}
			b := make([]byte, ch.size)
			if _, err := c.f.ReadAt(b, ch.at); err != nil {
				return nil, nil, nil, err
			}
			places[ch.at] = int64(len(media))
			media = append(media, b...)
		}
		t.box = slices.Clone(t.box)
		if err := moveChunks(t.box, func(v int64) (int64, bool) { n, ok := places[v]; return n, ok }); err != nil {
			return nil, nil, nil, err
		}
		rescale(t.box, own, scale)
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, nil, nil, errors.New("the new track is missing")
	}
	return out, chpl, media, nil
}

// find is the body of the first box of a type anywhere in box's containers, for
// changing it in place.
func find(box []byte, typ string) []byte {
	var got []byte
	r := bytes.NewReader(box)
	var walk func(t string, body, end int64) error
	walk = func(t string, body, end int64) error {
		switch {
		case got != nil:
		case t == typ:
			got = box[body:end]
		case t == "trak" || t == "edts":
			return eachBox(r, body, end, walk)
		}
		return nil
	}
	_ = eachBox(r, 0, int64(len(box)), walk)
	return got
}

func movieScale(c *container) uint32 {
	for _, b := range c.in {
		if b.typ == "mvhd" {
			return fullBoxTimescale(bytes.NewReader(c.moov), b.body, b.to)
		}
	}
	return 0
}

// field is a time in the movie's units, 32 or 64 bits wide.
type field []byte

func (f field) get() uint64 {
	if len(f) == 8 {
		return binary.BigEndian.Uint64(f)
	}
	return uint64(binary.BigEndian.Uint32(f))
}

func (f field) set(v uint64) {
	if len(f) == 8 {
		binary.BigEndian.PutUint64(f, v)
	} else {
		binary.BigEndian.PutUint32(f, uint32(min(v, math.MaxUint32)))
	}
}

// tkhdDuration is a track header's duration.
func tkhdDuration(tkhd []byte) field {
	at := tkhdID(tkhd) + 8
	if tkhd[0] == 1 {
		return field(tkhd[at : at+8])
	}
	return field(tkhd[at : at+4])
}

// rescale changes the times a track has in units of the movie.
func rescale(trak []byte, from, to uint32) {
	conv := func(f field) { f.set((f.get()*uint64(to) + uint64(from)/2) / uint64(from)) }
	conv(tkhdDuration(find(trak, "tkhd")))
	elst := find(trak, "elst")
	if len(elst) < 8 {
		return
	}
	width, entry := 4, 12
	if elst[0] == 1 {
		width, entry = 8, 20
	}
	for at := 8; at+entry <= len(elst); at += entry {
		conv(field(elst[at : at+width]))
	}
}

// extend makes a movie header (mvhd) cover the new tracks.
func extend(mvhd []byte, next uint32, fresh []track) {
	width, at := 4, 16
	if mvhd[0] == 1 {
		width, at = 8, 24
	}
	d := field(mvhd[at : at+width])
	for _, t := range fresh {
		if v := tkhdDuration(find(t.box, "tkhd")).get(); v > d.get() {
			d.set(v)
		}
	}
	id := mvhd[len(mvhd)-4:]
	binary.BigEndian.PutUint32(id, max(next, binary.BigEndian.Uint32(id)))
}

// refer is a trak box that no longer refers to the tracks in lost, and does to
// chapters as its chapters.
func refer(trak []byte, lost map[uint32]bool, chapters []uint32) ([]byte, error) {
	r := bytes.NewReader(trak)
	in, err := boxes(r, boxHeader, int64(len(trak)))
	if err != nil {
		return nil, err
	}
	var refs []byte
	changed := len(chapters) > 0
	for _, b := range in {
		if b.typ != "tref" {
			continue
		}
		kinds, err := boxes(r, b.body, b.to)
		if err != nil {
			return nil, err
		}
		for _, k := range kinds {
			var ids []byte
			for at := k.body; at+4 <= k.to; at += 4 {
				id := binary.BigEndian.Uint32(trak[at:])
				if lost[id] {
					changed = true
				} else if k.typ != "chap" || !slices.Contains(chapters, id) {
					ids = append(ids, trak[at:at+4]...)
				}
			}
			if k.typ == "chap" {
				for _, id := range chapters {
					ids = binary.BigEndian.AppendUint32(ids, id)
				}
				chapters = nil
			}
			if len(ids) > 0 {
				refs = appendBox(refs, k.typ, ids)
			}
		}
	}
	if !changed {
		return slices.Clone(trak), nil
	}
	if len(chapters) > 0 {
		var ids []byte
		for _, id := range chapters {
			ids = binary.BigEndian.AppendUint32(ids, id)
		}
		refs = appendBox(refs, "chap", ids)
	}
	var body []byte
	for _, b := range in {
		if b.typ == "mdia" && len(refs) > 0 {
			body = appendBox(body, "tref", refs)
		}
		if b.typ != "tref" {
			body = append(body, trak[b.start:b.to]...)
		}
	}
	return appendBox(nil, "trak", body), nil
}
