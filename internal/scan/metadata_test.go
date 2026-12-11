package scan

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
)

func TestRatingStars(t *testing.T) {
	cases := []struct {
		raw   string
		stars int
		ok    bool
	}{
		{"", 0, false}, {"abc", 0, false}, {"-1", 0, false},
		{"0", 0, true},
		// percent scale (Kid3 default: stars x 20) — what we write
		{"20", 1, true}, {"60", 3, true}, {"64", 3, true}, {"80", 4, true}, {"100", 5, true},
		// POPM scale
		{"1", 1, true}, {"128", 3, true}, {"196", 4, true}, {"255", 5, true},
		// 0-5 taken literally: the Matroska spec's scale, and what a tool
		// writing plain star counts into a Vorbis RATING produces. Before
		// this branch existed every one of these collapsed to 1 star.
		{"2", 2, true}, {"3", 3, true}, {"4", 4, true}, {"5", 5, true},
	}
	for _, c := range cases {
		stars, ok := ratingStars(c.raw)
		if stars != c.stars || ok != c.ok {
			t.Errorf("ratingStars(%q) = %d,%v want %d,%v", c.raw, stars, ok, c.stars, c.ok)
		}
	}
}

func oneFile(t *testing.T, s *db.Store) db.File {
	t.Helper()
	files, err := s.SearchFiles(context.Background(), "", nil, "", 0, 0)
	if err != nil || len(files) == 0 {
		t.Fatalf("search: %v len=%d", err, len(files))
	}
	return files[0]
}

func TestRefreshMetadataAudioPathFallback(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	lib.Type = config.MediaTypeAudio
	// A stub m4a: no parseable tags, no ffprobe result — artist/album
	// come from the Plex-style ARTIST/ALBUM/track layout and title
	// from the filename.
	addFile(t, lib.Path, "Taylor Swift/Unknown Album/Fate of Ophelia.m4a", "xx")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 {
		t.Fatalf("refresh: %+v", res)
	}
	f := oneFile(t, s)
	if f.Artist != "Taylor Swift" || f.Album != "Unknown Album" || f.Title != "Fate of Ophelia" {
		t.Errorf("path fallback: artist=%q album=%q title=%q", f.Artist, f.Album, f.Title)
	}
}

// TestRefreshMetadataNonMP4Rating covers reading star ratings out of the
// containers internal/mp4tags cannot parse: Vorbis comments (flac/ogg) and
// Matroska tags, all of which ffprobe surfaces as RATING. Before this was
// wired up the rating was silently dropped on every one of them — a file
// could be rated on disk and still report as unrated, which also made
// `--missing rating` list it.
//
// The tag is written with kid3-cli rather than through internal/tagwrite so
// this exercises the read path on its own, the way a foreign tool's rating
// would arrive.
//
// mp3 is included too, but reaches the rating by a different route: its
// POPM frame is invisible to ffprobe, so internal/id3 parses it directly.
func TestRefreshMetadataNonMP4Rating(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("kid3-cli"); err != nil {
		t.Skip("kid3-cli not installed")
	}
	for _, tc := range []struct {
		name  string
		synth []string
		audio bool
	}{
		{name: "a.flac", synth: []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1"}, audio: true},
		{name: "a.ogg", synth: []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1"}, audio: true},
		// mp3's rating comes from the POPM frame via internal/id3, not ffprobe.
		{name: "a.mp3", synth: []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1"}, audio: true},
		{name: "a.mkv", synth: []string{"-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=10",
			"-c:v", "libx264", "-pix_fmt", "yuv420p"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, lib := testSetup(t)
			ctx := context.Background()
			if tc.audio {
				lib.Type = config.MediaTypeAudio
			}
			path := filepath.Join(lib.Path, tc.name)
			args := append([]string{"-v", "error"}, tc.synth...)
			if out, err := exec.Command("ffmpeg", append(args, path)...).CombinedOutput(); err != nil {
				t.Skipf("cannot synthesize %s with this ffmpeg: %v: %s", tc.name, err, out)
			}
			// 4 stars on the percent scale, which is what we write.
			if out, err := exec.Command("kid3-cli", "-c", "set rating 80", path).CombinedOutput(); err != nil {
				t.Skipf("kid3-cli cannot tag %s here: %v: %s", tc.name, err, out)
			}

			if _, err := Scan(ctx, s, lib); err != nil {
				t.Fatal(err)
			}
			if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
				t.Fatal(err)
			}
			f := oneFile(t, s)
			if f.Rating == nil {
				t.Fatalf("%s: rating is unset, want 4", tc.name)
			}
			if *f.Rating != 4 {
				t.Errorf("%s: rating = %d, want 4", tc.name, *f.Rating)
			}
		})
	}
}

func TestParseTrack(t *testing.T) {
	for in, want := range map[string]int{"3": 3, "3/12": 3, " 7 / 9": 7, "": 0, "x": 0} {
		if got := parseTrack(in); got != want {
			t.Errorf("parseTrack(%q) = %d, want %d", in, got, want)
		}
	}
}

// A numeric parent directory no longer supplies a rating: ratings come
// only from the file's tags.
func TestRefreshMetadataIgnoresPathRating(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	addFile(t, lib.Path, "CC/Album/4/a.mp4", "xxxx")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending != 1 || res.Updated != 1 || res.Failed != 0 {
		t.Fatalf("refresh: %+v", res)
	}
	f := oneFile(t, s)
	if f.Rating != nil {
		t.Errorf("rating=%v, want unrated (folder must not set a rating)", *f.Rating)
	}

	// Second refresh: nothing pending.
	res, err = RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending != 0 {
		t.Fatalf("expected nothing pending, got %+v", res)
	}
}

// id3OnlyMP3 writes a file that is a complete ID3v2 tag and no audio at
// all — an aborted iTunes copy, which is what the Music library's sixteen
// "16 failed" files turned out to be. ffprobe rejects it outright, and
// because .mp3 has no native tag reader here there is no second source.
func id3OnlyMP3(t *testing.T, base, rel string) {
	t.Helper()
	const body = 2048
	h := []byte{'I', 'D', '3', 3, 0, 0,
		// syncsafe size: 7 bits per byte
		byte(body >> 21 & 0x7f), byte(body >> 14 & 0x7f),
		byte(body >> 7 & 0x7f), byte(body & 0x7f)}
	addFile(t, base, rel, string(h)+strings.Repeat("\x00", body))
}

// A file that cannot be read must say why. The count on its own ("16
// failed") named no file and gave no reason, so the one person who could
// fix it had nothing to go on.
func TestRefreshMetadataFailureCarriesReason(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	s, lib := testSetup(t)
	ctx := context.Background()
	lib.Type = config.MediaTypeAudio
	id3OnlyMP3(t, lib.Path, "Madonna/The Immaculate Collection/01 Holiday.mp3")
	if _, err := Scan(ctx, s, lib); err != nil {
		t.Fatal(err)
	}

	var got []Failure
	res, err := RefreshMetadata(ctx, s, lib, MetaOptions{
		Workers:   2,
		OnFailure: func(f Failure) { got = append(got, f) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 1 || res.Updated != 0 {
		t.Fatalf("refresh: %+v", res)
	}
	if len(res.Failures) != 1 {
		t.Fatalf("Failures = %+v, want 1", res.Failures)
	}
	f := res.Failures[0]
	if f.Path != "Madonna/The Immaculate Collection/01 Holiday.mp3" {
		t.Errorf("Path = %q", f.Path)
	}
	if f.ID == "" {
		t.Error("Failure.ID is empty; the UI cannot link to the file")
	}
	// The point of the whole change: a real explanation, not "exit status 1".
	if !strings.Contains(f.Reason, "ffprobe") {
		t.Errorf("Reason = %q, want it to name ffprobe", f.Reason)
	}
	if strings.Contains(f.Reason, "exit status") {
		t.Errorf("Reason = %q: ffprobe's own message was lost", f.Reason)
	}
	// OnFailure must see exactly what the result recorded.
	if len(got) != 1 || got[0] != f {
		t.Errorf("OnFailure got %+v, want %+v", got, res.Failures)
	}

	// A failed file stays pending so a later repair is picked up — this is
	// deliberate, and it is why a rerun reports "0 of 16 re-read, 16 failed".
	res, err = RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending != 1 || res.Failed != 1 {
		t.Fatalf("rerun: %+v, want the file still pending", res)
	}
}

// ffprobe missing from PATH is an operator problem affecting every file,
// not a problem with any one file, and must not be reported as if a file
// were corrupt.
func TestExtractFailReasonDistinguishesMissingFfprobe(t *testing.T) {
	r := extractFailReason(".mp3", false, false, nil, nil)
	if !strings.Contains(r, "not found on PATH") {
		t.Errorf("missing ffprobe: %q", r)
	}
	probeErr := errors.New("ffprobe /x.mp3: Invalid data found when processing input")
	if r := extractFailReason(".mp3", false, true, nil, probeErr); r != probeErr.Error() {
		t.Errorf("non-mp4: %q, want ffprobe's message alone", r)
	}
	tagErr := errors.New("parsing mp4 atoms: bad box")
	r = extractFailReason(".mp4", true, true, tagErr, probeErr)
	if !strings.Contains(r, "Invalid data") || !strings.Contains(r, "bad box") {
		t.Errorf("mp4: %q, want both readers' complaints", r)
	}
}

func TestCaptureDate(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{" ", ""},
		{"\t\n", ""},
		{"garbage", ""},
		{"2023", "2023"},
		{"  2023-05  ", "2023-05"},
		{"2026-07-18T19:22:52-0700", "2026-07-18T19:22:52-0700"},
	}
	for _, c := range cases {
		if got := captureDate(c.in); got != c.want {
			t.Errorf("captureDate(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestSubtitleDocs covers the two things worth getting wrong: Index must
// be the track's ordinal position (the loop index), not ffprobe's own
// SubtitleStream.Index field, and Ours must follow subwrite's own
// definition of "a track this server wrote" exactly.
func TestSubtitleDocs(t *testing.T) {
	if got := subtitleDocs(nil); got != nil {
		t.Errorf("subtitleDocs(nil) = %v, want nil", got)
	}

	subs := []mediainfo.SubtitleStream{
		// ffprobe's own Index (3) deliberately does not match this
		// track's ordinal position (0) — a global stream index a real
		// file would have if audio/video streams precede the subtitle.
		{Index: 3, Codec: "mov_text", Language: "eng", Handler: subwrite.HandlerName},
		{Index: 4, Codec: "mov_text", Language: "", Handler: "SubtitleHandler"},
	}
	docs := subtitleDocs(subs)
	if len(docs) != 2 {
		t.Fatalf("len = %d, want 2", len(docs))
	}

	ours := docs[0]
	if ours["index"] != 0 {
		t.Errorf("ours track index = %v, want 0 (the ordinal, not ffprobe's Index=3)", ours["index"])
	}
	if ours["language"] != "eng" {
		t.Errorf("ours track language = %v, want eng", ours["language"])
	}
	if ours["ours"] != true {
		t.Errorf("ours track ours = %v, want true (Handler matches subwrite.HandlerName)", ours["ours"])
	}
	if ours["codec"] != "mov_text" {
		t.Errorf("ours track codec = %v, want mov_text", ours["codec"])
	}
	if _, present := ours["bitmap"]; present {
		t.Errorf("ours track bitmap = %v, want omitted for a text codec", ours["bitmap"])
	}

	foreign := docs[1]
	if foreign["index"] != 1 {
		t.Errorf("foreign track index = %v, want 1", foreign["index"])
	}
	if _, present := foreign["language"]; present {
		t.Errorf("foreign track language = %v, want omitted for empty", foreign["language"])
	}
	if _, present := foreign["ours"]; present {
		t.Errorf("foreign track ours = %v, want omitted (Handler does not match)", foreign["ours"])
	}
}

// TestSubtitleDocsBitmapCodec covers finding 3: a bitmap codec must be
// marked so a bitmap-only track stops being indistinguishable from a
// text one, and an absent codec (an unrescanned file) must not be
// mistaken for one.
func TestSubtitleDocsBitmapCodec(t *testing.T) {
	docs := subtitleDocs([]mediainfo.SubtitleStream{
		{Codec: "hdmv_pgs_subtitle"},
		{Codec: "mov_text"},
		{}, // no codec at all — an already-indexed file, pre-dating this field
	})
	if got := docs[0]["bitmap"]; got != true {
		t.Errorf("PGS track bitmap = %v, want true", got)
	}
	if _, present := docs[1]["bitmap"]; present {
		t.Errorf("mov_text track bitmap = %v, want omitted", docs[1]["bitmap"])
	}
	if _, present := docs[2]["codec"]; present {
		t.Errorf("codec-less track codec = %v, want omitted", docs[2]["codec"])
	}
	if _, present := docs[2]["bitmap"]; present {
		t.Errorf("codec-less track bitmap = %v, want omitted — unknown must not read as bitmap", docs[2]["bitmap"])
	}
}

// TestVideoSubdocIncludesSubtitles and its audio counterpart confirm the
// wiring, not just the helper — a file with no subtitle streams must not
// gain an empty "subtitles" key (has_chapters/has_subtitles' generated
// columns rely on IS NOT NULL, not on an empty-array check).
func TestVideoSubdocIncludesSubtitles(t *testing.T) {
	empty := videoSubdoc(mediainfo.Tech{})
	if _, present := empty["subtitles"]; present {
		t.Errorf("videoSubdoc with no subtitles set subtitles = %v, want absent", empty["subtitles"])
	}

	withSubs := videoSubdoc(mediainfo.Tech{
		Subtitles: []mediainfo.SubtitleStream{{Handler: subwrite.HandlerName}},
	})
	subs, ok := withSubs["subtitles"].([]map[string]any)
	if !ok || len(subs) != 1 {
		t.Fatalf("videoSubdoc subtitles = %v, want one entry", withSubs["subtitles"])
	}
}

func TestAudioSubdocIncludesSubtitles(t *testing.T) {
	withSubs := audioSubdoc(mediainfo.Tech{
		Subtitles: []mediainfo.SubtitleStream{{Handler: subwrite.HandlerName}},
	})
	subs, ok := withSubs["subtitles"].([]map[string]any)
	if !ok || len(subs) != 1 {
		t.Fatalf("audioSubdoc subtitles = %v, want one entry", withSubs["subtitles"])
	}
}

func TestVideoSubdocDetail(t *testing.T) {
	m := videoSubdoc(mediainfo.Tech{
		VideoProfile: "High 10", VideoLevel: 41, FrameRate: 29.97002997,
		VideoFormat: mediainfo.VideoFormat{PixFmt: "yuv420p10le", Range: "tv", Space: "bt709",
			Transfer: "unknown", Primaries: ""},
	})
	for k, want := range map[string]any{
		"profile": "High 10", "level": 41, "pix_fmt": "yuv420p10le", "bit_depth": 10,
		"color_range": "tv", "color_space": "bt709", "frame_rate": 29.97,
	} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	for _, k := range []string{"color_transfer", "color_primaries"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s stored though the probe had none", k)
		}
	}
	empty := videoSubdoc(mediainfo.Tech{})
	for _, k := range []string{"profile", "level", "pix_fmt", "bit_depth", "frame_rate", "color_range"} {
		if _, ok := empty[k]; ok {
			t.Errorf("empty probe stored %s", k)
		}
	}
}

// TestExtractVideoDetail runs the real extractor over synthetic clips: a
// High 10 clip and an HDR (PQ) clip store their profile, pixel format and
// transfer function, and an ordinary 8-bit clip stores yuv420p / 8.
func TestExtractVideoDetail(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	for _, tc := range []struct {
		name    string
		args    []string
		profile string
		level   int
		pixFmt  string
		depth   int
		trc     string
	}{
		{"plain.mp4", []string{"-profile:v", "high", "-pix_fmt", "yuv420p"}, "High", 0, "yuv420p", 8, ""},
		{"ten.mp4", []string{"-profile:v", "high10", "-pix_fmt", "yuv420p10le"}, "High 10", 0, "yuv420p10le", 10, ""},
		{"pq.mp4", []string{"-profile:v", "high10", "-pix_fmt", "yuv420p10le",
			"-x264-params", "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc"}, "High 10", 0, "yuv420p10le", 10, "smpte2084"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, lib := testSetup(t)
			ctx := context.Background()
			path := filepath.Join(lib.Path, tc.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=10",
				"-c:v", "libx264"}, tc.args...)
			if out, err := exec.Command("ffmpeg", append(args, path)...).CombinedOutput(); err != nil {
				t.Skipf("cannot synthesize %s with this ffmpeg: %v: %s", tc.name, err, out)
			}
			if _, err := Scan(ctx, s, lib); err != nil {
				t.Fatal(err)
			}
			if _, err := RefreshMetadata(ctx, s, lib, MetaOptions{Workers: 2}); err != nil {
				t.Fatal(err)
			}
			v := oneFile(t, s).Video
			if v == nil {
				t.Fatal("no video subdocument")
			}
			if v.Profile != tc.profile || v.PixFmt != tc.pixFmt || v.BitDepth != tc.depth || v.ColorTransfer != tc.trc {
				t.Errorf("got profile=%q pix_fmt=%q bit_depth=%d transfer=%q, want %q %q %d %q",
					v.Profile, v.PixFmt, v.BitDepth, v.ColorTransfer, tc.profile, tc.pixFmt, tc.depth, tc.trc)
			}
			if v.Level <= 0 || v.FrameRate != 10 {
				t.Errorf("level=%d frame_rate=%v, want a level and 10 fps", v.Level, v.FrameRate)
			}
		})
	}
}
