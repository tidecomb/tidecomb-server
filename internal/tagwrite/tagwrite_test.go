package tagwrite

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
)

// box builds a size-prefixed MP4 box (test helper).
func box(typ string, children ...[]byte) []byte {
	size := 8
	for _, c := range children {
		size += len(c)
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(size))
	b = append(b, typ...)
	for _, c := range children {
		b = append(b, c...)
	}
	return b
}

// titleFixture writes a minimal MP4 whose iTunes ilst holds the given title.
func titleFixture(t *testing.T, title string) string {
	t.Helper()
	data := binary.BigEndian.AppendUint32(nil, 1) // type 1 = UTF-8 text
	data = binary.BigEndian.AppendUint32(data, 0) // locale
	data = append(data, title...)
	ilst := box("ilst", box("\xa9nam", box("data", data)))
	moov := box("moov", box("udta", box("meta", []byte{0, 0, 0, 0}, ilst)))
	path := filepath.Join(t.TempDir(), "t.mp4")
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVerify(t *testing.T) {
	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }

	// A requested field that matches what's on disk passes.
	if err := verify(titleFixture(t, "Hello"), Fields{Title: s("Hello")}); err != nil {
		t.Errorf("matching title: unexpected error %v", err)
	}
	// No readable text field landed (kid3 silently wrote nothing) -> error.
	if err := verify(titleFixture(t, "Hello"), Fields{Title: s("Goodbye")}); err == nil {
		t.Error("mismatched title: want error, got nil")
	}
	// Rating-only edits are not verifiable via mp4tags -> no error even when
	// the file has no tags at all.
	empty := filepath.Join(t.TempDir(), "e.mp4")
	if err := os.WriteFile(empty, box("ftyp", []byte("isom")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verify(empty, Fields{Rating: i(3)}); err != nil {
		t.Errorf("rating-only: unexpected error %v", err)
	}
}

// TestWriteNonMP4Containers is the regression test for the false-negative
// write failure: kid3-cli tags mp3/flac/ogg/mkv correctly, but verify used
// to re-read every file with the MP4 ilst parser. That parser tolerates
// malformed boxes by design, so on a non-MP4 it returned empty tags and a
// nil error rather than refusing — every field then compared against "",
// and a perfectly good write was reported to the user as a failure while
// the file had in fact changed. See
// TC-0008.
//
// Each container here uses a different tag model — ID3v2, Vorbis comments,
// Matroska tags — none of which internal/mp4tags can read.
func TestWriteNonMP4Containers(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}
	s := func(v string) *string { return &v }

	for _, tc := range []struct {
		name    string
		synth   []string // ffmpeg args after "-v error", before the path
		tagless bool     // container kid3 cannot tag at all
	}{
		{name: "audio.mp3", synth: []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1"}},
		{name: "audio.flac", synth: []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1"}},
		{name: "audio.ogg", synth: []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1"}},
		{name: "clip.mkv", synth: []string{"-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=10",
			"-c:v", "libx264", "-pix_fmt", "yuv420p"}},
		// AVI's RIFF INFO chunks have no tag kid3 will write, so the write
		// genuinely does nothing and must still be reported as a failure.
		{name: "clip.avi", synth: []string{"-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=10",
			"-c:v", "mpeg4"}, tagless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name)
			args := append([]string{"-v", "error"}, tc.synth...)
			// The encoders here are build-time optional in ffmpeg, so an
			// unavailable one skips rather than fails the suite.
			if out, err := exec.Command("ffmpeg", append(args, path)...).CombinedOutput(); err != nil {
				t.Skipf("cannot synthesize %s with this ffmpeg: %v: %s", tc.name, err, out)
			}

			err := Write(path, Fields{Title: s("Autumn Leaves"), Artist: s("Grace and Henry")})
			if tc.tagless {
				if err == nil {
					t.Fatal("want error for a container kid3 cannot tag, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("Write: unexpected error %v", err)
			}
			// Independently confirm the tag really is on disk, so a passing
			// verify cannot be mistaken for a verify that simply gave up.
			got, err := readTag(path, "title")
			if err != nil {
				t.Fatalf("readTag: %v", err)
			}
			if got != "Autumn Leaves" {
				t.Errorf("title on disk: want %q, got %q", "Autumn Leaves", got)
			}
		})
	}
}

// TestWriteMOVAlias is the regression test for editing a QuickTime '.mov':
// kid3/TagLib resolves the writer by extension and has no MOV writer, so a
// direct write is a silent no-op even though the bytes are an MP4 container.
// runKid3 edits it under a temporary '.mp4' name; here we confirm the tag
// lands, the original '.mov' name and mode survive, and no alias is left
// behind. An ffmpeg '.mov' is 'qt '-brand with no metadata box, the exact
// shape that used to fail. See TC-0001.
func TestWriteMOVAlias(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}
	s := func(v string) *string { return &v }

	dir := t.TempDir()
	path := filepath.Join(dir, "IMG_0048.MOV") // upper-case ext, as a phone writes
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize .mov with this ffmpeg: %v: %s", err, out)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// A full timestamp (kept for camera-roll date sorting) must round-trip,
	// not just a bare date.
	const wantDate = "2021-06-18 14:30:00"
	if err := Write(path, Fields{Title: s("Autumn Leaves"), Date: s(wantDate)}); err != nil {
		t.Fatalf("Write to .mov: unexpected error %v", err)
	}

	// The tag really landed, read back through the .mov path.
	got, err := mp4tags.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if got.Title != "Autumn Leaves" || got.Date != wantDate {
		t.Errorf("on disk: title=%q date=%q, want Autumn Leaves / %q", got.Title, got.Date, wantDate)
	}

	// The original name and mode survive, and no alias is left behind.
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("original .mov must still exist: %v", err)
	}
	if after.Mode() != before.Mode() {
		t.Errorf("mode changed: %v -> %v", before.Mode(), after.Mode())
	}
	if _, err := os.Stat(path + ".tctag.mp4"); !os.IsNotExist(err) {
		t.Errorf("alias file should be cleaned up, stat err = %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("expected only the .mov in the dir, got %d entries", len(entries))
	}
}

// TestVerifyDispatchesByContainer pins the routing itself: an MP4 goes to
// the ilst parser, anything else to the kid3 read-back. Without kid3-cli
// only the MP4 half is meaningful.
func TestVerifyDispatchesByContainer(t *testing.T) {
	s := func(v string) *string { return &v }

	// An .mp4 with no ilst at all: the ilst path runs and reports the miss.
	empty := filepath.Join(t.TempDir(), "e.mp4")
	if err := os.WriteFile(empty, box("ftyp", []byte("isom")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verify(empty, Fields{Title: s("Hello")}); err == nil {
		t.Error("mp4 with no tags: want error, got nil")
	}

	// The same bytes named .mp3 must NOT be judged by the ilst parser. With
	// kid3-cli present the read-back reports the miss; without it the exec
	// fails and verify declines to call it a failure. Either way it must not
	// reach the ilst path, whose empty-tags result is meaningless here.
	notMP4 := filepath.Join(t.TempDir(), "e.mp3")
	if err := os.WriteFile(notMP4, box("ftyp", []byte("isom")), 0o644); err != nil {
		t.Fatal(err)
	}
	err := verify(notMP4, Fields{Title: s("Hello")})
	if Available() && err == nil {
		t.Error("non-mp4 with no tags: want error from the kid3 read-back, got nil")
	}
	if !Available() && err != nil {
		t.Errorf("non-mp4 without kid3-cli: want nil (cannot verify), got %v", err)
	}
}

// TestStripBenignWarnings covers the Qt locale-warning carve-out (see
// qtLocaleWarning): kid3-cli's Qt runtime prints this to stderr and still
// exits 0 when the process environment has no UTF-8 locale (e.g. a
// container with LANG unset), so it must not be mistaken for a write
// failure. Any other text — with or without the warning present — must
// still surface as a failure.
func TestStripBenignWarnings(t *testing.T) {
	const qtWarning = `Detected locale "C" with character encoding "ANSI_X3.4-1968", which is not UTF-8.
Qt depends on a UTF-8 locale, and has switched to "C.UTF-8" instead.
If this causes problems, reconfigure your locale. See the locale(1) manual
for more information.`

	cases := []struct {
		name string
		msg  string
		want string
	}{
		{"empty", "", ""},
		{"qt warning alone", qtWarning, ""},
		{"qt warning with surrounding whitespace", "  " + qtWarning + "  \n", ""},
		{"qt warning plus real error", qtWarning + "\nFile not found", "File not found"},
		{"real error plus qt warning", "File not found\n" + qtWarning, "File not found"},
		{"unrelated warning text", "some other kid3-cli message", "some other kid3-cli message"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stripBenignWarnings(c.msg); got != c.want {
				t.Errorf("stripBenignWarnings(%q): want %q, got %q", c.msg, c.want, got)
			}
		})
	}
}

func TestCommands(t *testing.T) {
	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }

	// No edits -> no commands (Write is a no-op).
	if got := (Fields{}).commands("x.m4a"); got != nil {
		t.Fatalf("empty Fields: want nil commands, got %v", got)
	}

	got := Fields{Genre: s("AA"), Title: s(""), Rating: i(3)}.commands("x.m4a")
	want := []string{
		`set "title" ""`,    // empty clears the tag
		`set "genre" "AA"`,  // set
		`set "rating" "60"`, // 3 stars * 20
	}
	if len(got) != len(want) {
		t.Fatalf("commands: want %d %v, got %d %v", len(want), want, len(got), got)
	}
	for k := range want {
		if got[k] != want[k] {
			t.Fatalf("commands[%d]: want %q, got %q", k, want[k], got[k])
		}
	}

	// Rating 0 clears rather than writing a value.
	if a := (Fields{Rating: i(0)}).commands("x.m4a"); len(a) != 1 || a[0] != `set "rating" ""` {
		t.Fatalf("rating 0: want clear, got %v", a)
	}

	// date and track number use kid3-cli's frame names.
	dt := Fields{Date: s("2021"), Track: s("3")}.commands("x.m4a")
	if len(dt) != 2 || dt[0] != `set "date" "2021"` || dt[1] != `set "track number" "3"` {
		t.Fatalf("date/track commands: got %v", dt)
	}

	// Values are double-quote/backslash escaped for kid3-cli's tokenizer.
	if c := setCmd("genre", `say "hi"\n`); c != `set "genre" "say \"hi\"\\n"` {
		t.Fatalf("escaping: got %q", c)
	}
}

// TestWriteRoundTrip writes every editable field with kid3-cli and
// confirms internal/mp4tags reads back the exact values — proving the
// writes land in the ilst atoms the scanner reads. Requires ffmpeg (to
// synthesize a valid MP4) and kid3-cli.
func TestWriteRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}

	path := filepath.Join(t.TempDir(), "clip.mp4")
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=1",
		"-shortest", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v: %s", err, out)
	}

	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }
	ks := func(v ...string) *[]string { return &v }
	if err := Write(path, Fields{
		Title:       s("Autumn Leaves"),
		Artist:      s("Grace and Henry"),
		Album:       s("Spring"),
		AlbumArtist: s("Various"),
		Genre:       s("AA"),
		Comment:     s("edited via mm"),
		Date:        s("2021"),
		Track:       s("3"),
		Rating:      i(3),
		Keywords:    ks("game", "screenshot"),
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	tags, err := mp4tags.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile after write: %v", err)
	}
	checks := []struct {
		field, got, want string
	}{
		{"title", tags.Title, "Autumn Leaves"},
		{"artist", tags.Artist, "Grace and Henry"},
		{"album", tags.Album, "Spring"},
		{"album_artist", tags.AlbumArtist, "Various"},
		{"genre", tags.Genre, "AA"},
		{"comment", tags.Comment, "edited via mm"},
		{"date", tags.Date, "2021"}, // bare year round-trips through ©day
		// kid3 writes keywords as a comma-joined string; mp4tags reads it
		// back from the freeform ----:keywords atom.
		{"keywords", tags.Keywords, "game, screenshot"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: want %q, got %q", c.field, c.want, c.got)
		}
	}
	// Track lives in the binary trkn atom, which internal/mp4tags does not
	// decode (it comes from ffprobe at scan time), so verify it via ffprobe.
	if _, err := exec.LookPath("ffprobe"); err == nil {
		out, _ := exec.Command("ffprobe", "-v", "error",
			"-show_entries", "format_tags=track", "-of", "default=nw=1:nk=1", path).Output()
		if got := strings.TrimSpace(string(out)); got != "3" {
			t.Errorf("track via ffprobe: want %q, got %q", "3", got)
		}
	}
	// Rating 3 stars is written as 60 (percent); the scanner normalizes
	// 60 -> (60+10)/20 = 3. Assert the raw atom value here.
	if tags.Rating != "60" {
		t.Errorf("rating atom: want %q, got %q", "60", tags.Rating)
	}

	// Clearing: an empty Genre removes the atom.
	if err := Write(path, Fields{Genre: s("")}); err != nil {
		t.Fatalf("Write clear: %v", err)
	}
	if tags, err := mp4tags.ParseFile(path); err != nil {
		t.Fatalf("ParseFile after clear: %v", err)
	} else if tags.Genre != "" {
		t.Errorf("genre after clear: want empty, got %q", tags.Genre)
	}
}

// TestWritePreservesMode confirms a kid3 tag edit leaves the file's
// permissions alone and lets mtime advance. TagLib edits the atoms in
// place, so mode is the only attribute fsattr needs to restore here; mtime
// is deliberately not restored — a frozen mtime is invisible to a
// backup/sync tool keying change detection off it, and nothing internal
// depends on it advancing either way: the caller re-extracts and rewrites
// the record in the same request (scan.RefreshFile).
func TestWritePreservesMode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}

	path := filepath.Join(t.TempDir(), "clip.m4a")
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v: %s", err, out)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	beforeMtime := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(path, beforeMtime, beforeMtime); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	title := "Autumn Leaves"
	if err := Write(path, Fields{Title: &title}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().After(beforeMtime) {
		t.Errorf("mtime = %v, want it advanced past %v", st.ModTime(), beforeMtime)
	}
	if st.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", st.Mode().Perm())
	}
	// The tag write must still have happened — and it changes the byte
	// count, which is exactly how a scan notices an edit like this made by
	// some other tool.
	if st.Size() == before.Size() {
		t.Errorf("size unchanged at %d; the write may not have landed", st.Size())
	}
	tags, err := mp4tags.ParseFile(path)
	if err != nil || tags.Title != title {
		t.Errorf("title did not round-trip: %v (err %v)", tags, err)
	}
}

// paddedFixture writes a minimal MP4 whose meta box carries `pad` bytes of
// 'free' padding beside the ilst — the shape TagLib leaves behind after it has
// written a file once.
func paddedFixture(t *testing.T, pad int) string {
	t.Helper()
	data := binary.BigEndian.AppendUint32(nil, 1)
	data = binary.BigEndian.AppendUint32(data, 0)
	data = append(data, "Hello"...)
	children := [][]byte{box("ilst", box("\xa9nam", box("data", data)))}
	if pad > 0 {
		children = append(children, box("free", make([]byte, pad)))
	}
	moov := box("moov", box("udta", box("meta", append([]byte{0, 0, 0, 0}, concat(children)...))))
	path := filepath.Join(t.TempDir(), "t.mp4")
	if err := os.WriteFile(path, append(box("ftyp", []byte("isom")), moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func concat(parts [][]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// TestFitsInPlace covers the decision that keeps WriteSafe cheap: an edit that
// the file's existing padding can absorb is written directly, because TagLib
// cannot move any media data to make room for it. Everything else — above all
// a file that has never been tagged, which carries no padding at all — has to
// go through the copy.
func TestFitsInPlace(t *testing.T) {
	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }

	unpadded := paddedFixture(t, 0)
	padded := paddedFixture(t, 934) // what TagLib actually leaves on an iPhone clip

	if fitsInPlace(unpadded, Fields{Rating: i(2)}) {
		t.Error("a file with no padding must not take the in-place path")
	}
	if !fitsInPlace(padded, Fields{Rating: i(2)}) {
		t.Error("a rating must fit in 934 bytes of padding")
	}
	if !fitsInPlace(padded, Fields{Title: s(strings.Repeat("x", 200))}) {
		t.Error("a 200-char title must fit in 934 bytes of padding")
	}
	// An edit too large for the padding is a whole-file rewrite, so it must
	// be protected however much padding there is.
	if fitsInPlace(padded, Fields{Comment: s(strings.Repeat("x", 2000))}) {
		t.Error("a 2000-char comment must not claim to fit in 934 bytes")
	}
	// Formats this package cannot measure are never assumed safe.
	mp3 := filepath.Join(t.TempDir(), "t.mp3")
	if err := os.WriteFile(mp3, []byte("ID3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fitsInPlace(mp3, Fields{Rating: i(2)}) {
		t.Error("a non-MP4 file must not take the in-place path")
	}
}

// TestGrowthBound checks the bound only ever over-estimates: under-estimating
// sends a whole-file rewrite down the unprotected path.
func TestGrowthBound(t *testing.T) {
	s := func(v string) *string { return &v }
	if got := growthBound("x.m4a", Fields{}); got != growthMargin {
		t.Errorf("empty edit bound = %d, want the bare margin %d", got, growthMargin)
	}
	title := "a title of some length"
	got := growthBound("x.m4a", Fields{Title: s(title)})
	if min := int64(len(title)); got <= min {
		t.Errorf("bound %d does not exceed the payload it must cover (%d)", got, min)
	}
	// Every additional field can only widen the bound.
	two := growthBound("x.m4a", Fields{Title: s(title), Artist: s("someone")})
	if two <= got {
		t.Errorf("bound for two fields (%d) must exceed one field (%d)", two, got)
	}
}

// TestWriteSafeViaCopy is the end-to-end check that the protected path
// leaves a correct file: tags applied, media intact, mode preserved exactly
// as the in-place path preserves it, and mtime deliberately left advanced
// (not restamped to the original) so a backup/sync tool sees the edit.
func TestWriteSafeViaCopy(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mp4")
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=1",
		"-shortest", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v: %s", err, out)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, before, before); err != nil {
		t.Fatal(err)
	}

	// A freshly muxed file has no tag padding, so this is the copy path —
	// the expensive, protected one.
	if fitsInPlace(path, Fields{Title: strPtr("Copied Safely")}) {
		t.Fatal("a freshly muxed file should have no tag padding")
	}
	route, err := WriteSafe(path, Fields{Title: strPtr("Copied Safely"), Rating: intPtr(4)},
		WhenResizing)
	if err != nil {
		t.Fatalf("WriteSafe: %v", err)
	}
	if route != RouteCopy {
		t.Errorf("route = %q, want %q — a file with no padding must be copied", route, RouteCopy)
	}

	tags, err := mp4tags.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if tags.Title != "Copied Safely" {
		t.Errorf("title = %q, want %q", tags.Title, "Copied Safely")
	}
	if missing, err := mp4tags.MissingBytes(path); err != nil || missing != 0 {
		t.Errorf("file is truncated after WriteSafe: missing=%d err=%v", missing, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(before) {
		t.Errorf("mtime = %v, want it advanced past %v (no -P equivalent: the copy leaves mtime as the write produced it)", info.ModTime(), before)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640 (the copy must not narrow permissions)", info.Mode().Perm())
	}
	// No temp may survive a successful write.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}

	// Now that TagLib has padded the file, the same edit takes the cheap path.
	if !fitsInPlace(path, Fields{Rating: intPtr(2)}) {
		t.Error("after the first write the file should carry padding for a rating")
	}
}

func strPtr(v string) *string { return &v }
func intPtr(v int) *int       { return &v }

// TestProtectedWriteSurvivesATornWrite is the test that stands in for the
// failure this whole path exists for.
//
// The drive vanishing mid-write cannot be reproduced in a test suite, and the
// 2026-08-15 incident is not reproducible either — it needed a specific USB
// port on a specific machine. What CAN be reproduced is its signature: a copy
// that ends up shorter than its own box chain declares. So the tagging step is
// replaced with one that truncates the copy exactly as a dying drive did, and
// the assertion is the guarantee we actually make — whatever happens to the
// copy, the original file is untouched, byte for byte.
func TestProtectedWriteSurvivesATornWrite(t *testing.T) {
	// A fixture with real media after the tags, so a truncation of the size
	// seen in the incident is meaningful rather than off the end of the file.
	withMedia := func(t *testing.T, pad int) string {
		t.Helper()
		p := paddedFixture(t, pad)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, append(b, box("mdat", make([]byte, 4096))...), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	original := func(t *testing.T) (string, []byte) {
		t.Helper()
		p := withMedia(t, 0) // no padding: this edit must take the copy path
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return p, b
	}
	unchanged := func(t *testing.T, path string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("the original is gone entirely: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("the original changed: %d bytes now, %d before", len(got), len(want))
		}
	}
	noTempsLeft := func(t *testing.T, path string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), tempPrefix) {
				t.Errorf("temp left behind: %s", e.Name())
			}
		}
	}

	restore := tagCopy
	t.Cleanup(func() { tagCopy = restore })

	// 1. The write is torn: the copy is left short of what its boxes declare,
	//    and — as the real failure did — it reports success anyway.
	t.Run("copy truncated but reported as written", func(t *testing.T) {
		path, before := original(t)
		tagCopy = func(tmp string, _ Fields) error {
			info, err := os.Stat(tmp)
			if err != nil {
				return err
			}
			return os.Truncate(tmp, info.Size()-987) // the exact 2026-08-15 shortfall
		}
		_, err := WriteSafe(path, Fields{Rating: intPtr(2)}, WhenResizing)
		if err == nil {
			t.Error("a truncated copy must not be renamed over the original")
		} else if !strings.Contains(err.Error(), "987") {
			t.Errorf("error should name the shortfall, got: %v", err)
		}
		unchanged(t, path, before)
		noTempsLeft(t, path)
	})

	// 2. The write fails outright — the ordinary error path.
	t.Run("write fails", func(t *testing.T) {
		path, before := original(t)
		tagCopy = func(string, Fields) error { return errors.New("drive went away") }
		if _, err := WriteSafe(path, Fields{Rating: intPtr(2)}, WhenResizing); err == nil {
			t.Error("want the writer's error, got nil")
		}
		unchanged(t, path, before)
		noTempsLeft(t, path)
	})

	// 3. Always protects the edits that WhenResizing would write in place, so
	//    a torn write cannot damage even the tag region.
	t.Run("Always routes a fitting edit through the copy too", func(t *testing.T) {
		path := withMedia(t, 934)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !fitsInPlace(path, Fields{Rating: intPtr(2)}) {
			t.Fatal("fixture should have room for a rating in place")
		}
		called := false
		tagCopy = func(string, Fields) error {
			called = true
			return errors.New("drive went away")
		}
		if _, err := WriteSafe(path, Fields{Rating: intPtr(2)}, Always); err == nil {
			t.Error("want the writer's error, got nil")
		}
		if !called {
			t.Error("Always must take the copy path even when the edit fits")
		}
		unchanged(t, path, before)
		noTempsLeft(t, path)
	})
}

// TestCheckIntactRejectsATruncatedFile covers the in-place path's own guard:
// the write that is not routed through a copy still must not be reported as
// successful if it left the file short.
func TestCheckIntactRejectsATruncatedFile(t *testing.T) {
	path := paddedFixture(t, 934)
	if err := checkIntact(path); err != nil {
		t.Errorf("an intact file must pass: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-10); err != nil {
		t.Fatal(err)
	}
	err = checkIntact(path)
	if err == nil {
		t.Fatal("a truncated file must be rejected")
	}
	if !strings.Contains(err.Error(), "10 bytes") {
		t.Errorf("error should name the shortfall, got: %v", err)
	}
	// A format with no box chain to measure is not evidence of damage.
	mp3 := filepath.Join(t.TempDir(), "t.mp3")
	if err := os.WriteFile(mp3, []byte("ID3 and then some"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkIntact(mp3); err != nil {
		t.Errorf("a non-MP4 file must not be judged: %v", err)
	}
}

// TestTempPrefixIsSwept guards the drift that matters more than it looks: a
// work file here is a full copy of the media file, and the leading dot that
// keeps it out of the index also keeps it out of a file manager's default
// view. If the scheduler's temp_sweep does not know the prefix, an abandoned
// copy of a multi-gigabyte video is invisible and permanent.
func TestTempPrefixIsSwept(t *testing.T) {
	for _, p := range remux.TempPrefixes {
		if p == tempPrefix {
			return
		}
	}
	t.Errorf("%q is not in remux.TempPrefixes %v — abandoned temps would never be collected",
		tempPrefix, remux.TempPrefixes)
}

// TestWriteSafeReportsItsRoute: the route is a measurement the server records,
// so it has to be what actually happened rather than a second guess.
func TestWriteSafeReportsItsRoute(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !Available() {
		t.Skip("kid3-cli not installed")
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "aac", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v: %s", err, out)
	}

	// First write on an unpadded file: the expensive path.
	route, err := WriteSafe(path, Fields{Rating: intPtr(3)}, WhenResizing)
	if err != nil {
		t.Fatal(err)
	}
	if route != RouteCopy {
		t.Errorf("first write route = %q, want %q", route, RouteCopy)
	}
	// Second write fits the padding TagLib just left: the instant path.
	route, err = WriteSafe(path, Fields{Rating: intPtr(4)}, WhenResizing)
	if err != nil {
		t.Fatal(err)
	}
	if route != RouteInPlace {
		t.Errorf("second write route = %q, want %q", route, RouteInPlace)
	}
	// Always overrides the decision.
	route, err = WriteSafe(path, Fields{Rating: intPtr(5)}, Always)
	if err != nil {
		t.Fatal(err)
	}
	if route != RouteCopy {
		t.Errorf("Always route = %q, want %q", route, RouteCopy)
	}
}

// TestAlreadyIncompleteFileIsNotBlamedOnTheWrite covers the misattribution
// that would otherwise make the torn-write alert untrustworthy.
//
// A file truncated by something else — an interrupted copy, an rsync that died
// — is short before anyone edits it. Without the pre-check the write runs, the
// after-check finds the file short, and the user is told their drive lost the
// write. The alert built on that signal is supposed to mean "your storage is
// failing right now", so a false positive from a years-old bad copy is worse
// than no alert.
func TestAlreadyIncompleteFileIsNotBlamedOnTheWrite(t *testing.T) {
	path := paddedFixture(t, 934)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Real media after the tags, then cut it short the way a failed copy does.
	if err := os.WriteFile(path, append(b, box("mdat", make([]byte, 4096))...), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-2048); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	err = Write(path, Fields{Rating: intPtr(3)})
	if err == nil {
		t.Fatal("writing to an already-incomplete file should be refused")
	}
	if !errors.Is(err, ErrIncomplete) {
		t.Errorf("want ErrIncomplete, got %v", err)
	}
	if errors.Is(err, ErrTorn) {
		t.Error("pre-existing damage must not be reported as a torn write")
	}
	if !strings.Contains(err.Error(), "restore it from a backup") {
		t.Errorf("the error should say what to do about it: %v", err)
	}

	// And the file is untouched: refusing means refusing, not half-writing.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the refused write still modified the file")
	}
}
