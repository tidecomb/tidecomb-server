package mp4tags

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// box builds a size-prefixed MP4 box.
func box(typ string, children ...[]byte) []byte {
	size := 8
	for _, c := range children {
		size += len(c)
	}
	b := make([]byte, 0, size)
	b = binary.BigEndian.AppendUint32(b, uint32(size))
	b = append(b, typ...)
	for _, c := range children {
		b = append(b, c...)
	}
	return b
}

// dataAtom builds an ilst 'data' box: type, locale, payload.
func dataAtom(dtype uint32, payload []byte) []byte {
	body := binary.BigEndian.AppendUint32(nil, dtype)
	body = binary.BigEndian.AppendUint32(body, 0)
	body = append(body, payload...)
	return box("data", body)
}

func writeFixture(t *testing.T) string {
	t.Helper()
	ilst := box("ilst",
		box("\xa9nam", dataAtom(1, []byte("Morning Light"))),
		box("\xa9ART", dataAtom(1, []byte("Alice and Bob"))),
		box("\xa9day", dataAtom(1, []byte("2022-05-01"))),
		box("rate", dataAtom(1, []byte("255"))),
		box("keyw", dataAtom(1, []byte("game,screenshot"))),
		box("----",
			box("mean", append([]byte{0, 0, 0, 0}, "com.apple.iTunes"...)),
			box("name", append([]byte{0, 0, 0, 0}, "CATALOGNUMBER"...)),
			dataAtom(1, []byte("E519")),
		),
	)
	moov := box("moov", box("udta", box("meta", []byte{0, 0, 0, 0}, ilst)))
	content := append(box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2")), moov...)
	path := filepath.Join(t.TempDir(), "fixture.mp4")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseFile(t *testing.T) {
	tags, err := ParseFile(writeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if tags.Title != "Morning Light" || tags.Artist != "Alice and Bob" {
		t.Errorf("title/artist: %+v", tags)
	}
	if tags.Date != "2022-05-01" {
		t.Errorf("date = %q, want full date preserved", tags.Date)
	}
	if tags.Rating != "255" {
		t.Errorf("rating = %q, want 255", tags.Rating)
	}
	if tags.CatalogNumber() != "E519" {
		t.Errorf("catalog number = %q, want E519", tags.CatalogNumber())
	}
	if tags.Keywords != "game,screenshot" {
		t.Errorf("keywords = %q, want game,screenshot", tags.Keywords)
	}
}

// TestParseFileFreeformKeywords covers kid3-cli's way of writing keywords:
// a freeform ----:…:keywords atom rather than the standard 'keyw' atom.
func TestParseFileFreeformKeywords(t *testing.T) {
	ilst := box("ilst",
		box("----",
			box("mean", append([]byte{0, 0, 0, 0}, "com.apple.iTunes"...)),
			box("name", append([]byte{0, 0, 0, 0}, "keywords"...)),
			dataAtom(1, []byte("game,screenshot")),
		),
	)
	moov := box("moov", box("udta", box("meta", []byte{0, 0, 0, 0}, ilst)))
	path := filepath.Join(t.TempDir(), "freeform.mp4")
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	tags, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if tags.Keywords != "game,screenshot" {
		t.Errorf("freeform keywords = %q, want game,screenshot", tags.Keywords)
	}
}

func TestParseFileIntegerRate(t *testing.T) {
	// Some taggers store rate as an integer data atom rather than text.
	ilst := box("ilst", box("rate", dataAtom(21, []byte{80})))
	moov := box("moov", box("udta", box("meta", []byte{0, 0, 0, 0}, ilst)))
	path := filepath.Join(t.TempDir(), "int.mp4")
	if err := os.WriteFile(path, moov, 0o644); err != nil {
		t.Fatal(err)
	}
	tags, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if tags.Rating != "80" {
		t.Errorf("rating = %q, want 80", tags.Rating)
	}
}

func TestMetaFormat(t *testing.T) {
	// iTunes-style: named ilst under udta/meta (the standard fixture).
	if f, err := MetaFormat(writeFixture(t)); err != nil || f != FormatITunes {
		t.Errorf("iTunes fixture: got %v (err %v), want itunes", f, err)
	}

	// QuickTime keys-style: udta/meta handler is 'mdta', ilst items are
	// integer-indexed through a keys table. Detection keys off the handler.
	hdlr := box("hdlr", []byte{0, 0, 0, 0, 0, 0, 0, 0}, []byte("mdta"))
	keys := box("keys", []byte{0, 0, 0, 0, 0, 0, 0, 1},
		box("mdta", []byte("title")))
	ilst := box("ilst", box("\x00\x00\x00\x01", dataAtom(1, []byte("Example Title"))))
	moov := box("moov", box("udta", box("meta", []byte{0, 0, 0, 0}, hdlr, keys, ilst)))
	keysPath := filepath.Join(t.TempDir(), "keys.mp4")
	if err := os.WriteFile(keysPath, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := MetaFormat(keysPath); err != nil || f != FormatKeys {
		t.Errorf("keys fixture: got %v (err %v), want keys", f, err)
	}
	// The integer-indexed value is invisible to the name-keyed reader — this
	// is why keys files need normalizing (or the ffprobe read fallback).
	if tags, _ := ParseFile(keysPath); tags.Title != "" {
		t.Errorf("keys ParseFile: title = %q, want empty (unreadable by name)", tags.Title)
	}

	// No metadata box at all.
	nonePath := filepath.Join(t.TempDir(), "none.mp4")
	if err := os.WriteFile(nonePath, box("ftyp", []byte("isom")), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := MetaFormat(nonePath); err != nil || f != FormatNone {
		t.Errorf("no-meta fixture: got %v (err %v), want none", f, err)
	}
}

// qtHdlr builds a 'hdlr' box declaring the given 4-byte handler type.
func qtHdlr(handler string) []byte {
	return box("hdlr", []byte{0, 0, 0, 0, 0, 0, 0, 0}, []byte(handler))
}

// TestQuickTimeMetaBox covers the failure mode from the real-world ffmpeg
// files (TC-0001): a movie-level
// QuickTime 'meta' box that omits the 4-byte FullBox version/flags. Parsing it
// as a FullBox misaligned by 4 bytes and used to abort the whole read, throwing
// away the real named tags in udta/meta. The good tags must survive, and the
// file must not be misclassified as needing normalization.
func TestQuickTimeMetaBox(t *testing.T) {
	// Good, standard iTunes tags in udta/meta (FullBox layout).
	goodIlst := box("ilst",
		box("\xa9nam", dataAtom(1, []byte("Real Title"))),
		box("\xa9ART", dataAtom(1, []byte("Real Artist"))),
	)
	udta := box("udta", box("meta", []byte{0, 0, 0, 0}, qtHdlr("mdir"), goodIlst))

	// Movie-level QuickTime 'meta': NO version/flags — children begin at body+0.
	qtIlst := box("ilst", box("\x00\x00\x00\x01", dataAtom(1, []byte("0"))))
	qtMeta := box("meta", qtHdlr("mdta"),
		box("keys", []byte{0, 0, 0, 0, 0, 0, 0, 1}, box("mdta", []byte("artist"))),
		qtIlst)

	// udta before the QuickTime meta, mirroring the real file's box order.
	moov := box("moov", udta, qtMeta)
	path := filepath.Join(t.TempDir(), "qtmeta.mp4")
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}

	tags, err := ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile errored on QuickTime meta box: %v", err)
	}
	if tags.Title != "Real Title" || tags.Artist != "Real Artist" {
		t.Errorf("tags = %+v, want the udta/meta named atoms preserved", tags)
	}
	if f, err := MetaFormat(path); err != nil || f != FormatITunes {
		t.Errorf("MetaFormat = %v (err %v), want itunes (named atoms present)", f, err)
	}
}

// TestHybridMetaFormat covers a file whose udta/meta handler is 'mdta' (keys)
// but whose ilst ALSO carries named atoms. mp4tags reads the named atoms, but
// older TagLib/kid3 (keying off the 'mdta' handler) silently refuse to write
// it, so it must report FormatHybrid — distinct from a standard 'mdir' file —
// which tagnormalize rewrites to 'mdir' while preserving the named values.
func TestHybridMetaFormat(t *testing.T) {
	ilst := box("ilst",
		box("\x00\x00\x00\x01", dataAtom(1, []byte("keys artist"))), // integer-indexed
		box("\xa9ART", dataAtom(1, []byte("named artist"))),         // named
	)
	meta := box("meta", []byte{0, 0, 0, 0}, qtHdlr("mdta"),
		box("keys", []byte{0, 0, 0, 0, 0, 0, 0, 1}, box("mdta", []byte("artist"))),
		ilst)
	moov := box("moov", box("udta", meta))
	path := filepath.Join(t.TempDir(), "hybrid.mp4")
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := MetaFormat(path); err != nil || f != FormatHybrid {
		t.Errorf("MetaFormat = %v (err %v), want hybrid", f, err)
	}
	if tags, _ := ParseFile(path); tags.Artist != "named artist" {
		t.Errorf("artist = %q, want the named atom read", tags.Artist)
	}
}

// TestParseFileTolerantTrailingJunk verifies that an opaque/malformed trailing
// box no longer discards tags already parsed before it.
func TestParseFileTolerantTrailingJunk(t *testing.T) {
	ilst := box("ilst", box("\xa9nam", dataAtom(1, []byte("Kept Title"))))
	good := box("udta", box("meta", []byte{0, 0, 0, 0}, ilst))
	// A box claiming a size far larger than the file — malformed.
	junk := append(binary.BigEndian.AppendUint32(nil, 0x7fffffff), []byte("junk")...)
	moov := box("moov", good, junk)
	path := filepath.Join(t.TempDir(), "junk.mp4")
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	tags, err := ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile errored on trailing junk: %v", err)
	}
	if tags.Title != "Kept Title" {
		t.Errorf("title = %q, want tags before the junk box kept", tags.Title)
	}
}

func TestParseFileNoTags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.mp4")
	if err := os.WriteFile(path, box("ftyp", []byte("isom")), 0o644); err != nil {
		t.Fatal(err)
	}
	tags, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if tags.Title != "" || tags.Rating != "" {
		t.Errorf("expected empty tags, got %+v", tags)
	}
}

// TestMissingBytes covers the shape of the 2026-08-15 corruption: a tag write
// that grew the moov, shifted the mdat to match, and then never lengthened the
// file, leaving the media short by exactly the growth. The tags still parse
// perfectly on such a file — which is why the shortfall needs its own check.
func TestMissingBytes(t *testing.T) {
	mdat := box("mdat", make([]byte, 4096))
	content := append(box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2")), mdat...)

	cases := []struct {
		name string
		body []byte
		want int64
	}{
		{"intact", content, 0},
		{"truncated", content[:len(content)-987], 987},
		{"cut inside the first box", content[:12], 12},
		{"too short to hold a box header", content[:4], 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "clip.mp4")
			if err := os.WriteFile(path, tc.body, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := MissingBytes(path)
			if err != nil {
				t.Fatalf("MissingBytes: %v", err)
			}
			if got != tc.want {
				t.Errorf("MissingBytes = %d, want %d", got, tc.want)
			}
		})
	}

	// A fully-tagged file must never be reported as damaged, or every edit
	// would fail on a healthy library.
	if got, err := MissingBytes(writeFixture(t)); err != nil || got != 0 {
		t.Errorf("MissingBytes(fixture) = %d, %v; want 0, nil", got, err)
	}

	if _, err := MissingBytes(filepath.Join(t.TempDir(), "absent.mp4")); err == nil {
		t.Error("MissingBytes on a missing file: want an error, got nil")
	}
}

// TestTagPadding measures the slack TagLib parks beside ilst. It is what
// decides whether a tag edit is a ~1 KB overwrite or a rewrite of the whole
// file, so a wrong answer here is either a needless copy of a large video or
// an unprotected whole-file rewrite.
func TestTagPadding(t *testing.T) {
	build := func(children ...[]byte) string {
		body := append([]byte{0, 0, 0, 0}, concatBoxes(children)...)
		moov := box("moov", box("udta", box("meta", body)))
		path := filepath.Join(t.TempDir(), "clip.mp4")
		if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ilst := box("ilst", box("\xa9nam", dataAtom(1, []byte("Hi"))))

	cases := []struct {
		name string
		path string
		want int64
	}{
		// A never-tagged file: tags exist but nothing follows them.
		{"no padding", build(ilst), 0},
		// After TagLib's first write: a free box it can grow back into. The
		// header is counted with the body, since the box can be consumed whole.
		{"free box", build(ilst, box("free", make([]byte, 926))), 934},
		// 'skip' is the same box under its other name.
		{"skip box", build(ilst, box("skip", make([]byte, 92))), 100},
		// Padding outside the meta box is not TagLib's to use.
		{"no meta box at all", writeFixtureNoMeta(t), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TagPadding(tc.path)
			if err != nil {
				t.Fatalf("TagPadding: %v", err)
			}
			if got != tc.want {
				t.Errorf("TagPadding = %d, want %d", got, tc.want)
			}
		})
	}

	if _, err := TagPadding(filepath.Join(t.TempDir(), "absent.mp4")); err == nil {
		t.Error("TagPadding on a missing file: want an error, got nil")
	}
}

// writeFixtureNoMeta writes an MP4 with a moov but no udta/meta at all.
func writeFixtureNoMeta(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bare.mp4")
	content := append(box("ftyp", []byte("isom")), box("moov", box("mvhd", make([]byte, 100)))...)
	content = append(content, box("free", make([]byte, 4096))...)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func concatBoxes(parts [][]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
