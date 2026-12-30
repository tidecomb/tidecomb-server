package mp4tags

// Carrying a file's metadata through a remux (TC-0255). ffmpeg writes a new
// container from the parts it knows, so tags it has no name for are lost.
// Here the original's metadata boxes replace the ones ffmpeg wrote, whole.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
)

// span is one box of a file: its type, where it starts, and where its body
// does.
type span struct {
	typ             string
	start, body, to int64
}

// boxes lists the boxes in [start, end). A tail that is not a box is left out
// (see eachBox).
func boxes(r io.ReaderAt, start, end int64) ([]span, error) {
	var out []span
	at := start
	err := eachBox(r, start, end, func(typ string, body, to int64) error {
		out = append(out, span{typ, at, body, to})
		at = to
		return nil
	})
	return out, err
}

func appendBox(b []byte, typ string, body ...[]byte) []byte {
	n := 8
	for _, p := range body {
		n += len(p)
	}
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	b = append(b, typ...)
	for _, p := range body {
		b = append(b, p...)
	}
	return b
}

// container is an open MP4 with its top-level boxes and its moov in memory.
type container struct {
	f    *os.File
	top  []span
	moov []byte // the body
	at   span   // moov itself
	in   []span // moov's children, as offsets into moov
}

func openContainer(path string, flag int) (*container, error) {
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return nil, err
	}
	c := &container{f: f}
	if err := c.read(); err != nil {
		f.Close()
		return nil, err
	}
	return c, nil
}

func (c *container) read() error {
	st, err := c.f.Stat()
	if err != nil {
		return err
	}
	if c.top, err = boxes(c.f, 0, st.Size()); err != nil {
		return err
	}
	i := slices.IndexFunc(c.top, func(b span) bool { return b.typ == "moov" })
	if i < 0 {
		return errors.New("the file has no movie header (moov)")
	}
	c.at = c.top[i]
	c.moov = make([]byte, c.at.to-c.at.body)
	if _, err := c.f.ReadAt(c.moov, c.at.body); err != nil {
		return err
	}
	c.in, err = boxes(bytes.NewReader(c.moov), 0, int64(len(c.moov)))
	return err
}

// udta is the body of the movie's user data without the boxes named in drop,
// and those boxes. Bytes that are not a box, such as QuickTime's terminator,
// stay.
func (c *container) udta(drop ...string) (rest []byte, dropped map[string][]byte, err error) {
	dropped = map[string][]byte{}
	for _, u := range c.in {
		if u.typ != "udta" {
			continue
		}
		in, err := boxes(bytes.NewReader(c.moov), u.body, u.to)
		if err != nil {
			return nil, nil, err
		}
		at := u.body
		for _, b := range in {
			if slices.Contains(drop, b.typ) {
				rest = append(rest, c.moov[at:b.start]...)
				dropped[b.typ] = append(dropped[b.typ], c.moov[b.start:b.to]...)
				at = b.to
			}
		}
		rest = append(rest, c.moov[at:u.to]...)
	}
	return rest, dropped, nil
}

// looseText finds the title and the like that a QuickTime file keeps in udta
// itself, where an MP4 has them in its tag box: by type, the item of wrote, the
// tag box ffmpeg made of them. In an MP4 they cannot stay loose, because an edit
// changes the tag box and a reader would then show the old value beside the new.
func (c *container) looseText(wrote []byte) (map[string][]byte, error) {
	if len(wrote) == 0 { // a .mov, which keeps them
		return nil, nil
	}
	t, err := readTagBox(wrote[8:])
	if err != nil {
		return nil, err
	}
	items, err := boxes(bytes.NewReader(t.named), 0, int64(len(t.named)))
	if err != nil {
		return nil, err
	}
	loose := map[string][]byte{}
	for _, i := range items {
		if _, found, err := c.udta(i.typ); err != nil {
			return nil, err
		} else if len(found[i.typ]) > 0 {
			loose[i.typ] = t.named[i.start:i.to]
		}
	}
	return loose, nil
}

// addTag adds a named atom to the first tag box (meta) in tags that has a list,
// unless it is there already.
func addTag(tags []byte, typ string, item []byte) ([]byte, error) {
	r := bytes.NewReader(tags)
	metas, err := boxes(r, 0, int64(len(tags)))
	if err != nil {
		return nil, err
	}
	for _, m := range metas {
		t, err := readTagBox(tags[m.body:m.to])
		if err != nil {
			return nil, err
		}
		if t.has[typ] {
			return tags, nil
		}
	}
	for _, m := range metas {
		in, err := boxes(r, metaChildStart(r, m.body, m.to), m.to)
		if err != nil {
			return nil, err
		}
		for _, b := range in {
			if b.typ != "ilst" {
				continue
			}
			list := appendBox(nil, "ilst", tags[b.body:b.to], item)
			meta := appendBox(nil, "meta", tags[m.body:b.start], list, tags[b.to:m.to])
			return slices.Concat(tags[:m.start], meta, tags[m.to:]), nil
		}
	}
	return nil, errors.New("the file's tag box has no list of tags")
}

// HasMovie reports whether the file at path is an MP4 whose header can be read,
// whatever its name says.
func HasMovie(path string) bool {
	c, err := openContainer(path, os.O_RDONLY)
	if err != nil {
		return false
	}
	c.f.Close()
	return true
}

// movieMetadata are the boxes beside the tracks that describe the movie.
var movieMetadata = []string{"udta", "meta", "uuid"}

// CarryMetadata makes the metadata of the file at dst, an ffmpeg remux of src,
// that of src: its tags, covers, camera, location and XMP, byte for byte. The
// chapter list stays dst's. It also puts moov first, so that a browser can
// seek; the remux must have left it last, that is, be made without
// "-movflags +faststart", which costs the same second pass over the file.
//
// It rewrites dst in place, so dst must be a work copy. It does not carry what
// is stored per track.
func CarryMetadata(src, dst string) (err error) {
	from, err := openContainer(src, os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("reading the original's metadata: %w", err)
	}
	defer from.f.Close()
	to, err := openContainer(dst, os.O_RDWR)
	if err != nil {
		return fmt.Errorf("reading the new file: %w", err)
	}
	defer func() { err = errors.Join(err, to.f.Close()) }()
	if to.top[0].typ != "ftyp" || to.top[len(to.top)-1].typ != "moov" {
		return errors.New("the new file is not laid out as expected: moov is not last")
	}

	// The movie header: dst's tracks, src's description.
	var moov []byte
	for _, b := range to.in {
		if !slices.Contains(movieMetadata, b.typ) {
			moov = append(moov, to.moov[b.start:b.to]...)
		}
	}
	tracks := moov
	_, had, err := from.udta("meta")
	if err != nil {
		return err
	}
	_, own, err := to.udta("chpl", "meta")
	if err != nil {
		return err
	}
	// A file without a tag box gets the one ffmpeg wrote, which is what lets
	// kid3 edit it.
	tags := had["meta"]
	if len(tags) == 0 {
		tags = own["meta"]
	}
	loose, err := from.looseText(own["meta"])
	if err != nil {
		return err
	}
	for typ, item := range loose {
		if tags, err = addTag(tags, typ, item); err != nil {
			return err
		}
	}
	udta, drop := append(own["chpl"], tags...), slices.AppendSeq([]string{"chpl", "meta"}, maps.Keys(loose))
	kept, _, err := from.udta(drop...)
	if err != nil {
		return err
	}
	if udta = append(udta, kept...); len(udta) > 0 {
		moov = appendBox(moov, "udta", udta)
	}
	for _, b := range from.in {
		if b.typ == "meta" || b.typ == "uuid" {
			moov = append(moov, from.moov[b.start:b.to]...)
		}
	}
	shift := int64(len(moov)) + 8
	if shift > math.MaxUint32 {
		return errors.New("the movie header is too large")
	}
	if err := shiftChunks(moov[:len(tracks)], 0, shift); err != nil {
		return err
	}

	// Everything between ftyp and the old moov moves up to make room.
	start, end := to.top[0].to, to.at.start
	if err := moveUp(to.f, start, end, shift); err != nil {
		return err
	}
	if _, err := to.f.WriteAt(appendBox(nil, "moov", moov), start); err != nil {
		return err
	}
	end += shift
	// XMP lives in a uuid box beside moov.
	for _, b := range from.top {
		if b.typ != "uuid" {
			continue
		}
		n, err := io.Copy(io.NewOffsetWriter(to.f, end), io.NewSectionReader(from.f, b.start, b.to-b.start))
		if err != nil {
			return err
		}
		end += n
	}
	if err := to.f.Truncate(end); err != nil {
		return err
	}
	if m, err := MissingBytes(dst); err != nil || m != 0 {
		return fmt.Errorf("the new file failed its integrity check (missing %d bytes, %v)", m, err)
	}
	return nil
}

// MapAll is the ffmpeg arguments that map every stream of the file at path but
// its chapter titles. ffmpeg writes those again as a track of its own, and
// mapped as well the old track would stay as a dead one.
func MapAll(path string) ([]string, error) {
	ids, err := chapterTracks(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", filepath.Base(path), err)
	}
	args := []string{"-map", "0"}
	for _, id := range ids {
		args = append(args, "-map", fmt.Sprintf("-0:i:%d", id))
	}
	return args, nil
}

// chapterTracks are the ids of the tracks that hold the file's chapter titles.
func chapterTracks(path string) ([]uint32, error) {
	c, err := openContainer(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer c.f.Close()
	r := bytes.NewReader(c.moov)
	named := map[uint32]bool{} // by a track's chap reference
	var ids []uint32
	for _, trak := range c.in {
		if trak.typ != "trak" {
			continue
		}
		var id uint32
		var handler string
		var walk func(typ string, body, end int64) error
		walk = func(typ string, body, end int64) error {
			b := c.moov[body:end]
			switch {
			case typ == "tref" || typ == "mdia":
				return eachBox(r, body, end, walk)
			case typ == "chap":
				for ; len(b) >= 4; b = b[4:] {
					named[binary.BigEndian.Uint32(b)] = true
				}
			case typ == "hdlr" && len(b) >= 12:
				handler = string(b[8:12])
			case typ == "tkhd" && len(b) >= 24:
				id = binary.BigEndian.Uint32(b[12:])
				if b[0] == 1 { // 64-bit times come first
					id = binary.BigEndian.Uint32(b[20:])
				}
			}
			return nil
		}
		if err := eachBox(r, trak.body, trak.to, walk); err != nil {
			return nil, err
		}
		if handler != "vide" { // the chapters' pictures
			ids = append(ids, id)
		}
	}
	return slices.DeleteFunc(ids, func(id uint32) bool { return !named[id] }), nil
}

// shiftChunks adds by to every chunk offset in the tracks of a moov body that
// is at or past from.
func shiftChunks(moov []byte, from, by int64) error {
	return moveChunks(moov, func(v int64) (int64, bool) { return v + by, v >= from })
}

// moveChunks changes the chunk offsets in the tracks of a moov body to what to
// says, where it says anything.
func moveChunks(moov []byte, to func(int64) (int64, bool)) error {
	r := bytes.NewReader(moov)
	var walk func(start, end int64) error
	walk = func(start, end int64) error {
		return eachBox(r, start, end, func(typ string, body, end int64) error {
			width := int64(4)
			switch typ {
			case "trak", "mdia", "minf", "stbl":
				return walk(body, end)
			case "stco":
			case "co64":
				width = 8
			case "saio": // encrypted media; more offsets, not handled
				return errors.New("the file is encrypted")
			default:
				return nil
			}
			if end-body < 8 {
				return errors.New("a chunk offset table cannot be read")
			}
			n := int64(binary.BigEndian.Uint32(moov[body+4:]))
			if n > (end-body-8)/width {
				return errors.New("a chunk offset table cannot be read")
			}
			for at := body + 8; at < body+8+n*width; at += width {
				if width == 8 {
					if v, ok := to(int64(binary.BigEndian.Uint64(moov[at:]))); ok {
						binary.BigEndian.PutUint64(moov[at:], uint64(v))
					}
					continue
				}
				v, ok := to(int64(binary.BigEndian.Uint32(moov[at:])))
				if !ok {
					continue
				}
				if v > math.MaxUint32 {
					return errors.New("the file is too close to 4 GB to be rewritten")
				}
				binary.BigEndian.PutUint32(moov[at:], uint32(v))
			}
			return nil
		})
	}
	return walk(0, int64(len(moov)))
}

// moveUp moves the bytes in [start, end) by bytes further on, last first,
// because the ranges overlap.
func moveUp(f *os.File, start, end, by int64) error {
	buf := make([]byte, 4<<20)
	for end > start {
		n := min(int64(len(buf)), end-start)
		end -= n
		if _, err := f.ReadAt(buf[:n], end); err != nil {
			return err
		}
		if _, err := f.WriteAt(buf[:n], end+by); err != nil {
			return err
		}
	}
	return nil
}
