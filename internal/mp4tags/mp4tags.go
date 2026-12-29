package mp4tags

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// containerExts are the extensions carrying an MP4 container, whose
// descriptive metadata lives in moov.udta.meta.ilst and is therefore
// readable by this package. Audio and video both appear here on purpose:
// .m4a/.m4b are audio and .m4v/.mp4/.mov are video, but all five share
// one container format, and it is the *container* that decides how tags
// are stored. See IsContainer.
var containerExts = map[string]bool{
	".m4a": true, ".m4b": true, ".m4v": true, ".mov": true, ".mp4": true,
}

// IsContainer reports whether path names an MP4-container file, by
// extension.
//
// Callers need this to decide whether ParseFile is the right reader for a
// file at all. Content sniffing cannot answer that question: ParseFile and
// MetaFormat are both deliberately tolerant of malformed boxes, so a
// non-MP4 file parses as empty rather than failing, and MetaFormat returns
// FormatNone for a genuine-but-untagged MP4 and for an mp3 alike. The
// extension is the only signal that separates the two.
func IsContainer(path string) bool {
	return containerExts[strings.ToLower(filepath.Ext(path))]
}

// MissingBytes reports how far the file's top-level box chain runs past the
// end of the file: 0 for an intact file, and the shortfall for a truncated
// one. An unreadable file is an error, not a verdict.
//
// This is the one integrity question a tag writer must ask. TagLib does not
// always edit tags in place — when the metadata grows past the padding a file
// happens to carry, it shifts everything after the insertion point and
// lengthens the file — so a write that does not fully land leaves a file
// whose moov is correct and complete, whose stco offsets all point at the
// shifted data, and whose mdat simply ends early. Every header-level check
// passes on such a file: ffprobe reports the right codec and duration, tag
// round-trips succeed, and only playback of the final seconds fails. Compare
// the declared chain against the actual size and the shortfall is exact.
// (Seen 2026-08-15: a rating write on an exFAT volume left a video 987 bytes
// short — precisely the amount its moov had grown.)
//
// Deliberately strict where the readers are tolerant: eachBox and walk stop
// silently at a box that overruns its parent so that a trailing oddity cannot
// discard the tags already parsed, which is the right call for reading and
// the exact reason a truncated file reads as healthy.
func MissingBytes(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()

	var hdr [16]byte
	for pos := int64(0); pos+8 <= size; {
		if _, err := f.ReadAt(hdr[:8], pos); err != nil {
			return 0, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		hdrLen := int64(8)
		switch boxSize {
		case 0:
			// "to end of file" — by definition it cannot overrun.
			return 0, nil
		case 1:
			if _, err := f.ReadAt(hdr[8:16], pos+8); err != nil {
				return 0, err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrLen = 16
		}
		if boxSize < hdrLen {
			// Not a box chain at all (or not one this cares about): report no
			// shortfall rather than inventing one from a bad read.
			return 0, nil
		}
		if pos+boxSize > size {
			return pos + boxSize - size, nil
		}
		pos += boxSize
	}
	return 0, nil
}

// TagPadding reports the bytes of free space TagLib can grow the tag region
// into without moving anything: the 'free'/'skip' boxes sitting beside ilst
// inside udta/meta. A file with no meta box, or none of that padding, gets 0.
//
// This is what separates a cheap tag edit from an expensive one. TagLib parks
// padding next to ilst the first time it writes a file — measured on an iPhone
// clip, 934 bytes — and every later edit that fits inside it is a plain
// overwrite of ~1 KB: the mdat never moves and the file never changes length.
// An edit that does NOT fit has to shift every byte after the insertion point
// instead, which for a 17-second clip meant rewriting 7.9 MB to store a star
// rating, and for a feature-length video means rewriting gigabytes.
//
// A pristine file has no padding at all (its ilst holds only the encoder tag,
// with nothing after it), so a file's first write is always the expensive
// kind and every subsequent one is nearly free. That asymmetry is what lets a
// caller pay for safety exactly where the write is already slow.
func TagPadding(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	var padding int64
	err = eachBox(f, 0, info.Size(), func(typ string, body, bodyEnd int64) error {
		if typ != "moov" {
			return nil
		}
		return eachBox(f, body, bodyEnd, func(t string, b, be int64) error {
			if t != "udta" {
				return nil
			}
			return eachBox(f, b, be, func(ut string, ub, ube int64) error {
				if ut != "meta" {
					return nil
				}
				return eachBox(f, metaChildStart(f, ub, ube), ube, func(mt string, mb, mbe int64) error {
					if mt == "free" || mt == "skip" {
						padding += mbe - mb + 8 // body plus the header it could reuse
					}
					return nil
				})
			})
		})
	})
	if err != nil {
		return 0, err
	}
	return padding, nil
}

// Well-known ilst atom names. 0xa9 is the single-byte "©" prefix used
// by the container format.
const (
	atomTitle       = "\xa9nam"
	atomArtist      = "\xa9ART"
	atomAlbum       = "\xa9alb"
	atomAlbumArtist = "aART"
	atomGenre       = "\xa9gen"
	atomComment     = "\xa9cmt"
	atomDate        = "\xa9day"
	atomRating      = "rate"
	atomKeywords    = "keyw"
	atomFreeform    = "----"
)

// Tags holds the descriptive metadata found in one file. Zero values
// mean the tag was absent. Freeform holds ----:mean:NAME atoms keyed
// by upper-cased NAME (e.g. "CATALOGNUMBER").
type Tags struct {
	Title       string
	Artist      string
	Album       string
	AlbumArtist string
	Genre       string
	Comment     string
	Date        string
	Rating      string // raw value of the 'rate' atom, e.g. "80" or "255"
	Keywords    string // comma-separated keyword list, from the iTunes 'keyw' atom or a freeform ----:keywords atom
	Freeform    map[string]string

	freeform []FreeformTag // Freeform with the names as stored
}

// CatalogNumber returns the CATALOGNUMBER freeform tag, if present.
func (t *Tags) CatalogNumber() string { return t.Freeform["CATALOGNUMBER"] }

// Format identifies which metadata convention an MP4's moov/udta/meta box
// uses. FormatKeys files (QuickTime 'mdta' handler + a 'keys' table with an
// integer-indexed ilst) are invisible to TagLib/kid3 and to this package's
// ParseFile, which key ilst items by name (©nam …); they must be normalized
// to FormatITunes to become readable and editable. See
// TC-0001.
type Format int

const (
	FormatNone   Format = iota // no moov/udta/meta metadata box
	FormatITunes               // iTunes-style named ilst (handler 'mdir')
	FormatKeys                 // QuickTime keys-indexed ilst, no named atoms (handler 'mdta')
	FormatHybrid               // handler 'mdta' but the ilst also carries named atoms
)

func (f Format) String() string {
	switch f {
	case FormatITunes:
		return "itunes"
	case FormatKeys:
		return "keys"
	case FormatHybrid:
		return "hybrid"
	default:
		return "none"
	}
}

// MetaFormat reports the metadata convention used by the file's
// moov/udta/meta box. It reads only the box headers (not tag values), so it
// is cheap. A file with no such box (or an unreadable one) is FormatNone.
func MetaFormat(path string) (Format, error) {
	f, err := os.Open(path)
	if err != nil {
		return FormatNone, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return FormatNone, err
	}
	handler, hasIlst, hasNamed, err := udtaMeta(f, 0, info.Size())
	if err != nil {
		return FormatNone, fmt.Errorf("parsing mp4 atoms: %w", err)
	}
	switch {
	case handler == "mdta" && hasNamed:
		// Handler is QuickTime 'mdta' but the ilst also carries named iTunes
		// atoms (©nam, ©ART, …) — a hybrid ffmpeg can produce. mp4tags and
		// newer TagLib can read it, but older TagLib/kid3 (which key off the
		// 'mdta' handler) silently refuse to write it, so it still needs
		// normalizing to a plain 'mdir' handler. The named atoms are the
		// authoritative values (normalization restores them, so an ffmpeg
		// remux cannot bake in wrong values re-derived from the keys table).
		// See TC-0001.
		return FormatHybrid, nil
	case handler == "mdta":
		return FormatKeys, nil
	case hasNamed || hasIlst || handler == "mdir":
		return FormatITunes, nil
	default:
		return FormatNone, nil
	}
}

// udtaMeta locates moov/udta/meta and reports its handler type (from the
// 'hdlr' box), whether it contains an 'ilst', and whether that ilst holds any
// named iTunes atom. handler is "" when no moov/udta/meta box is found.
//
// Only a 'meta' box that is a direct child of 'udta' is inspected: ffmpeg also
// writes movie- and track-level QuickTime 'meta' boxes (moov/meta, trak/meta)
// with an 'mdta' handler, which are not the descriptive-tag box and must not
// be mistaken for the udta/meta handler (that would misclassify a standard
// 'mdir' file as a hybrid).
func udtaMeta(r io.ReaderAt, start, end int64) (handler string, hasIlst, hasNamed bool, err error) {
	err = eachBox(r, start, end, func(typ string, body, bodyEnd int64) error {
		switch typ {
		case "moov":
			h, il, nm, e := udtaMeta(r, body, bodyEnd)
			if e != nil {
				return e
			}
			if h != "" || il {
				handler, hasIlst = h, il
			}
			if nm {
				hasNamed = true
			}
			return nil
		case "udta":
			return eachBox(r, body, bodyEnd, func(t string, b, be int64) error {
				if t != "meta" {
					return nil
				}
				return eachBox(r, metaChildStart(r, b, be), be, func(mt string, mb, mbe int64) error {
					switch mt {
					case "hdlr":
						var ht [4]byte
						// handler_type is at box body offset 8 (4 version/flags +
						// 4 pre_defined); body already points past the 8-byte header.
						if _, e := r.ReadAt(ht[:], mb+8); e == nil {
							handler = string(ht[:])
						}
					case "ilst":
						hasIlst = true
						// A named iTunes atom (©nam, aART, rate, ----, …) has a
						// non-zero leading type byte; QuickTime keys items are
						// integer indexes whose high byte is zero.
						_ = eachBox(r, mb, mbe, func(it string, _, _ int64) error {
							if len(it) > 0 && it[0] != 0x00 {
								hasNamed = true
							}
							return nil
						})
					}
					return nil
				})
			})
		}
		return nil
	})
	return handler, hasIlst, hasNamed, err
}

// metaChildStart returns the offset at which a 'meta' box's child boxes begin.
// An ISO 'meta' is a FullBox — 4 bytes of version/flags precede its children —
// but Apple/QuickTime 'meta' boxes (ffmpeg writes these at the movie and track
// level) omit those 4 bytes and begin with child boxes immediately. Treating
// the latter as a FullBox misaligns the parse by 4 bytes and yields a bogus
// box, which previously aborted the whole read and lost the file's real tags.
// The first child of a 'meta' is always 'hdlr'; use its position to tell the
// two layouts apart, defaulting to the ISO layout.
func metaChildStart(r io.ReaderAt, body, bodyEnd int64) int64 {
	var t [4]byte
	// QuickTime: first child box begins at body, so its type field is at body+4.
	if body+8 <= bodyEnd {
		if _, err := r.ReadAt(t[:], body+4); err == nil && string(t[:]) == "hdlr" {
			return body
		}
	}
	// ISO FullBox (default): version/flags occupy body..body+4, first child at body+4.
	return body + 4
}

// EachBox is eachBox for other packages that read MP4 structure
// (internal/editlist), so the codebase keeps one box reader rather than two
// that could disagree about a malformed box.
func EachBox(r io.ReaderAt, start, end int64, fn func(typ string, body, bodyEnd int64) error) error {
	return eachBox(r, start, end, fn)
}

// eachBox iterates the boxes in [start, end), invoking fn(type, bodyStart,
// bodyEnd) for each. It does not descend; fn decides whether to recurse.
func eachBox(r io.ReaderAt, start, end int64, fn func(typ string, body, bodyEnd int64) error) error {
	var hdr [16]byte
	pos := start
	for pos+8 <= end {
		if _, err := r.ReadAt(hdr[:8], pos); err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		hdrLen := int64(8)
		switch size {
		case 0:
			size = end - pos
		case 1:
			if _, err := r.ReadAt(hdr[8:16], pos+8); err != nil {
				return err
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrLen = 16
		}
		if size < hdrLen || pos+size > end {
			// Best effort: a malformed/opaque box (e.g. a non-standard trailing
			// atom) stops this level rather than failing the whole read, so tags
			// already parsed before it are kept instead of discarded.
			return nil
		}
		if err := fn(typ, pos+hdrLen, pos+size); err != nil {
			return err
		}
		pos += size
	}
	return nil
}

// ParseFile reads the ilst tags from an MP4 file. A file without any
// metadata atoms yields zero-value Tags and no error.
func ParseFile(path string) (*Tags, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	tags := &Tags{Freeform: map[string]string{}}
	if err := walk(f, 0, info.Size(), nil, tags); err != nil {
		return nil, fmt.Errorf("parsing mp4 atoms: %w", err)
	}
	return tags, nil
}

// walk iterates the boxes in [start, end), descending into the
// containers on the path to ilst. parent is the enclosing box type.
func walk(r io.ReaderAt, start, end int64, path []string, tags *Tags) error {
	var hdr [16]byte
	pos := start
	for pos+8 <= end {
		if _, err := r.ReadAt(hdr[:8], pos); err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		hdrLen := int64(8)
		switch size {
		case 0: // box extends to end of enclosing box
			size = end - pos
		case 1: // 64-bit largesize
			if _, err := r.ReadAt(hdr[8:16], pos+8); err != nil {
				return err
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrLen = 16
		}
		if size < hdrLen || pos+size > end {
			// Best effort: stop at a malformed/opaque box, keeping tags parsed
			// so far, instead of discarding the whole read (see eachBox).
			return nil
		}
		inIlst := len(path) > 0 && path[len(path)-1] == "ilst"
		switch {
		case typ == "moov" || typ == "udta" || typ == "ilst":
			if err := walk(r, pos+hdrLen, pos+size, append(path, typ), tags); err != nil {
				return err
			}
		case typ == "meta":
			// meta children may or may not follow 4 bytes of FullBox
			// version/flags (ISO vs QuickTime layout) — see metaChildStart.
			if err := walk(r, metaChildStart(r, pos+hdrLen, pos+size), pos+size, append(path, typ), tags); err != nil {
				return err
			}
		case inIlst:
			if err := readItem(r, typ, pos+hdrLen, pos+size, tags); err != nil {
				return err
			}
		}
		pos += size
	}
	return nil
}

// readItem parses one ilst entry: its 'data' payload plus, for
// freeform "----" entries, the 'name' box.
func readItem(r io.ReaderAt, typ string, start, end int64, tags *Tags) error {
	var name, value string
	var hdr [8]byte
	pos := start
	for pos+8 <= end {
		if _, err := r.ReadAt(hdr[:], pos); err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		sub := string(hdr[4:8])
		if size < 8 || pos+size > end {
			return fmt.Errorf("malformed %q sub-box at offset %d", typ, pos)
		}
		body := make([]byte, size-8)
		if _, err := r.ReadAt(body, pos+8); err != nil {
			return err
		}
		switch sub {
		case "name": // freeform tag name after 4 bytes version/flags
			if len(body) > 4 {
				name = string(body[4:])
			}
		case "data": // 4 bytes type, 4 bytes locale, then payload
			if len(body) >= 8 {
				value = decodeData(binary.BigEndian.Uint32(body[0:4]), body[8:])
			}
		}
		pos += size
	}

	switch typ {
	case atomTitle:
		tags.Title = value
	case atomArtist:
		tags.Artist = value
	case atomAlbum:
		tags.Album = value
	case atomAlbumArtist:
		tags.AlbumArtist = value
	case atomGenre:
		tags.Genre = value
	case atomComment:
		tags.Comment = value
	case atomDate:
		tags.Date = value
	case atomRating:
		tags.Rating = value
	case atomKeywords:
		tags.Keywords = value
	case atomFreeform:
		if name != "" && value != "" {
			up := strings.ToUpper(name)
			tags.Freeform[up] = value
			tags.freeform = append(tags.freeform, FreeformTag{name, value})
			// Keywords are written two ways in the wild: the standard iTunes
			// 'keyw' atom (handled above) and a freeform ----:…:keywords atom
			// (what kid3-cli writes). Accept either so a kid3 write reads back.
			if up == "KEYWORDS" && tags.Keywords == "" {
				tags.Keywords = value
			}
		}
	}
	return nil
}

// decodeData renders a data atom payload as a string. Type 1 is UTF-8
// text; small payloads of the integer types (and the "implicit" type 0,
// which Kid3 uses for 'rate') are rendered as decimal.
func decodeData(dtype uint32, payload []byte) string {
	switch dtype {
	case 1:
		return string(payload)
	case 0, 21, 22:
		if n := len(payload); n > 0 && n <= 8 {
			var v uint64
			for _, b := range payload {
				v = v<<8 | uint64(b)
			}
			return fmt.Sprintf("%d", v)
		}
		return string(payload)
	default:
		return string(payload)
	}
}
