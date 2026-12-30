package mp4tags_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/chapterwrite"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
)

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
	return string(out)
}

var described = regexp.MustCompile(`^\[(ItemList|iTunes|UserData|Keys|XMP-.*|Meta)\]|^\[(QuickTime|Track1)\] +(Create|TrackCreate|MediaCreate)Date`)

// describe is everything exiftool reads that describes the file at path rather
// than its layout, in any order, and its decoded picture and sound.
func describe(t *testing.T, path string) string {
	t.Helper()
	var keep []string
	for _, line := range strings.Split(run(t, "exiftool", "-G1", "-a", "-s", "-n", "-ee", path), "\n") {
		if described.MatchString(line) && !strings.Contains(line, "ChapterList") {
			keep = append(keep, line)
		}
	}
	slices.Sort(keep)
	return strings.Join(keep, "\n") + "\n" +
		run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v:0", "-map", "0:a:0", "-f", "framemd5", "-")
}

func streams(t *testing.T, path string) []string {
	t.Helper()
	return strings.Fields(run(t, "ffprobe", "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", path))
}

func count(list []string, want string) (n int) {
	for _, s := range list {
		if strings.TrimSuffix(s, ",") == want {
			n++
		}
	}
	return n
}

// Every chapter and subtitle write leaves what describes the file alone, and
// can be repeated without tracks piling up.
func TestRemuxWritesKeepTheMetadata(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"ffmpeg", "ffprobe", "exiftool", "kid3-cli"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	dir := t.TempDir()
	base, cover := filepath.Join(dir, "base.mp4"), filepath.Join(dir, "cover.jpg")
	run(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=10:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest",
		"-metadata", "title=Clip", "-metadata", "creation_time=2020-03-04T05:06:07Z", base)
	run(t, "ffmpeg", "-v", "error", "-i", base, "-frames:v", "1", cover)

	ctx := context.Background()
	cues := []subwrite.Cue{{Start: 0, End: 1, Text: "hello"}}
	for _, name := range []string{"a.mp4", "front.mp4", "a.mov"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), name)
			args := []string{"-v", "error", "-i", base, "-map_metadata", "0", "-c", "copy"}
			if name == "front.mp4" {
				args = append(args, "-movflags", "+faststart")
			}
			run(t, "ffmpeg", append(args, path)...)
			if name != "a.mov" { // kid3 writes no .mov, and one with a cover takes no chapters
				run(t, "kid3-cli", "-c", "set rating 80", "-c", "set CATALOGNUMBER 'CN1'", "-c", "set 'Made With' 'x'",
					"-c", "set picture:'"+cover+"' ''", path)
			}
			run(t, "exiftool", "-q", "-overwrite_original", "-api", "QuickTimeHandler=1", "-ItemList:BeatsPerMinute=120",
				"-ItemList:Description=D", "-ItemList:SortName=S", "-UserData:Make=Cam", "-UserData:Model=M",
				"-Keys:Make=KCam", "-Keys:GPSCoordinates=41.403380, 2.174030", "-UserData:GPSCoordinates=41.403380, 2.174030",
				"-XMP-xmp:CreateDate=2020:03:04 05:06:07", path)
			want := describe(t, path)
			for _, tag := range []string{"KCam", "BeatsPerMinute", "SortName", "XMP", "41.40338", "2020:03:04"} {
				if !strings.Contains(want, tag) {
					t.Fatalf("the test file has no %s:\n%s", tag, want)
				}
			}
			check := func(step string, chapters, subtitles int) {
				t.Helper()
				if got := describe(t, path); got != want {
					t.Errorf("%s changed\n%s\nto\n%s", step, want, got)
				}
				s := streams(t, path)
				data := 0
				if chapters > 0 {
					data = 1
				}
				if count(s, "data") != data || count(s, "subtitle") != subtitles {
					t.Errorf("%s: streams %v, want %d data and %d subtitle", step, s, data, subtitles)
				}
				if n := strings.Count(run(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "csv", path), "chapter,"); n != chapters {
					t.Errorf("%s: %d chapters, want %d", step, n, chapters)
				}
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if moov, mdat := bytes.Index(b, []byte("moov")), bytes.Index(b, []byte("mdat")); moov > mdat {
					t.Errorf("%s: moov is not first", step)
				}
			}
			steps := []struct {
				name                string
				do                  func() error
				chapters, subtitles int
			}{
				{"writing chapters", func() error {
					return chapterwrite.Write(path, []chapterwrite.Chapter{{Title: "A"}, {Start: 2, Title: "B"}}, 4)
				}, 2, 0},
				{"writing a transcript", func() error { return subwrite.Write(ctx, path, cues, subwrite.Options{Language: "en"}) }, 2, 1},
				{"adding a track", func() error { return subwrite.AddTrack(ctx, path, cues, "fr", true) }, 2, 2},
				{"editing a track", func() error { return subwrite.WriteTrack(ctx, path, 0, cues, subwrite.EditOptions{}) }, 2, 2},
				{"deleting a track", func() error { return subwrite.DeleteTrack(ctx, path, 0) }, 2, 1},
				{"replacing chapters", func() error { return chapterwrite.Write(path, []chapterwrite.Chapter{{Title: "C"}}, 4) }, 1, 1},
				{"clearing chapters", func() error { return chapterwrite.Write(path, nil, 4) }, 0, 1},
			}
			for _, s := range steps {
				if err := s.do(); err != nil {
					t.Fatalf("%s: %v", s.name, err)
				}
				check(s.name, s.chapters, s.subtitles)
			}
		})
	}
}

func bx(typ string, body ...[]byte) []byte {
	b := slices.Concat(body...)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(b)+8)), typ...), b...)
}

func u32(v ...uint32) (b []byte) {
	for _, x := range v {
		b = binary.BigEndian.AppendUint32(b, x)
	}
	return b
}

// The media moves by what both kinds of offset table move by, across several
// copy blocks, and one that no longer fits is refused.
func TestCarryMetadataMovesTheMedia(t *testing.T) {
	media := make([]byte, 9<<20+123)
	for i := range media {
		media[i] = byte(i * 7 >> 3)
	}
	ftyp := bx("ftyp", []byte("isom"), u32(0x200))
	marks := []uint32{0, 5 << 20, 9 << 20}
	at := uint32(len(ftyp)) + 8
	build := func(name string, first uint32, udta ...[]byte) string {
		var co64 []byte
		for _, m := range marks {
			co64 = binary.BigEndian.AppendUint64(co64, uint64(at+m))
		}
		trak := func(table []byte) []byte {
			return bx("trak", bx("mdia", bx("minf", bx("stbl", table))))
		}
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, slices.Concat(ftyp, bx("mdat", media), bx("moov",
			trak(bx("stco", u32(0, 3, first, at+marks[1], at+marks[2]))),
			trak(bx("co64", u32(0, 3), co64)), bx("udta", udta...))), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	src := build("src.mp4", at, bx("chpl", []byte("old chapters")), bx("Xtra", []byte("kept")), u32(0))
	dst := build("dst.mp4", at, bx("chpl", []byte("new chapters")), bx("loci", []byte("rounded")))
	if err := mp4tags.CarryMetadata(src, dst); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if want := bx("udta", bx("chpl", []byte("new chapters")), bx("Xtra", []byte("kept")), u32(0)); !bytes.Contains(got, want) {
		t.Error("udta is not the original's with the new chapter list")
	}
	if !bytes.HasSuffix(got, bx("mdat", media)) {
		t.Error("the media changed")
	}
	stco, co64 := bytes.Index(got, []byte("stco"))+12, bytes.Index(got, []byte("co64"))+12
	for i, m := range marks {
		a := int(binary.BigEndian.Uint32(got[stco+4*i:]))
		b := int(binary.BigEndian.Uint64(got[co64+8*i:]))
		if a != b || !bytes.Equal(got[a:a+16], media[m:m+16]) {
			t.Errorf("chunk %d is at %d and %d, which is not its data", i, a, b)
		}
	}
	if err := mp4tags.CarryMetadata(src, build("big.mp4", 1<<32-10)); err == nil {
		t.Error("an offset past 4 GB was written")
	}
}
