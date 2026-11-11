package similar

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The argument vector is the whole contract with czkawka, so it is asserted
// exactly rather than spot-checked — a silently dropped -W or a lost trash
// exclusion is the kind of thing that only shows up as bad data much later.
func TestArgs(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want []string
	}{
		{
			name: "photo defaults carry only the mandatory flags",
			opts: Options{Kind: KindPhoto, Dirs: []string{"/media/pictures"}},
			want: []string{
				"image", "-d", "/media/pictures",
				"-E", trashGlob, "-E", dotDirGlob,
				"-C", "/out.json", "-N", "-W",
			},
		},
		{
			name: "several directories make one cross-library run",
			opts: Options{Kind: KindPhoto, Dirs: []string{"/media/pictures", "/media/phone"}},
			want: []string{
				"image", "-d", "/media/pictures", "-d", "/media/phone",
				"-E", trashGlob, "-E", dotDirGlob,
				"-C", "/out.json", "-N", "-W",
			},
		},
		{
			name: "photo tuning",
			opts: Options{
				Kind: KindPhoto, Dirs: []string{"/p"},
				MinSize: 16384, MaxSize: 1 << 30, Threads: 4,
				MaxDifference: 12, HashSize: 32, HashAlg: "Blockhash",
				IgnoreSameSize: true, IgnoreSameResolution: true,
			},
			want: []string{
				"image", "-d", "/p",
				"-E", trashGlob, "-E", dotDirGlob,
				"-C", "/out.json", "-N", "-W",
				"-T", "4", "-m", "16384", "-i", "1073741824",
				"-s", "12", "-c", "32", "-g", "Blockhash", "-J", "-Z",
			},
		},
		{
			name: "video maps to its own subcommand and tolerance flag",
			opts: Options{Kind: KindVideo, Dirs: []string{"/media/clips"}, Tolerance: 15, ScanDuration: 20},
			want: []string{
				"video", "-d", "/media/clips",
				"-E", trashGlob, "-E", dotDirGlob,
				"-C", "/out.json", "-N", "-W",
				"-t", "15", "-A", "20",
			},
		},
		{
			name: "audio becomes czkawka's music subcommand",
			opts: Options{
				Kind: KindAudio, Dirs: []string{"/media/music"},
				MusicSimilarity: "track_title,track_artist", ApproximateComparison: true,
			},
			want: []string{
				"music", "-d", "/media/music",
				"-E", trashGlob, "-E", dotDirGlob,
				"-C", "/out.json", "-N", "-W",
				"-z", "track_title,track_artist", "-a",
			},
		},
		{
			name: "caller exclusions come after the built-in ones",
			opts: Options{Kind: KindPhoto, Dirs: []string{"/p"}, Exclude: []string{"*/Screenshots/*"}},
			want: []string{
				"image", "-d", "/p",
				"-E", trashGlob, "-E", dotDirGlob, "-E", "*/Screenshots/*",
				"-C", "/out.json", "-N", "-W",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Args(tt.opts, "/out.json")
			if err != nil {
				t.Fatalf("Args: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Args mismatch\n got: %v\nwant: %v", got, tt.want)
			}
		})
	}
}

// The trash exclusion is load-bearing: czkawka walks the filesystem directly,
// so without it a deleted file is offered as a live similarity match.
func TestArgsAlwaysExcludesTrash(t *testing.T) {
	for _, kind := range []string{KindPhoto, KindVideo, KindAudio} {
		args, err := Args(Options{Kind: kind, Dirs: []string{"/p"}}, "/out.json")
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, trashGlob) {
			t.Errorf("%s: trash glob missing from %v", kind, args)
		}
		if !strings.Contains(joined, "-W") {
			t.Errorf("%s: -W missing, exit code %d would read as failure: %v", kind, exitCodeFound, args)
		}
	}
}

// A library under a dot directory must not be excluded wholesale by the
// dot-directory glob, which czkawka matches against the full path.
func TestArgsLibraryUnderDotDir(t *testing.T) {
	has := func(args []string, g string) bool { return strings.Contains(strings.Join(args, " "), g) }
	args, err := Args(Options{Kind: KindPhoto, Dirs: []string{"/media/photos"}}, "/out.json")
	if err != nil {
		t.Fatal(err)
	}
	if !has(args, dotDirGlob) {
		t.Errorf("ordinary dirs should exclude dot dirs: %v", args)
	}
	args, err = Args(Options{Kind: KindPhoto, Dirs: []string{"/media/photos", "/home/u/.local/pics"}}, "/out.json")
	if err != nil {
		t.Fatal(err)
	}
	if has(args, dotDirGlob) {
		t.Errorf("a dir under a dot directory must drop the dot-dir glob: %v", args)
	}
	if !has(args, trashGlob) {
		t.Errorf("the trash glob must stay: %v", args)
	}
}

func TestArgsRejects(t *testing.T) {
	if _, err := Args(Options{Kind: "mixed", Dirs: []string{"/p"}}, "/o"); !errors.Is(err, ErrUnsupportedKind) {
		t.Errorf("mixed: got %v, want ErrUnsupportedKind", err)
	}
	if _, err := Args(Options{Kind: KindPhoto}, "/o"); err == nil {
		t.Error("no directories: want an error")
	}
	if _, err := Args(Options{Kind: KindPhoto, Dirs: []string{"/p"}}, ""); err == nil {
		t.Error("no output file: want an error")
	}
}

// Fixtures are real czkawka 12.0.1 output, captured from synthesized media
// (a JPEG re-encoded at lower quality, a video re-scaled and re-encoded, one
// song at two bitrates) with the paths rewritten to look like libraries.
func fixture(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestParseImage(t *testing.T) {
	groups, err := Parse(fixture(t, "image.json"), KindPhoto)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(groups))
	}
	files := groups[0].Files
	if len(files) != 4 {
		t.Fatalf("got %d files, want 4", len(files))
	}

	// The first member is the one the rest were measured against.
	if files[0].Difference != 0 {
		t.Errorf("first member difference = %d, want 0", files[0].Difference)
	}
	// A PNG conversion and a lower-quality JPEG of the same image: different
	// bytes, different sizes, so csig could never group these.
	byName := map[string]Entry{}
	for _, f := range files {
		byName[filepath.Base(f.Path)] = f
	}
	png, ok := byName["converted.png"]
	if !ok {
		t.Fatalf("converted.png missing from %v", byName)
	}
	if png.Difference != 2 {
		t.Errorf("converted.png difference = %d, want 2", png.Difference)
	}
	if png.Width != 800 || png.Height != 600 {
		t.Errorf("converted.png dimensions = %dx%d, want 800x600", png.Width, png.Height)
	}
	if png.Size != 113760 {
		t.Errorf("converted.png size = %d, want 113760", png.Size)
	}
	if png.Modified == 0 {
		t.Error("converted.png modified date not parsed")
	}
}

func TestParseVideo(t *testing.T) {
	groups, err := Parse(fixture(t, "video.json"), KindVideo)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(groups) != 1 || len(groups[0].Files) != 2 {
		t.Fatalf("got %d groups; want 1 group of 2", len(groups))
	}
	e := groups[0].Files[0]
	if e.Codec != "h264" {
		t.Errorf("codec = %q, want h264", e.Codec)
	}
	if e.Duration != 30 {
		t.Errorf("duration = %v, want 30", e.Duration)
	}
	if e.Width != 640 || e.Height != 480 {
		t.Errorf("dimensions = %dx%d, want 640x480", e.Width, e.Height)
	}
	// The match is a 320x240 re-encode of the same source, which is the
	// entire point: no size or byte-level signature relates these two.
	other := groups[0].Files[1]
	if other.Width == e.Width && other.Size == e.Size {
		t.Error("expected the second member to differ in size and dimensions")
	}
}

func TestParseMusic(t *testing.T) {
	groups, err := Parse(fixture(t, "music.json"), KindAudio)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(groups) != 1 || len(groups[0].Files) != 2 {
		t.Fatalf("got %d groups; want 1 group of 2", len(groups))
	}
	e := groups[0].Files[0]
	if e.Title != "Test Song" || e.Artist != "Test Artist" {
		t.Errorf("tags = %q/%q, want Test Song/Test Artist", e.Title, e.Artist)
	}
	if e.Genre != "Rock" {
		t.Errorf("genre = %q, want Rock", e.Genre)
	}
	if e.Duration != 25 {
		t.Errorf("length = %v, want 25", e.Duration)
	}
	// Same track at two bitrates — the audio case csig cannot see.
	if groups[0].Files[1].Bitrate == e.Bitrate {
		t.Error("expected the two members to differ in bitrate")
	}
}

// czkawka's music entries report year as a JSON string, not a number, even
// though it reads as numeric. Decoding it into an int silently fails the
// whole group, so the type is pinned here.
func TestParseMusicYearIsAString(t *testing.T) {
	const doc = `[[
	  {"path":"/m/a.m4a","size":10,"modified_date":1,"track_title":"T","year":"2020"},
	  {"path":"/m/b.m4a","size":20,"modified_date":2,"track_title":"T","year":"2020"}
	]]`
	groups, err := Parse(strings.NewReader(doc), KindAudio)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := groups[0].Files[0].Year; got != "2020" {
		t.Errorf("year = %q, want 2020", got)
	}
}

func TestParseEmpty(t *testing.T) {
	// A scan that found nothing writes an empty array.
	groups, err := Parse(strings.NewReader("[]"), KindPhoto)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(groups) != 0 {
		t.Errorf("got %d groups, want 0", len(groups))
	}
	// And a run that wrote nothing at all is the same answer, not a failure.
	if groups, err = Parse(strings.NewReader(""), KindPhoto); err != nil || len(groups) != 0 {
		t.Errorf("empty document: got %d groups, %v", len(groups), err)
	}
}

func TestParseRejects(t *testing.T) {
	if _, err := Parse(strings.NewReader("[]"), "mixed"); !errors.Is(err, ErrUnsupportedKind) {
		t.Errorf("mixed: got %v, want ErrUnsupportedKind", err)
	}
	if _, err := Parse(strings.NewReader(`{"a":1}`), KindPhoto); err == nil {
		t.Error("object document: want an error")
	}
	if _, err := Parse(strings.NewReader(`[[{"path":"/a"}`), KindPhoto); err == nil {
		t.Error("truncated document: want an error")
	}
}

// A lone file is not a similarity match; czkawka does not emit such groups,
// but one must never reach the UI as a "duplicate".
func TestParseSkipsSingletonGroups(t *testing.T) {
	const doc = `[[{"path":"/p/a.jpg","size":1,"difference":0}],
	              [{"path":"/p/b.jpg","size":2},{"path":"/p/c.jpg","size":3}]]`
	groups, err := Parse(strings.NewReader(doc), KindPhoto)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(groups))
	}
	if len(groups[0].Files) != 2 {
		t.Errorf("kept the wrong group: %v", groups[0].Files)
	}
}

// The video shape embeds a full visual signature per file, which is the bulk
// of the document and is dropped rather than held in memory.
func TestParseDropsVideoSignatures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "video.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "visual_hashes") {
		t.Fatal("fixture no longer carries signatures; it cannot prove they are dropped")
	}
	groups, err := Parse(strings.NewReader(string(raw)), KindVideo)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// The parsed form is a small struct with no place to put them.
	if got := len(groups[0].Files); got != 2 {
		t.Fatalf("got %d files, want 2", got)
	}
}

func TestRunWithoutBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := Run(t.Context(), Options{Kind: KindPhoto, Dirs: []string{"/p"}}, ""); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("got %v, want ErrNotInstalled", err)
	}
}

// czkawka frames its diagnostics in dashed banners and writes them to
// STDOUT, not stderr — and a failure to start at all is reported as a
// CRITICAL ERROR while still exiting 0. Detecting that text is the only way
// such a run is distinguishable from one that simply found nothing.
func TestCriticalError(t *testing.T) {
	const out = `-------------------------------MESSAGES--------------------------------
Properly saved to file 60 cache entries.
---------------------------END OF MESSAGES-----------------------------
------------------------------CRITICAL ERROR---------------------------
Cannot start scan, because all included paths do not exist
--------------------------END OF CRITICAL ERROR------------------------
-------------------------------WARNINGS--------------------------------
Provided path must exist, ignoring /nope
---------------------------END OF WARNINGS-----------------------------`

	got := criticalError(out)
	if got != "Cannot start scan, because all included paths do not exist" {
		t.Errorf("criticalError = %q", got)
	}
	// Messages and warnings alone are not a failure.
	if got := criticalError(`-----MESSAGES-----
all good
-----END OF MESSAGES-----`); got != "" {
		t.Errorf("criticalError on a clean run = %q, want empty", got)
	}
	if got := criticalError(""); got != "" {
		t.Errorf("criticalError on empty output = %q", got)
	}
}

// The banner rules are noise in an error message; the text is the point.
func TestToolMessageStripsBanners(t *testing.T) {
	const out = `-------------------------------WARNINGS--------------------------------
Provided path must exist, ignoring /nope
---------------------------END OF WARNINGS-----------------------------`
	got := toolMessage(out, errors.New("exit status 1"))
	if strings.Contains(got, "---") {
		t.Errorf("banner rules survived: %q", got)
	}
	if !strings.Contains(got, "Provided path must exist") {
		t.Errorf("message text lost: %q", got)
	}
	// With nothing to say, the exit error is still better than nothing.
	if got := toolMessage("", errors.New("exit status 1")); got != "exit status 1" {
		t.Errorf("fallback = %q", got)
	}
}
