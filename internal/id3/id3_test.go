package id3

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// synchsafeBytes is the inverse of synchsafe, for building fixtures.
func synchsafeBytes(n int) []byte {
	return []byte{
		byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f),
		byte(n >> 7 & 0x7f), byte(n & 0x7f),
	}
}

// popmFrame builds a v2.3/v2.4 POPM frame. sizeFn renders the size field,
// which differs between the two versions.
func popmFrame(identifier string, rating byte, sizeFn func(int) []byte) []byte {
	body := append([]byte(identifier), 0, rating)
	body = append(body, 0, 0, 0, 0) // play counter
	f := append([]byte("POPM"), sizeFn(len(body))...)
	f = append(f, 0, 0) // flags
	return append(f, body...)
}

// tag wraps frames in an ID3v2 header of the given major version.
func tag(major byte, flags byte, frames []byte) []byte {
	h := append([]byte("ID3"), major, 0, flags)
	h = append(h, synchsafeBytes(len(frames))...)
	return append(h, frames...)
}

func plainSize(n int) []byte {
	return binary.BigEndian.AppendUint32(nil, uint32(n))
}

func write(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.mp3")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadPopularimeter(t *testing.T) {
	cases := []struct {
		name    string
		data    []byte
		wantOK  bool
		rating  int
		writer  string
		comment string
	}{
		{
			name:   "v2.4 empty identifier (what kid3 writes)",
			data:   tag(4, 0, popmFrame("", 80, synchsafeBytes)),
			wantOK: true, rating: 80,
		},
		{
			name:   "v2.3 plain frame size",
			data:   tag(3, 0, popmFrame("", 60, plainSize)),
			wantOK: true, rating: 60,
		},
		{
			name:   "identifier is preserved for scale disambiguation",
			data:   tag(4, 0, popmFrame("Windows Media Player 9 Series", 196, synchsafeBytes)),
			wantOK: true, rating: 196, writer: "Windows Media Player 9 Series",
		},
		{
			name:   "rating 255",
			data:   tag(4, 0, popmFrame("", 255, synchsafeBytes)),
			wantOK: true, rating: 255,
		},
		{
			// The spec reserves 0 for "unknown", which is not a rating.
			name: "rating 0 is not a rating",
			data: tag(4, 0, popmFrame("", 0, synchsafeBytes)),
		},
		{
			name: "no ID3 tag at all",
			data: []byte{0xFF, 0xFB, 0x90, 0x00, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		{
			name: "tag without a POPM frame",
			data: tag(4, 0, append(append([]byte("TIT2"), synchsafeBytes(4)...), 0, 0, 'a', 'b', 'c', 0)),
		},
		{
			name: "truncated header",
			data: []byte("ID3"),
		},
		{
			// A frame size running past the end of the tag must not panic
			// or read out of bounds.
			name: "frame size overruns the tag",
			data: tag(4, 0, append(append([]byte("POPM"), synchsafeBytes(9999)...), 0, 0)),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok, err := ReadPopularimeter(write(t, c.data))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (got %+v)", ok, c.wantOK, got)
			}
			if !ok {
				return
			}
			if got.Rating != c.rating {
				t.Errorf("rating = %d, want %d", got.Rating, c.rating)
			}
			if got.Identifier != c.writer {
				t.Errorf("identifier = %q, want %q", got.Identifier, c.writer)
			}
		})
	}
}

// TestReadPopularimeterUnsynchronised covers the encoding that inserts a
// zero byte after every 0xFF so the tag can never contain a false MPEG
// frame sync. Left unhandled it desynchronises frame-size parsing, so a
// rating would be missed or misread rather than merely unsupported.
func TestReadPopularimeterUnsynchronised(t *testing.T) {
	// A frame whose identifier contains 0xFF, forcing the 0xFF 0x00 pair.
	raw := popmFrame("\xff", 80, synchsafeBytes)
	unsynced := make([]byte, 0, len(raw)+1)
	for _, b := range raw {
		unsynced = append(unsynced, b)
		if b == 0xFF {
			unsynced = append(unsynced, 0)
		}
	}
	// v2.3 applies unsynchronisation across the whole tag.
	got, ok, err := ReadPopularimeter(write(t, tag(3, 0x80, unsynced)))
	if err != nil || !ok {
		t.Fatalf("v2.3 tag-level unsync: ok=%v err=%v", ok, err)
	}
	if got.Rating != 80 {
		t.Errorf("rating = %d, want 80", got.Rating)
	}
}

// TestReadPopularimeterRealFile proves the parser agrees with the tool that
// writes the frame, rather than only with fixtures this file invented.
func TestReadPopularimeterRealFile(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
	p := filepath.Join(t.TempDir(), "a.mp3")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1", p).CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize mp3 with this ffmpeg: %v: %s", err, out)
	}
	// 4 stars on the percent scale, matching internal/tagwrite.
	if out, err := exec.Command("kid3-cli", "-c", "set rating 80", p).CombinedOutput(); err != nil {
		t.Fatalf("kid3-cli: %v: %s", err, out)
	}
	got, ok, err := ReadPopularimeter(p)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.Rating != 80 {
		t.Errorf("rating = %d, want 80", got.Rating)
	}
}

// riffChunk builds one RIFF chunk: a 4-byte id, a little-endian size that
// excludes the header, the payload, and a pad byte to an even boundary.
func riffChunk(id string, payload []byte) []byte {
	c := append([]byte(id), binary.LittleEndian.AppendUint32(nil, uint32(len(payload)))...)
	c = append(c, payload...)
	if len(payload)%2 == 1 {
		c = append(c, 0)
	}
	return c
}

// wav builds a RIFF/WAVE file out of the given chunks.
func wav(chunks ...[]byte) []byte {
	var body []byte
	body = append(body, []byte("WAVE")...)
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(append([]byte("RIFF"),
		binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func writeAs(t *testing.T, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestReadPopularimeterWAV covers the RIFF path: a .wav keeps its ID3v2 tag
// in an "ID3 " chunk after the audio, so a reader that only looks at offset
// 0 finds nothing. Measured against kid3, which writes the tag exactly here.
func TestReadPopularimeterWAV(t *testing.T) {
	popm := tag(3, 0, popmFrame("", 80, plainSize))

	cases := []struct {
		name   string
		file   []byte
		ok     bool
		rating int
	}{
		{
			// The real layout: fmt, then audio, then the tag last.
			name:   "tag after the audio data",
			file:   wav(riffChunk("fmt ", make([]byte, 16)), riffChunk("data", make([]byte, 200)), riffChunk("ID3 ", popm)),
			ok:     true,
			rating: 80,
		},
		{
			// Lower-case spelling, and an odd-sized chunk before it so the
			// walk has to honour the pad byte to stay aligned.
			name:   "lower-case id and odd-sized predecessor",
			file:   wav(riffChunk("data", make([]byte, 51)), riffChunk("id3 ", popm)),
			ok:     true,
			rating: 80,
		},
		{
			name: "no ID3 chunk",
			file: wav(riffChunk("fmt ", make([]byte, 16)), riffChunk("data", make([]byte, 32))),
		},
		{
			// A chunk whose size runs past the end must not be walked into.
			name: "truncated chunk size",
			file: append(wav(riffChunk("fmt ", make([]byte, 16))), 0, 0),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, ok, err := ReadPopularimeter(writeAs(t, "a.wav", c.file))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if ok && p.Rating != c.rating {
				t.Errorf("rating = %d, want %d", p.Rating, c.rating)
			}
		})
	}
}

// TestReadPopularimeterZeroSizedChunks makes sure a corrupt file cannot spin
// the chunk walk: zero-length chunks advance only by the header, so the walk
// is bounded by maxRIFFChunks rather than by finding the end of the file.
func TestReadPopularimeterZeroSizedChunks(t *testing.T) {
	var chunks []byte
	for i := 0; i < maxRIFFChunks*2; i++ {
		chunks = append(chunks, riffChunk("junk", nil)...)
	}
	file := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(chunks)+4))...)
	file = append(append(file, []byte("WAVE")...), chunks...)
	// Then a real tag, far past the bound: it must not be found, and the
	// call must return rather than run away.
	file = append(file, riffChunk("ID3 ", tag(3, 0, popmFrame("", 80, plainSize)))...)

	if _, ok, err := ReadPopularimeter(writeAs(t, "a.wav", file)); err != nil || ok {
		t.Fatalf("got ok=%v err=%v, want a bounded miss", ok, err)
	}
}
