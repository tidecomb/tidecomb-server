// Package id3 reads the POPM (Popularimeter) frame from an ID3v2 tag.
//
// A native parser is required for the same reason internal/mp4tags exists:
// ffprobe does not report POPM at all, so an mp3's star rating is otherwise
// invisible to the scanner. Shelling out to kid3-cli or exiftool would work
// but costs a process per file, and the metadata phase already runs one
// ffprobe per file over libraries of tens of thousands — so the rating is
// parsed in-process instead.
//
// Only POPM is read. Every other descriptive tag in an mp3 already arrives
// through ffprobe's container tags (see internal/scan.fillTagsFromProbe);
// POPM is the single field ffprobe drops.
//
// An ID3v2 tag does not always start at byte 0. In .mp3 and raw ADTS .aac it
// does, but a .wav is a RIFF file whose tag lives inside an "ID3 " chunk
// somewhere after the audio data — which is where kid3 writes it, and where
// a reader that only looks at the start of the file will never find it. See
// tagOffset.
package id3

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// headerLen is the fixed size of the ID3v2 tag header, and of a v2.3/v2.4
// frame header. A v2.2 frame header is frameLenV22.
const (
	headerLen   = 10
	frameLenV22 = 6

	// maxTagSize bounds how much of a file is read into memory. The size
	// field is attacker-controlled in the sense that a corrupt file can
	// claim any value, and a tag larger than this is not a real tag —
	// embedded cover art puts realistic tags in the low single-digit MB.
	maxTagSize = 32 << 20
)

// Popularimeter is the content of an ID3v2 POPM frame.
type Popularimeter struct {
	// Identifier is the frame's email/identifier field: which application
	// wrote the rating. ID3 never defined a star mapping, so this is the
	// only thing that disambiguates the scale — Windows Media Player's
	// "Windows Media Player 9 Series" means 1/64/128/196/255, while an
	// empty identifier (what kid3 writes) carries no such claim. Callers
	// that need to tell those apart must key off this.
	Identifier string
	// Rating is the raw frame byte, 1-255. The spec reserves 0 for
	// "unknown", which is reported as ok=false by ReadPopularimeter.
	Rating int
}

// ReadPopularimeter returns the first POPM frame of path's ID3v2 tag.
//
// ok is false, with a nil error, whenever the file simply has no rating to
// report: no ID3v2 tag, no POPM frame, or a POPM frame holding the spec's
// "unknown" value of 0. A non-nil error means the file could not be read;
// a malformed tag is treated as "no rating" rather than an error, matching
// internal/mp4tags, which lets a scan carry on over damaged files.
func ReadPopularimeter(path string) (p Popularimeter, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return Popularimeter{}, false, err
	}
	defer f.Close()

	start, ok, err := tagOffset(f)
	if err != nil {
		return Popularimeter{}, false, err
	}
	if !ok {
		return Popularimeter{}, false, nil // RIFF file carrying no ID3 chunk
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return Popularimeter{}, false, err
	}

	var hdr [headerLen]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return Popularimeter{}, false, nil // shorter than a tag header
	}
	if !bytes.Equal(hdr[0:3], []byte("ID3")) {
		return Popularimeter{}, false, nil
	}
	major := hdr[3]
	if major < 2 || major > 4 {
		return Popularimeter{}, false, nil // ID3v2.5+ does not exist yet
	}
	size := synchsafe(hdr[6:10])
	if size <= 0 || size > maxTagSize {
		return Popularimeter{}, false, nil
	}

	body := make([]byte, size)
	if _, err := io.ReadFull(f, body); err != nil {
		return Popularimeter{}, false, nil // truncated tag
	}

	const (
		flagUnsync   = 0x80
		flagExtended = 0x40
	)
	// In v2.2/v2.3 unsynchronisation is applied across the whole tag, so it
	// must be undone before frame headers can be read. v2.4 moved it to a
	// per-frame flag, handled below, because its frame sizes are synchsafe
	// and therefore never need unsynchronising.
	if major <= 3 && hdr[5]&flagUnsync != 0 {
		body = deunsync(body)
	}
	if hdr[5]&flagExtended != 0 {
		var n int
		switch major {
		case 3:
			// v2.3: a plain size excluding its own 4 bytes.
			if len(body) < 4 {
				return Popularimeter{}, false, nil
			}
			n = 4 + int(binary.BigEndian.Uint32(body[0:4]))
		case 4:
			// v2.4: a synchsafe size including its own 4 bytes.
			if len(body) < 4 {
				return Popularimeter{}, false, nil
			}
			n = synchsafe(body[0:4])
		}
		if n < 0 || n > len(body) {
			return Popularimeter{}, false, nil
		}
		body = body[n:]
	}

	raw, found := findFrame(body, major)
	if !found {
		return Popularimeter{}, false, nil
	}
	return parsePopm(raw)
}

// maxRIFFChunks bounds the RIFF chunk walk. A real WAV has a handful of
// chunks; a corrupt one claiming zero-length chunks would otherwise be
// walked eight bytes at a time to the end of the file.
const maxRIFFChunks = 64

// tagOffset returns the byte offset at which the ID3v2 tag header starts.
//
// For everything that is not a RIFF/WAVE file that is offset 0, which covers
// .mp3 and raw ADTS .aac — the ID3 magic check by the caller then decides
// whether a tag is really there. A .wav instead carries its tag in an "ID3 "
// chunk, so its chunk table is walked to find one. ok is false only for a
// RIFF file with no such chunk, which is an ordinary untagged .wav rather
// than an error.
func tagOffset(f *os.File) (int64, bool, error) {
	var magic [12]byte
	if _, err := f.ReadAt(magic[:], 0); err != nil {
		return 0, true, nil // too short to be RIFF; let the header check reject it
	}
	if !bytes.Equal(magic[0:4], []byte("RIFF")) || !bytes.Equal(magic[8:12], []byte("WAVE")) {
		return 0, true, nil
	}

	off := int64(len(magic))
	for i := 0; i < maxRIFFChunks; i++ {
		var hdr [8]byte
		if _, err := f.ReadAt(hdr[:], off); err != nil {
			return 0, false, nil // ran off the end without finding one
		}
		// EqualFold because the chunk is spelled "ID3 " by kid3 and "id3 "
		// by some other writers.
		if bytes.EqualFold(hdr[0:4], []byte("id3 ")) {
			return off + int64(len(hdr)), true, nil
		}
		// RIFF chunk sizes exclude the 8-byte header and are padded to an
		// even boundary, which the size field does not count.
		size := int64(binary.LittleEndian.Uint32(hdr[4:8]))
		off += int64(len(hdr)) + size + size%2
	}
	return 0, false, nil
}

// findFrame walks the tag's frames and returns the first POPM body.
func findFrame(body []byte, major byte) ([]byte, bool) {
	name, hlen := "POPM", headerLen
	if major == 2 {
		name, hlen = "POP", frameLenV22
	}
	for len(body) >= hlen {
		id := string(body[:len(name)])
		// A run of zero bytes is the padding that follows the last frame.
		if id[0] == 0 {
			return nil, false
		}

		var fsize int
		switch major {
		case 2:
			fsize = int(body[3])<<16 | int(body[4])<<8 | int(body[5])
		case 3:
			fsize = int(binary.BigEndian.Uint32(body[4:8]))
		default:
			fsize = synchsafe(body[4:8])
		}
		if fsize < 0 || hlen+fsize > len(body) {
			return nil, false // size runs past the tag: malformed
		}
		frame := body[hlen : hlen+fsize]

		if id == name {
			if major == 2 {
				return frame, true
			}
			// The second flags byte carries the encoding flags; the first
			// only holds tag/file-alter preservation, which is irrelevant
			// to reading.
			f1 := body[9]
			if major == 3 {
				// Compressed (0x80) or encrypted (0x40) frames are not
				// worth decoding for a single rating byte.
				if f1&0xC0 != 0 {
					return nil, false
				}
			} else {
				if f1&0x0C != 0 { // compression 0x08, encryption 0x04
					return nil, false
				}
				if f1&0x02 != 0 { // per-frame unsynchronisation
					frame = deunsync(frame)
				}
				if f1&0x01 != 0 { // data length indicator prefixes the body
					if len(frame) < 4 {
						return nil, false
					}
					frame = frame[4:]
				}
			}
			return frame, true
		}
		body = body[hlen+fsize:]
	}
	return nil, false
}

// parsePopm decodes a POPM frame body: a null-terminated identifier, one
// rating byte, then an optional play counter this package ignores.
func parsePopm(frame []byte) (Popularimeter, bool, error) {
	i := bytes.IndexByte(frame, 0)
	if i < 0 || i+1 >= len(frame) {
		return Popularimeter{}, false, nil // no terminator, or no rating byte
	}
	rating := int(frame[i+1])
	if rating == 0 {
		return Popularimeter{}, false, nil // the spec's "unknown"
	}
	return Popularimeter{Identifier: string(frame[:i]), Rating: rating}, true, nil
}

// synchsafe decodes ID3's 7-bits-per-byte integer, which never lets a 0xFF
// byte appear and so cannot be mistaken for an MPEG frame sync.
func synchsafe(b []byte) int {
	if len(b) < 4 {
		return -1
	}
	// A set high bit means this is not actually synchsafe; refuse rather
	// than silently decoding a wrong (too small) size.
	for _, c := range b[:4] {
		if c&0x80 != 0 {
			return -1
		}
	}
	return int(b[0])<<21 | int(b[1])<<14 | int(b[2])<<7 | int(b[3])
}

// deunsync reverses unsynchronisation: the encoder inserted a zero byte
// after every 0xFF so no false MPEG frame sync could appear inside the tag.
func deunsync(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		out = append(out, b[i])
		if b[i] == 0xFF && i+1 < len(b) && b[i+1] == 0x00 {
			i++
		}
	}
	return out
}

// String renders the frame for logs and debugging.
func (p Popularimeter) String() string {
	if p.Identifier == "" {
		return fmt.Sprintf("POPM(rating=%d)", p.Rating)
	}
	return fmt.Sprintf("POPM(%s, rating=%d)", p.Identifier, p.Rating)
}
