package chapterwrite

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildFFMetadata(t *testing.T) {
	// Empty list -> header only (clears chapters on remux).
	if got := buildFFMetadata(nil, 100); got != ";FFMETADATA1\n" {
		t.Errorf("empty: got %q", got)
	}

	// Contiguous ends: each chapter runs until the next start; the last
	// runs until duration. Times are milliseconds (TIMEBASE 1/1000).
	got := buildFFMetadata([]Chapter{
		{Start: 0, Title: "Intro"},
		{Start: 4.5, Title: "Main"},
		{Start: 8, Title: ""}, // untitled -> an explicit empty title line
	}, 12)
	want := ";FFMETADATA1\n" +
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=4500\ntitle=Intro\n" +
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=4500\nEND=8000\ntitle=Main\n" +
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=8000\nEND=12000\ntitle=\n"
	if got != want {
		t.Errorf("buildFFMetadata:\n got %q\nwant %q", got, want)
	}
}

func TestBuildFFMetadataEscaping(t *testing.T) {
	got := buildFFMetadata([]Chapter{{Start: 0, Title: `a=b;c#d\e`}}, 1)
	if !strings.Contains(got, `title=a\=b\;c\#d\\e`) {
		t.Errorf("escaping: got %q", got)
	}
}

// TestWriteRoundTrip remuxes chapters into a synthesized MP4 and reads
// them back with ffprobe, and checks that a pre-set rating and cover art
// survive. Requires ffmpeg; the rating check additionally requires
// kid3-cli. Mirrors internal/tagwrite's gated round-trip test.
func TestWriteRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	video := filepath.Join(dir, "clip.mp4")
	cover := filepath.Join(dir, "cover.jpg")

	// Synthesize a 10s test video and a cover image.
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", video)
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=64x64:d=1", "-frames:v", "1", cover)

	haveKid3 := false
	if _, err := exec.LookPath("kid3-cli"); err == nil {
		haveKid3 = true
		// Embed a 4-star rating and cover art.
		run(t, "kid3-cli", "-c", "set rating 80", "-c", "set picture:"+cover+" front", video)
	}

	rating := 4
	var restore *int
	if haveKid3 {
		restore = &rating
	}
	chapters := []Chapter{{Start: 0, Title: "First"}, {Start: 5, Title: "Second"}}
	if err := Write(video, chapters, 10, restore); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Chapters read back in order with their titles.
	got := probeChapters(t, video)
	if len(got) != 2 || got[0] != "First" || got[1] != "Second" {
		t.Fatalf("chapters = %v, want [First Second]", got)
	}

	// The output must be faststart (moov before mdat) so the browser can
	// seek/play over HTTP range requests.
	if moov, mdat := atomOffset(t, video, "moov"), atomOffset(t, video, "mdat"); moov > mdat {
		t.Errorf("moov (@%d) is after mdat (@%d); output is not faststart", moov, mdat)
	}

	if haveKid3 {
		// Cover art (an attached_pic video stream) survives the remux.
		if !probeHasCover(t, video) {
			t.Error("cover art not preserved across remux")
		}
		// The rating tag survives (re-applied after ffmpeg dropped it).
		if r := probeRating(t, video); r != "80" {
			t.Errorf("rating after remux = %q, want 80", r)
		}
	}

	// An untitled first chapter stays untitled and keeps its bounds: with
	// no title line ffmpeg gave it the next chapter's title.
	if err := Write(video, []Chapter{{Start: 0, Title: ""}, {Start: 5, Title: "Second"}}, 10, restore); err != nil {
		t.Fatalf("Write(untitled first): %v", err)
	}
	if got := probeChapters(t, video); len(got) != 2 || got[0] != "" || got[1] != "Second" {
		t.Fatalf("untitled first: chapters = %q, want [\"\" \"Second\"]", got)
	}

	// Clearing: an empty list removes all chapters.
	if err := Write(video, nil, 10, restore); err != nil {
		t.Fatalf("Write(clear): %v", err)
	}
	if got := probeChapters(t, video); len(got) != 0 {
		t.Fatalf("after clear, chapters = %v, want none", got)
	}
}

// TestWriteRefusesMatroskaWithoutTouchingTheFile is
// internal/thumbembed's container-swap regression, mirrored here:
// remux.MuxFormat muxes anything but .mov as MP4 regardless of the
// destination's real extension, so handing Write a .mkv did not fail —
// it silently produced an MP4 carrying a .mkv filename, with no error
// anywhere (TC-0108, finding
// 1). The contract now is that this never reaches ffmpeg, and the bytes
// are provably untouched.
func TestWriteRefusesMatroskaWithoutTouchingTheFile(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	video := filepath.Join(dir, "clip.mkv")
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", video)

	before, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}

	err = Write(video, []Chapter{{Start: 0, Title: "First"}}, 2, nil)
	if err == nil {
		t.Fatal("Write on a .mkv must be refused — remux would mux it as MP4 under its own name")
	}
	if !errors.Is(err, ErrUnsupportedContainer) {
		t.Errorf("want ErrUnsupportedContainer so callers can tell permanent from transient; got %v", err)
	}

	after, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused write must leave the file byte-identical; the .mkv was rewritten")
	}
	// The assertion that actually catches the bug: a byte compare alone
	// would also pass for a write that never ran.
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "format=format_name", "-of", "csv=p=0", video).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "matroska") {
		t.Errorf("container is now %q — the .mkv was remuxed to MP4 under its own name", strings.TrimSpace(string(out)))
	}
}

// TestWriteRefusesMovWithCoverArt is the second symptom recorded in
// TC-0108: ffmpeg's "mov"
// muxer flavor silently drops any attached_pic stream on any write, so a
// chapter edit on a .mov that already carries cover art destroyed it —
// contradicting this package's own former doc comment claiming `-map 0`
// preserves everything.
//
// The fixture is built under the "mp4" flavor (which *can* carry
// attached_pic — verified by TestWriteRoundTrip) and then pointed at
// through a .mov name, rather than produced directly as a .mov: ffmpeg's
// "mov" flavor cannot itself write an attached_pic stream at all, single
// pass or remuxed (verified empirically while writing this test — every
// invocation tried silently omitted the stream, matching
// internal/thumbembed's own finding). A real device .mov that already
// has a cover got it from something other than ffmpeg's own mov muxer,
// but what Supported and mediainfo.Probe see is identical either way, so
// this reproduces exactly the case the guard exists for.
func TestWriteRefusesMovWithCoverArt(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}

	dir := t.TempDir()
	mp4 := filepath.Join(dir, "clip.mp4")
	cover := filepath.Join(dir, "cover.jpg")
	video := filepath.Join(dir, "clip.mov")

	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", mp4)
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=64x64:d=1", "-frames:v", "1", cover)
	run(t, "kid3-cli", "-c", "set picture:"+cover+" front", mp4)
	if !probeHasCover(t, mp4) {
		t.Fatal("fixture setup: kid3-cli did not embed a cover — cannot test the guard")
	}
	if err := os.Rename(mp4, video); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}

	err = Write(video, []Chapter{{Start: 0, Title: "First"}}, 2, nil)
	if err == nil {
		t.Fatal("Write on a .mov carrying cover art must be refused — the mov muxer flavor would destroy it")
	}
	if !errors.Is(err, ErrCoverArtWouldBeLost) {
		t.Errorf("want ErrCoverArtWouldBeLost; got %v", err)
	}

	after, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a refused write must leave the file byte-identical")
	}
}

// TestWriteMovWithoutCoverStillWorks confirms the guard is scoped to
// files that actually carry a cover: chapterwrite's mp4Exts includes
// .mov (chapters are their own track, not an attached_pic stream), so an
// ordinary .mov with no cover art must remux cleanly, same as before
// the container guard existed.
func TestWriteMovWithoutCoverStillWorks(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	video := filepath.Join(dir, "clip.mov")
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", video)

	if err := Write(video, []Chapter{{Start: 0, Title: "Intro"}, {Start: 2, Title: "Middle"}}, 4, nil); err != nil {
		t.Fatalf("Write on a cover-less .mov should succeed: %v", err)
	}
	got := probeChapters(t, video)
	if len(got) != 2 || got[0] != "Intro" || got[1] != "Middle" {
		t.Fatalf("chapters = %v, want [Intro Middle]", got)
	}
	if probeHasCover(t, video) {
		t.Error("a cover-less .mov must not gain a cover from a chapter write")
	}
}

// atomOffset returns the byte offset of a top-level MP4 box (e.g. "moov",
// "mdat"), or -1 if absent. Used to assert faststart layout.
func atomOffset(t *testing.T, path, want string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var off int64
	for off+8 <= int64(len(data)) {
		size := int64(binary.BigEndian.Uint32(data[off : off+4]))
		typ := string(data[off+4 : off+8])
		if typ == want {
			return off
		}
		if size < 8 {
			break
		}
		off += size
	}
	return -1
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", name, err, out)
	}
}

func probeChapters(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "quiet",
		"-print_format", "json", "-show_chapters", path).Output()
	if err != nil {
		t.Fatalf("ffprobe chapters: %v", err)
	}
	var p struct {
		Chapters []struct {
			Tags map[string]string `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatalf("parse chapters: %v", err)
	}
	titles := make([]string, len(p.Chapters))
	for i, c := range p.Chapters {
		titles[i] = c.Tags["title"]
	}
	return titles
}

func probeHasCover(t *testing.T, path string) bool {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "quiet",
		"-print_format", "json", "-show_streams", path).Output()
	if err != nil {
		t.Fatalf("ffprobe streams: %v", err)
	}
	var p struct {
		Streams []struct {
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatalf("parse streams: %v", err)
	}
	for _, s := range p.Streams {
		if s.Disposition.AttachedPic == 1 {
			return true
		}
	}
	return false
}

// probeRating reads the star rating via kid3-cli. ffprobe can't be used
// here: it does not surface the MP4 'rate' atom as a format tag (the very
// reason internal/mp4tags exists), and ffprobe 8 returns nothing for it —
// so read the value back the same way the test wrote it.
func probeRating(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("kid3-cli", "-c", "get rating", path).Output()
	if err != nil {
		t.Fatalf("kid3 get rating: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestWritePreservesMode confirms the chapter remux does not leak the
// temp file's mode onto the library. The output is an os.CreateTemp
// (mode 0600) renamed over the original, so without a restore a
// group-readable video would silently become private to the server user.
// mtime is deliberately left as the remux produced it (not restored to the
// original) — a frozen mtime is invisible to a backup/sync tool keying
// change detection off it, and size necessarily changes here anyway since
// the container is rewritten; the caller resyncs the record via
// scan.RefreshFile.
func TestWritePreservesMode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	dir := t.TempDir()
	video := filepath.Join(dir, "clip.mp4")
	run(t, "ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=128x72:rate=10:duration=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", video)
	if err := os.Chmod(video, 0o644); err != nil {
		t.Fatal(err)
	}
	before := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(video, before, before); err != nil {
		t.Fatal(err)
	}

	if err := Write(video, []Chapter{{Start: 0, Title: "First"}}, 4, nil); err != nil {
		t.Fatalf("Write: %v", err)
	}

	st, err := os.Stat(video)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().After(before) {
		t.Errorf("mtime = %v, want it advanced past %v", st.ModTime(), before)
	}
	if st.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644 (temp file's 0600 must not leak through)", st.Mode().Perm())
	}
}
