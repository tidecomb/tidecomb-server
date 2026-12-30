package mp4tags_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/chapterwrite"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
)

// kids lists the boxes in b.
func kids(b []byte) (out []struct {
	typ  string
	body []byte
}) {
	_ = mp4tags.EachBox(bytes.NewReader(b), 0, int64(len(b)), func(typ string, body, end int64) error {
		out = append(out, struct {
			typ  string
			body []byte
		}{typ, b[body:end]})
		return nil
	})
	return out
}

func child(b []byte, path ...string) []byte {
	for _, typ := range path {
		var next []byte
		for _, k := range kids(b) {
			if k.typ == typ && next == nil {
				next = k.body
			}
		}
		b = next
	}
	return b
}

func trackID(trak []byte) uint32 {
	tkhd := child(trak, "tkhd")
	if tkhd[0] == 1 { // 64-bit times
		return binary.BigEndian.Uint32(tkhd[20:])
	}
	return binary.BigEndian.Uint32(tkhd[12:])
}

// fingerprints describes each track of the file, by id: everything in its box but
// the places of its media and what it refers to, and the media itself, read
// through its own tables.
func fingerprints(t *testing.T, path string) map[uint32]string {
	t.Helper()
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[uint32]string{}
	for _, trak := range kids(child(file, "moov")) {
		if trak.typ != "trak" {
			continue
		}
		stbl := child(trak.body, "mdia", "minf", "stbl")
		var at []uint64
		if co := child(stbl, "stco"); co != nil {
			for b := co[8:]; len(b) >= 4; b = b[4:] {
				at = append(at, uint64(binary.BigEndian.Uint32(b)))
			}
		} else {
			for b := child(stbl, "co64")[8:]; len(b) >= 8; b = b[8:] {
				at = append(at, binary.BigEndian.Uint64(b))
			}
		}
		stsz, stsc := child(stbl, "stsz"), child(stbl, "stsc")
		media, sample := sha256.New(), 0
		for i, pos := range at {
			per := uint32(0)
			for b := stsc[8:]; len(b) >= 12; b = b[12:] {
				if binary.BigEndian.Uint32(b) <= uint32(i+1) {
					per = binary.BigEndian.Uint32(b[4:])
				}
			}
			for ; per > 0; per-- {
				size := uint64(binary.BigEndian.Uint32(stsz[4:]))
				if size == 0 {
					size = uint64(binary.BigEndian.Uint32(stsz[12+4*sample:]))
				}
				sample++
				media.Write(file[pos : pos+size])
				pos += size
			}
		}
		rest := sha256.New()
		var walk func(b []byte)
		walk = func(b []byte) {
			for _, k := range kids(b) {
				switch k.typ {
				case "mdia", "minf", "stbl":
					walk(k.body)
				case "stco", "co64", "tref":
				default:
					fmt.Fprint(rest, k.typ)
					rest.Write(k.body)
				}
			}
		}
		walk(trak.body)
		out[trackID(trak.body)] = fmt.Sprintf("%s %x %x", child(trak.body, "mdia", "hdlr")[8:12], rest.Sum(nil)[:6], media.Sum(nil)[:6])
	}
	return out
}

// patchMoov rewrites the moov of a file whose moov is last.
func patchMoov(t *testing.T, path string, f func(moov []byte) []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	moov := child(b, "moov")
	at := len(b) - len(moov)
	if !bytes.Equal(b[at-4:at], []byte("moov")) {
		t.Fatal("moov is not last")
	}
	if err := os.WriteFile(path, slices.Concat(b[:at-8], bx("moov", f(slices.Clone(moov)))), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Chapter and subtitle edits leave every other track byte for byte, those that
// ffmpeg cannot write among them, and leave nothing behind when undone.
func TestTrackEditsKeepTheOtherTracks(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	dir := t.TempDir()
	data, base := filepath.Join(dir, "data.bin"), filepath.Join(dir, "base.mp4")
	if err := os.WriteFile(data, bytes.Repeat([]byte("telemetry "), 900), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=10:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", base)

	make := func(args ...string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			run(t, "ffmpeg", slices.Concat([]string{"-v", "error", "-i", base}, args, []string{"-c", "copy", path})...)
		}
	}
	telemetry := func(tag string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			make("-f", "data", "-i", data, "-map", "0", "-map", "1", "-tag:d", "gpmd")(t, path)
			patchMoov(t, path, func(moov []byte) []byte {
				moov = bytes.ReplaceAll(moov, []byte("gpmd"), []byte(tag))
				return moov
			})
		}
	}
	ctx := context.Background()
	cues := []subwrite.Cue{{Start: 0, End: 1e9, Text: "hello"}}
	for _, c := range []struct {
		name, file string
		build      func(*testing.T, string)
		tracks     int
	}{
		{"timecode", "a.mp4", make("-timecode", "01:00:00:00"), 3},
		{"timecode mov", "a.mov", make("-timecode", "01:00:00:00"), 3},
		{"action camera", "a.mov", telemetry("gpmd"), 3},
		{"action camera mp4", "a.mp4", func(t *testing.T, path string) {
			telemetry("gpmd")(t, path+".mov")
			if err := os.Rename(path+".mov", path); err != nil {
				t.Fatal(err)
			}
		}, 3},
		{"phone", "a.mov", telemetry("mebx"), 3},
		{"per-track metadata", "a.mp4", func(t *testing.T, path string) {
			make()(t, path)
			patchMoov(t, path, func(moov []byte) (out []byte) {
				for _, k := range kids(moov) {
					if k.typ == "trak" {
						k.body = slices.Concat(k.body, bx("udta", bx("name", []byte("Lens A")), bx("Xtra", []byte("own"))))
					}
					out = append(out, bx(k.typ, k.body)...)
				}
				return out
			})
		}, 2},
		// ffmpeg writes such a file in pieces, which it has to join first.
		{"fragmented", "a.mp4", make("-movflags", "frag_keyframe+empty_moov"), 0},
		{"moov first", "a.mp4", make("-movflags", "+faststart"), 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), c.file)
			c.build(t, path)
			before, picture := fingerprints(t, path), decoded(t, path)
			if c.tracks > 0 && len(before) != c.tracks {
				t.Fatalf("the test file has %d tracks: %v", len(before), before)
			}
			check := func(step string, chapters, subtitles int) {
				t.Helper()
				got := fingerprints(t, path)
				if c.tracks > 0 {
					for id, f := range before {
						if got[id] != f {
							t.Errorf("%s: track %d changed from %s to %s", step, id, f, got[id])
						}
					}
					if want := len(before) + min(chapters, 1) + subtitles; len(got) != want {
						t.Errorf("%s: %d tracks, want %d", step, len(got), want)
					}
				}
				if decoded(t, path) != picture {
					t.Errorf("%s: the picture or sound changed", step)
				}
				out, err := exec.Command("ffprobe", "-v", "error", "-show_chapters", "-of", "csv", path).CombinedOutput()
				if n := strings.Count(string(out), "chapter,"); err != nil || n != chapters {
					t.Errorf("%s: %d chapters, want %d (%v): %s", step, n, chapters, err, out)
				}
				if n := count(streams(t, path), "subtitle"); n != subtitles {
					t.Errorf("%s: %d subtitle tracks, want %d", step, n, subtitles)
				}
				if in, err := mp4tags.Inspect(path); err != nil || !in.Whole() {
					t.Errorf("%s: the file is not whole: %+v, %v", step, in, err)
				}
			}
			check("as made", 0, 0)
			size := func() int64 {
				st, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				return st.Size()
			}
			two := []chapterwrite.Chapter{{Title: "A"}, {Start: 2, Title: "B"}}
			var last int64
			for i, s := range []struct {
				name                string
				do                  func() error
				chapters, subtitles int
			}{
				{"writing chapters", func() error { return chapterwrite.Write(path, two, 4) }, 2, 0},
				{"adding subtitles", func() error { return subwrite.Write(ctx, path, cues, subwrite.Options{Language: "en"}) }, 2, 1},
				{"adding a track", func() error { return subwrite.AddTrack(ctx, path, cues, "fr", true) }, 2, 2},
				{"editing a track", func() error { return subwrite.WriteTrack(ctx, path, 0, cues, subwrite.EditOptions{}) }, 2, 2},
				{"replacing chapters", func() error { return chapterwrite.Write(path, two[:1], 4) }, 1, 2},
				{"deleting a track", func() error { return subwrite.DeleteTrack(ctx, path, 0) }, 1, 1},
				{"deleting the other", func() error { return subwrite.DeleteTrack(ctx, path, 0) }, 1, 0},
				{"clearing chapters", func() error { return chapterwrite.Write(path, nil, 4) }, 0, 0},
				{"writing chapters again", func() error { return chapterwrite.Write(path, two, 4) }, 2, 0},
				{"clearing them again", func() error { return chapterwrite.Write(path, nil, 4) }, 0, 0},
			} {
				if err := s.do(); err != nil {
					t.Fatalf("%s: %v", s.name, err)
				}
				check(s.name, s.chapters, s.subtitles)
				if i == 7 {
					last = size()
				}
			}
			if n := size(); n != last {
				t.Errorf("the file grew from %d to %d bytes though the edits were undone", last, n)
			}
		})
	}
}

func decoded(t *testing.T, path string) string {
	t.Helper()
	return run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v:0", "-map", "0:a:0", "-f", "framemd5", "-")
}

// Replacing the chapters keeps the pictures that go with them; clearing them does
// not leave those behind as a second video.
func TestChapterPicturesStay(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "a.m4v")
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=10:duration=4",
		"-f", "lavfi", "-i", "testsrc2=size=64x64:rate=1:duration=4", "-map", "0", "-map", "1",
		"-c:v:0", "libx264", "-pix_fmt:v:0", "yuv420p", "-c:v:1", "mjpeg", "-pix_fmt:v:1", "yuvj420p", "-f", "mp4", path)
	patchMoov(t, path, func(moov []byte) (out []byte) { // the second track is the first one's chapter pictures
		for _, k := range kids(moov) {
			if k.typ == "trak" && trackID(k.body) == 1 {
				k.body = slices.Concat(k.body, bx("tref", bx("chap", u32(2))))
			}
			out = append(out, bx(k.typ, k.body)...)
		}
		return out
	})
	refs := func() string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", child(b, "moov", "trak", "tref", "chap"))
	}
	before := fingerprints(t, path)
	for _, title := range []string{"One", "Two"} {
		if err := chapterwrite.Write(path, []chapterwrite.Chapter{{Title: title}}, 4); err != nil {
			t.Fatal(err)
		}
		got := fingerprints(t, path)
		if got[1] != before[1] || got[2] != before[2] || len(got) != 3 || refs() != "0000000200000003" {
			t.Errorf("tracks %v refer to %s, were %v", got, refs(), before)
		}
	}
	if err := chapterwrite.Write(path, nil, 4); err != nil {
		t.Fatal(err)
	}
	if got := fingerprints(t, path); len(got) != 1 || got[1] != before[1] || refs() != "" {
		t.Errorf("after clearing: %v, refers to %q", got, refs())
	}
}
