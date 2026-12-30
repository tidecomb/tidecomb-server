package mp4tags_test

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

// The new header is a few bytes shorter, as long, or longer than the old one;
// the media is found where the header says it is each time.
func TestStandardizeTagsKeepsTheMedia(t *testing.T) {
	media := []byte("the picture and the sound")
	text := func(s string) []byte { return bx("data", u32(1, 0), []byte(s)) }
	key := func(s string) []byte { return bx("mdta", []byte(s)) }
	item := func(n uint32, body []byte) []byte {
		return bx(string(binary.BigEndian.AppendUint32(nil, n)), body)
	}
	seen := map[int]bool{}
	for i := range 320 {
		pad, convertible := i/2, i%2 == 0 // without a key to convert, the header grows
		ftyp := bx("ftyp", []byte("isom"), u32(0x200))
		early := bx("mdat", media) // before the header: must not be moved
		build := func(late uint32) []byte {
			tables := bx("trak", bx("mdia", bx("minf", bx("stbl",
				bx("stco", u32(0, 2, uint32(len(ftyp))+8, late)),
				bx("co64", u32(0, 2, 0, uint32(len(ftyp))+8, 0, late))))))
			keys := bx("keys", u32(0, 2), key("custom"), key("track"))
			list := bx("ilst", item(1, text("C")), item(2, text("A1")), bx("\xa9nam", text("new title")))
			if convertible {
				keys = bx("keys", u32(0, 4), key("title"), key("genre"), key("custom"), key("track"))
				list = bx("ilst", item(1, text("old")), item(2, text("G")), item(3, text("C")), item(4, text("A1")),
					bx("\xa9nam", text("new title")))
			}
			return bx("moov", tables, bx("udta", bx("meta", u32(0),
				bx("hdlr", u32(0, 0), []byte("mdta"), make([]byte, 13)), keys, list,
				bx("free", make([]byte, pad)))), u32(0)) // QuickTime's terminator
		}
		head := len(ftyp) + len(early) + len(build(0))
		file := slices.Concat(ftyp, early, build(uint32(head)+8), bx("mdat", media))
		path := filepath.Join(t.TempDir(), "a.mp4")
		if err := os.WriteFile(path, file, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := mp4tags.StandardizeTags(path); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		seen[len(got)-len(file)] = true
		stco, co64 := bytes.Index(got, []byte("stco"))+12, bytes.Index(got, []byte("co64"))+12
		for i := range 2 {
			a := int(binary.BigEndian.Uint32(got[stco+4*i:]))
			b := int(binary.BigEndian.Uint64(got[co64+8*i:]))
			if a != b || !bytes.HasPrefix(got[a:], media) {
				t.Fatalf("pad %d: chunk %d is at %d and %d, which is not its data", pad, i, a, b)
			}
		}
		tags, err := mp4tags.ParseFile(path)
		if err != nil || tags.Title != "new title" || (tags.Genre == "G") != convertible {
			t.Fatalf("pad %d: tags = %+v (err %v)", pad, tags, err)
		}
		if bytes.Contains(got, bx("data", u32(1, 0), []byte("old"))) {
			t.Error("the title that an edit replaced is still there")
		}
		if !bytes.Contains(got, bx("keys", u32(0, 2), key("custom"), key("track"))) ||
			!bytes.Contains(got, bx("ilst", item(1, text("C")), item(2, text("A1")))) {
			t.Error("a key without an atom was not kept")
		}
	}
	if !seen[0] || !seen[8] || len(seen) < 10 {
		t.Errorf("sizes changed by %v: not every case was reached", seen)
	}
}

// A tag that cannot be named is not dropped: the file is refused.
func TestStandardizeTagsRefusesAnUnnamedTag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, slices.Concat(bx("ftyp", []byte("isom"), u32(0)), bx("moov", bx("udta", bx("meta", u32(0),
		bx("hdlr", u32(0, 0), []byte("mdta"), make([]byte, 13)), bx("keys", u32(0, 0)),
		bx("ilst", bx("\x00\x00\x00\x07", bx("data", u32(1, 0), []byte("x")))))))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mp4tags.StandardizeTags(path); err == nil {
		t.Error("a tag without a name was dropped")
	}
}
