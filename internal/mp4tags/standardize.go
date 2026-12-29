package mp4tags

// Turning a movie's descriptive tags into the one form kid3 can edit (TC-0001,
// TC-0255), by rewriting the header and nothing else.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

// named says which iTunes atom holds what ffmpeg stores under a QuickTime key,
// and how; the pairs are those of ffmpeg's own mov muxer. A key without one
// stays a key.
var named = map[string]struct {
	atom string
	size int // of a number, in bytes; 0 for text
	pair bool
}{
	"title":            {atom: "\xa9nam"},
	"artist":           {atom: "\xa9ART"},
	"album_artist":     {atom: "aART"},
	"composer":         {atom: "\xa9wrt"},
	"album":            {atom: "\xa9alb"},
	"date":             {atom: "\xa9day"},
	"encoding_tool":    {atom: "\xa9too"},
	"comment":          {atom: "\xa9cmt"},
	"genre":            {atom: "\xa9gen"},
	"copyright":        {atom: "cprt"},
	"grouping":         {atom: "\xa9grp"},
	"lyrics":           {atom: "\xa9lyr"},
	"description":      {atom: "desc"},
	"synopsis":         {atom: "ldes"},
	"show":             {atom: "tvsh"},
	"episode_id":       {atom: "tven"},
	"network":          {atom: "tvnn"},
	"keywords":         {atom: "keyw"},
	"episode_sort":     {atom: "tves", size: 4},
	"season_number":    {atom: "tvsn", size: 4},
	"media_type":       {atom: "stik", size: 1},
	"hd_video":         {atom: "hdvd", size: 1},
	"gapless_playback": {atom: "pgap", size: 1},
	"compilation":      {atom: "cpil", size: 1},
	"tmpo":             {atom: "tmpo", size: 2},
	"track":            {atom: "trkn", size: 8, pair: true},
	"disc":             {atom: "disk", size: 6, pair: true},
}

// locationKey is the key every reader and exiftool know for a location.
// ffmpeg's own name for it, "location", would stay behind with the old place
// once the location is edited.
const locationKey = "com.apple.quicktime.location.ISO6709"

// key is one entry of a QuickTime keys table with its value.
type key struct {
	space, name string
	item        []byte // the body of its ilst entry
}

// atom is the entry as a named atom, if there is one that can hold its value.
func (k key) atom() (typ string, body []byte, ok bool) {
	n, known := named[strings.ToLower(k.name)]
	// One data box with text (type 1) in it.
	if !known || len(k.item) < 16 || int(binary.BigEndian.Uint32(k.item)) != len(k.item) ||
		string(k.item[4:8]) != "data" || binary.BigEndian.Uint32(k.item[8:]) != 1 {
		return "", nil, false
	}
	if n.size == 0 {
		return n.atom, k.item, true
	}
	value := string(k.item[16:])
	data := make([]byte, 8, 16) // type and locale
	if n.pair {
		first, second, _ := strings.Cut(value, "/")
		a, err := strconv.ParseUint(first, 10, 16)
		b, err2 := strconv.ParseUint(second, 10, 16)
		if err != nil || (second != "" && err2 != nil) {
			return "", nil, false
		}
		data = binary.BigEndian.AppendUint16(append(data, 0, 0), uint16(a))
		data = binary.BigEndian.AppendUint16(data, uint16(b))
		data = append(data, make([]byte, n.size-6)...)
	} else {
		v, err := strconv.ParseUint(value, 10, n.size*8)
		if err != nil {
			return "", nil, false
		}
		data[3] = 21 // a big-endian integer
		data = append(data, binary.BigEndian.AppendUint64(nil, v)[8-n.size:]...)
	}
	return n.atom, appendBox(nil, "data", data), true
}

// tagBox is what the bodies of a movie's meta boxes hold.
type tagBox struct {
	named []byte          // the named atoms, whole
	has   map[string]bool // their types
	keys  []key
	other []byte // boxes that are neither tags nor their scaffolding
}

func readTagBox(meta []byte) (*tagBox, error) {
	t := &tagBox{has: map[string]bool{}}
	r := bytes.NewReader(meta)
	in, err := boxes(r, metaChildStart(r, 0, int64(len(meta))), int64(len(meta)))
	if err != nil {
		return nil, err
	}
	var table []key
	for _, b := range in {
		if b.typ != "keys" || b.to-b.body < 8 {
			continue
		}
		entries, err := boxes(r, b.body+8, b.to)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			table = append(table, key{space: e.typ, name: string(meta[e.body:e.to])})
		}
	}
	for _, b := range in {
		switch b.typ {
		case "hdlr", "keys", "free":
		case "ilst":
			items, err := boxes(r, b.body, b.to)
			if err != nil {
				return nil, err
			}
			for _, i := range items {
				if i.typ[0] != 0 {
					t.named = append(t.named, meta[i.start:i.to]...)
					t.has[i.typ] = true
					continue
				}
				n := binary.BigEndian.Uint32([]byte(i.typ))
				if n == 0 || int64(n) > int64(len(table)) {
					return nil, errors.New("a tag has no name in the file's keys table")
				}
				k := table[n-1]
				k.item = meta[i.body:i.to]
				t.keys = append(t.keys, k)
			}
		default:
			t.other = append(t.other, meta[b.start:b.to]...)
		}
	}
	return t, nil
}

// handler is a metadata handler box of the given type.
func handler(typ, maker string) []byte {
	return appendBox(nil, "hdlr", make([]byte, 8), []byte(typ), []byte(maker), make([]byte, 9))
}

// StandardizeTags rewrites the descriptive tags of the file at path
// (moov/udta/meta) as standard iTunes ones. Named atoms are kept byte for byte
// and win over a key for the same thing, which an edit has left behind. A key
// becomes the named atom ffmpeg would write for it; one that has none, or whose
// value does not fit, moves to a keys box in moov itself, where cameras and
// phones keep theirs. Everything else in the file stays as it is.
//
// It rewrites the file in place, so path must be a work copy.
func StandardizeTags(path string) (err error) {
	c, err := openContainer(path, os.O_RDWR)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.f.Close()) }()

	rest, old, err := c.udta("meta")
	if err != nil {
		return err
	}
	metas, err := boxes(bytes.NewReader(old["meta"]), 0, int64(len(old["meta"])))
	if err != nil {
		return err
	}
	var atoms, other, names, values []byte
	left := uint32(0)
	for _, m := range metas {
		t, err := readTagBox(old["meta"][m.body:m.to])
		if err != nil {
			return err
		}
		atoms, other = append(atoms, t.named...), append(other, t.other...)
		done := map[string]bool{}
		for _, k := range t.keys {
			typ, body, ok := k.atom()
			if n := named[strings.ToLower(k.name)].atom; n != "" && t.has[n] {
				continue
			}
			if ok && !done[typ] {
				done[typ] = true
				atoms = appendBox(atoms, typ, body)
				continue
			}
			if strings.EqualFold(k.name, "location") {
				k.name = locationKey
			}
			left++
			names = appendBox(names, k.space, []byte(k.name))
			values = appendBox(values, string(binary.BigEndian.AppendUint32(nil, left)), k.item)
		}
	}

	tags := appendBox(nil, "meta", make([]byte, 4), handler("mdir", "appl"), appendBox(nil, "ilst", atoms), other)
	var moov []byte
	for _, b := range c.in {
		if b.typ != "udta" {
			moov = append(moov, c.moov[b.start:b.to]...)
		}
	}
	// The tags come first: QuickTime ends udta with a zero that stops a reader.
	moov = appendBox(moov, "udta", tags, rest)
	if left > 0 {
		moov = appendBox(moov, "meta", handler("mdta", "\x00\x00\x00\x00"),
			appendBox(nil, "keys", make([]byte, 4), binary.BigEndian.AppendUint32(nil, left), names),
			appendBox(nil, "ilst", values))
	}
	return c.replaceMoov(path, moov)
}

// replaceMoov writes a new movie header where the old one is. A shorter one is
// padded; for a longer one everything after it moves up.
func (c *container) replaceMoov(path string, moov []byte) error {
	room := c.at.to - c.at.start
	size := int64(len(moov)) + 8
	if size > math.MaxUint32 {
		return errors.New("the movie header is too large")
	}
	pad, by := room-size, int64(0)
	if pad < 0 {
		pad, by = 0, -pad
	} else if pad > 0 && pad < 8 { // too small for a box
		pad, by = pad+8, 8
	}
	if by > 0 {
		if slices.ContainsFunc(c.top, func(b span) bool { return b.typ == "moof" }) {
			return errors.New("the file is fragmented, so its header cannot grow")
		}
		if err := shiftChunks(moov, c.at.to, by); err != nil {
			return err
		}
		end, err := c.f.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		if err := moveUp(c.f, c.at.to, end, by); err != nil {
			return err
		}
	}
	b := appendBox(nil, "moov", moov)
	if pad > 0 {
		b = appendBox(b, "free", make([]byte, pad-8))
	}
	if _, err := c.f.WriteAt(b, c.at.start); err != nil {
		return err
	}
	if m, err := MissingBytes(path); err != nil || m != 0 {
		return fmt.Errorf("the new file failed its integrity check (missing %d bytes, %v)", m, err)
	}
	return c.f.Sync()
}
