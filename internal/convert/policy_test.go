package convert

import (
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
)

// TestPlanFor is the measured codec matrix, asserted as a table. Every row
// was verified against ffmpeg 8.0.1 by muxing the codec into an AVI and
// attempting `-c copy` into MP4 — see the package doc and
// TC-0008.
func TestPlanFor(t *testing.T) {
	cases := []struct {
		name         string
		video, audio string
		wantVideo    Action
		wantAudio    Action
		wantRefuse   bool
		lossless     bool
	}{
		// The two cases that matter most, and both copy: DivX/Xvid is
		// MPEG-4 Part 2, which is MP4-native, and MJPEG is the digital
		// camera case.
		{"divx/xvid + mp3", "mpeg4", "mp3", Copy, Copy, false, true},
		{"camera mjpeg + pcm", "mjpeg", "pcm_s16le", Copy, Copy, false, true},
		{"h264 + aac", "h264", "aac", Copy, Copy, false, true},
		{"h264 + ac3", "h264", "ac3", Copy, Copy, false, true},

		// The common camera pairing: video copies, audio cannot be muxed
		// into MP4 at all and must be re-encoded.
		{"camera mjpeg + adpcm", "mjpeg", "adpcm_ms", Copy, Encode, false, false},
		{"mjpeg + ima adpcm", "mjpeg", "adpcm_ima_wav", Copy, Encode, false, false},
		{"mpeg4 + pcm_u8", "mpeg4", "pcm_u8", Copy, Encode, false, false},
		{"mpeg4 + wmav2", "mpeg4", "wmav2", Copy, Encode, false, false},

		// Video that MP4 cannot carry is refused, never re-encoded.
		{"divx 3", "msmpeg4v3", "mp3", "", "", true, false},
		{"ms-mpeg4 v2", "msmpeg4v2", "mp3", "", "", true, false},
		{"cinepak", "cinepak", "pcm_s16le", "", "", true, false},
		{"dv camcorder", "dvvideo", "pcm_s16le", "", "", true, false},
		{"huffyuv", "huffyuv", "mp3", "", "", true, false},
		{"uncompressed", "rawvideo", "pcm_s16le", "", "", true, false},
		{"wmv2", "wmv2", "wmav2", "", "", true, false},
		{"unknown codec", "somethingelse", "mp3", "", "", true, false},

		// A refusal is decided by video alone: unconvertible audio does
		// not rescue it, and unconvertible video is refused even when the
		// audio would have copied fine.
		{"bad video, bad audio", "cinepak", "adpcm_ms", "", "", true, false},

		// Streams that are simply absent.
		{"no audio track", "mjpeg", "", Copy, Drop, false, true},
		{"audio only", "", "mp3", Drop, Copy, false, true},

		// Codecs MP4 accepts that never occur in an AVI, but keep the
		// policy reusable for other sources.
		{"hevc", "hevc", "aac", Copy, Copy, false, true},
		{"av1", "av1", "opus", Copy, Copy, false, true},
		{"vp9", "vp9", "flac", Copy, Copy, false, true},

		// Case and whitespace are not the caller's problem.
		{"case insensitive", "MJPEG", "  MP3 ", Copy, Copy, false, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := PlanFor(c.video, c.audio)
			if c.wantRefuse {
				if p.OK() {
					t.Fatalf("want refusal, got %+v", p)
				}
				if p.Lossless() {
					t.Error("a refused plan must not report as lossless")
				}
				return
			}
			if !p.OK() {
				t.Fatalf("unexpected refusal: %s", p.Refusal)
			}
			if p.Video != c.wantVideo {
				t.Errorf("video = %q, want %q", p.Video, c.wantVideo)
			}
			if p.Audio != c.wantAudio {
				t.Errorf("audio = %q, want %q", p.Audio, c.wantAudio)
			}
			if p.Lossless() != c.lossless {
				t.Errorf("Lossless() = %v, want %v", p.Lossless(), c.lossless)
			}
		})
	}
}

// TestPlanForNeverEncodesVideo is the policy's central guarantee, asserted
// directly rather than inferred from the table: no input produces a plan
// that re-encodes the picture. A file is either copied or refused.
func TestPlanForNeverEncodesVideo(t *testing.T) {
	for _, v := range []string{
		"h264", "hevc", "mpeg4", "mjpeg", "msmpeg4v3", "cinepak", "dvvideo",
		"huffyuv", "rawvideo", "wmv2", "flv1", "indeo5", "", "nonsense",
	} {
		for _, a := range []string{"mp3", "adpcm_ms", "pcm_s16le", ""} {
			if p := PlanFor(v, a); p.Video == Encode {
				t.Errorf("PlanFor(%q, %q) re-encodes video; the policy forbids it", v, a)
			}
		}
	}
}

// TestRefusalNamesTheCodec keeps the refusal actionable: the operator has to
// be able to tell *why* a file was skipped.
func TestRefusalNamesTheCodec(t *testing.T) {
	p := PlanFor("msmpeg4v3", "mp3")
	if p.OK() {
		t.Fatal("want a refusal")
	}
	if !strings.Contains(p.Refusal, "DivX 3") {
		t.Errorf("refusal should name the codec in recognisable terms, got %q", p.Refusal)
	}
}

func TestArgs(t *testing.T) {
	joined := func(p Plan, q Quality) string { return strings.Join(p.Args(q), " ") }

	copyBoth := PlanFor("mjpeg", "pcm_s16le")
	got := joined(copyBoth, QualityMedium)
	for _, want := range []string{"-c:v copy", "-c:a copy"} {
		if !strings.Contains(got, want) {
			t.Errorf("copy plan args missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "-b:a") {
		t.Errorf("a copy plan must not set an audio bitrate: %s", got)
	}

	reencode := PlanFor("mjpeg", "adpcm_ms")
	got = joined(reencode, QualityHigh)
	for _, want := range []string{"-c:v copy", "-c:a aac", "-b:a 256k"} {
		if !strings.Contains(got, want) {
			t.Errorf("re-encode plan args missing %q: %s", want, got)
		}
	}
	// Source sample rate and channel layout must be left alone so an 8 kHz
	// mono camera track is not upsampled into something bigger and no better.
	for _, unwanted := range []string{"-ar", "-ac"} {
		if strings.Contains(got, unwanted+" ") {
			t.Errorf("args must not force %s: %s", unwanted, got)
		}
	}
}

// TestArgsMapsExplicitStreamsNotBlanketZero is the fix for a real ffmpeg
// failure: a blanket "-map 0" tries to remux every stream a source has,
// and a real iPhone .mov commonly carries Apple-only companion streams
// (spatial audio, opaque metadata tracks) ffprobe reports as codec
// "none" that ffmpeg's MP4 muxer refuses outright, aborting the whole
// remux. Mapping only the first video and first audio stream sidesteps
// that without needing to detect or name the offending streams. See
// internal/scan/movconvert_test.go for the real-ffmpeg reproduction
// against a fixture that actually carries such a stream.
func TestArgsMapsExplicitStreamsNotBlanketZero(t *testing.T) {
	got := strings.Join(PlanFor("h264", "aac").Args(QualityMedium), " ")
	if strings.Contains(got, "-map 0 ") || strings.HasSuffix(got, "-map 0") {
		t.Errorf("args still contain a blanket \"-map 0\": %s", got)
	}
	for _, want := range []string{"-map 0:v:0?", "-map 0:a:0?", "-map_metadata 0"} {
		if !strings.Contains(got, want) {
			t.Errorf("args missing %q: %s", want, got)
		}
	}
}

func TestQuality(t *testing.T) {
	for _, c := range []struct{ in, wantBitrate string }{
		{"low", "128k"}, {"medium", "192k"}, {"high", "256k"},
		{"", "192k"}, // empty resolves to the default
	} {
		if got := Quality(c.in).Bitrate(); got != c.wantBitrate {
			t.Errorf("Quality(%q).Bitrate() = %s, want %s", c.in, got, c.wantBitrate)
		}
	}
	// A hand-edited database row must not be able to break a conversion.
	if got := Quality("bogus").Bitrate(); got != "192k" {
		t.Errorf("unknown quality should fall back to the default, got %s", got)
	}
	if _, err := ParseQuality("bogus"); err == nil {
		t.Error("ParseQuality should reject an unknown preset")
	}
	if _, err := ParseQuality(""); err != nil {
		t.Errorf("empty quality is valid (means default), got %v", err)
	}
}

// TestPlanLossless is PlanFor's table, minus the "camera mjpeg + adpcm"
// class of case: audio that PlanFor would re-encode must be refused
// instead, never silently transcoded.
func TestPlanLossless(t *testing.T) {
	cases := []struct {
		name         string
		video, audio string
		wantVideo    Action
		wantAudio    Action
		wantRefuse   bool
	}{
		{"hevc + aac — the common real case", "hevc", "aac", Copy, Copy, false},
		{"h264 + aac", "h264", "aac", Copy, Copy, false},
		{"h264 + ac3", "h264", "ac3", Copy, Copy, false},
		// PlanFor would re-encode these; PlanLossless must refuse instead.
		{"mp4-illegal audio refuses, not encodes", "hevc", "adpcm_ms", "", "", true},
		{"pcm_u8 refuses, not encodes", "h264", "pcm_u8", "", "", true},
		// Video MP4 cannot carry is refused exactly as PlanFor refuses it.
		{"legacy video still refuses", "cinepak", "aac", "", "", true},
		{"no audio track", "hevc", "", Copy, Drop, false},
		{"case insensitive", "HEVC", "  AAC ", Copy, Copy, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := PlanLossless(c.video, c.audio)
			if c.wantRefuse {
				if p.OK() {
					t.Fatalf("want refusal, got %+v", p)
				}
				return
			}
			if !p.OK() {
				t.Fatalf("unexpected refusal: %s", p.Refusal)
			}
			if p.Video != c.wantVideo || p.Audio != c.wantAudio {
				t.Errorf("got {Video:%s Audio:%s}, want {Video:%s Audio:%s}", p.Video, p.Audio, c.wantVideo, c.wantAudio)
			}
			if !p.Lossless() {
				t.Error("every non-refused PlanLossless plan must be lossless — that is the entire point of this policy")
			}
		})
	}
}

// TestPlanLosslessNeverEncodesAudio mirrors TestPlanForNeverEncodesVideo's
// discipline for the one thing PlanLossless adds on top of PlanFor.
func TestPlanLosslessNeverEncodesAudio(t *testing.T) {
	for _, v := range []string{"hevc", "h264", "mpeg4", ""} {
		for _, a := range []string{"aac", "ac3", "adpcm_ms", "pcm_u8", "wmav2", "mp3", ""} {
			if p := PlanLossless(v, a); p.Audio == Encode {
				t.Errorf("PlanLossless(%q, %q) re-encodes audio; this policy forbids it", v, a)
			}
		}
	}
}

func TestPlanForAudio(t *testing.T) {
	cases := []struct {
		name      string
		codec     string
		wantAudio Action
		refuse    bool
	}{
		// Already native to .m4a: a stream copy, bit-identical and instant.
		{"aac copies", "aac", Copy, false},
		{"alac copies", "alac", Copy, false},
		{"case and space tolerated", "  AAC ", Copy, false},
		// The legacy sources the action exists for. None has an MP4-native
		// form, so each is re-encoded rather than refused.
		{"wav pcm re-encodes", "pcm_s16le", Encode, false},
		{"wma re-encodes", "wmav2", Encode, false},
		{"adpcm re-encodes", "adpcm_ima_wav", Encode, false},
		// Copyable beside a video, but not worth keeping in an audio-only
		// .m4a — this is where PlanForAudio deliberately differs from PlanFor.
		{"mp3 re-encodes", "mp3", Encode, false},
		{"flac re-encodes", "flac", Encode, false},
		{"no audio stream refuses", "", Drop, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := PlanForAudio(c.codec)
			if c.refuse {
				if p.OK() {
					t.Fatalf("expected a refusal, got %+v", p)
				}
				return
			}
			if !p.OK() {
				t.Fatalf("unexpected refusal: %s", p.Refusal)
			}
			if p.Audio != c.wantAudio {
				t.Errorf("audio = %s, want %s", p.Audio, c.wantAudio)
			}
			// An audio-only conversion never carries a picture, so cover art
			// does not survive and the plan says so.
			if p.Video != Drop {
				t.Errorf("video = %s, want %s", p.Video, Drop)
			}
			if got := p.Lossless(); got != (c.wantAudio == Copy) {
				t.Errorf("Lossless() = %v for a %s plan", got, c.wantAudio)
			}
		})
	}
}

// TestPlanForAudioDiffersFromPlanFor pins the one divergence that matters:
// PCM is MP4-legal, so reusing PlanFor for a .wav would stream-copy it into
// an .m4a that is no smaller than the .wav and that many players refuse.
func TestPlanForAudioDiffersFromPlanFor(t *testing.T) {
	if got := PlanFor("", "pcm_s16le").Audio; got != Copy {
		t.Fatalf("PlanFor should still copy MP4-legal PCM beside video, got %s", got)
	}
	if got := PlanForAudio("pcm_s16le").Audio; got != Encode {
		t.Fatalf("PlanForAudio must re-encode PCM, got %s", got)
	}
}

// TestWithSubtitlesKeepsText is finding 5's four-track case, pinned as a
// pure-Go test: every text codec MKV/AVI/mov can realistically carry
// survives, in order.
func TestWithSubtitlesKeepsText(t *testing.T) {
	p := PlanFor("h264", "aac").WithSubtitles([]string{"subrip", "ass", "mov_text"})
	if len(p.Subtitles) != 3 {
		t.Fatalf("Subtitles = %+v, want 3 entries", p.Subtitles)
	}
	for i, want := range []string{"subrip", "ass", "mov_text"} {
		if p.Subtitles[i].Codec != want || !p.Subtitles[i].Keep {
			t.Errorf("track %d = %+v, want {%s true}", i, p.Subtitles[i], want)
		}
	}
	if got := p.DroppedSubtitles(); len(got) != 0 {
		t.Errorf("DroppedSubtitles() = %v, want none", got)
	}
	// The ASS track is kept, so the only note is about its styling.
	if note := p.SubtitleNote(); strings.Contains(note, "dropping") || !strings.Contains(note, "ASS/SSA") {
		t.Errorf("SubtitleNote() = %q, want the styling warning and no drop", note)
	}
}

// TestWithSubtitlesDropsBitmap is the other half of finding 5: a bitmap
// codec has no text encoder, so WithSubtitles marks it for exclusion and
// SubtitleNote names it — the "explicit and named in the plan output"
// requirement, covered here rather than with a muxed fixture for the same
// reason stage 1's close-out gives: there is no local encoder path from
// text to a bitmap subtitle format, so a real PGS/VobSub fixture cannot be
// synthesized on this machine either.
func TestWithSubtitlesDropsBitmap(t *testing.T) {
	p := PlanFor("h264", "aac").WithSubtitles([]string{"subrip", "hdmv_pgs_subtitle", "dvd_subtitle"})
	want := []SubtitleTrack{
		{Codec: "subrip", Keep: true},
		{Codec: "hdmv_pgs_subtitle", Keep: false},
		{Codec: "dvd_subtitle", Keep: false},
	}
	for i, w := range want {
		if p.Subtitles[i] != w {
			t.Errorf("track %d = %+v, want %+v", i, p.Subtitles[i], w)
		}
	}
	dropped := p.DroppedSubtitles()
	if len(dropped) != 2 || dropped[0] != "hdmv_pgs_subtitle" || dropped[1] != "dvd_subtitle" {
		t.Errorf("DroppedSubtitles() = %v, want [hdmv_pgs_subtitle dvd_subtitle]", dropped)
	}
	note := p.SubtitleNote()
	if !strings.Contains(note, "hdmv_pgs_subtitle") || !strings.Contains(note, "dvd_subtitle") {
		t.Errorf("SubtitleNote() should name both dropped codecs, got %q", note)
	}
	if strings.Contains(note, "subrip") {
		t.Errorf("SubtitleNote() should not mention a track that survives: %q", note)
	}
}

// TestWithSubtitlesNoOpOnRefusal keeps a refused plan's Refusal the only
// thing worth reading: describing a phantom subtitle drop beside a video
// refusal would only be confusing.
func TestWithSubtitlesNoOpOnRefusal(t *testing.T) {
	p := PlanFor("cinepak", "mp3").WithSubtitles([]string{"hdmv_pgs_subtitle"})
	if p.OK() {
		t.Fatal("want a refusal")
	}
	if len(p.Subtitles) != 0 {
		t.Errorf("Subtitles = %+v, want untouched on a refused plan", p.Subtitles)
	}
	if note := p.SubtitleNote(); note != "" {
		t.Errorf("SubtitleNote() = %q, want empty on a refused plan", note)
	}
}

// TestArgsMapsSubtitles is finding 5 at the ffmpeg-argument level, verified
// by hand against a real ffmpeg (subrip in an MKV -> mov_text in the MP4,
// and a negative map excluding one ordinal while keeping another) before
// this test was written.
func TestArgsMapsSubtitles(t *testing.T) {
	// No subtitle streams at all: the old behaviour, byte for byte — no
	// "-map 0:s?" and no "-c:s" of any kind.
	if got := strings.Join(PlanFor("h264", "aac").Args(QualityMedium), " "); strings.Contains(got, "0:s") || strings.Contains(got, "-c:s") {
		t.Errorf("a plan with no subtitle streams must not mention them: %s", got)
	}

	// All text: mapped and transcoded to mov_text, no exclusions.
	allText := PlanFor("h264", "aac").WithSubtitles([]string{"subrip", "ass"})
	got := strings.Join(allText.Args(QualityMedium), " ")
	for _, want := range []string{"-map 0:s?", "-c:s mov_text"} {
		if !strings.Contains(got, want) {
			t.Errorf("all-text args missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "-map -0:s") {
		t.Errorf("nothing should be excluded when every subtitle track is text: %s", got)
	}

	// All bitmap: every ordinal excluded, and no "-c:s" since nothing
	// survives to need one.
	allBitmap := PlanFor("h264", "aac").WithSubtitles([]string{"hdmv_pgs_subtitle"})
	got = strings.Join(allBitmap.Args(QualityMedium), " ")
	if !strings.Contains(got, "-map 0:s? -map -0:s:0?") {
		t.Errorf("all-bitmap args should map then exclude ordinal 0: %s", got)
	}
	if strings.Contains(got, "-c:s") {
		t.Errorf("no text track survives, so -c:s should be absent: %s", got)
	}

	// Mixed, in finding 2's four-track spirit: the bitmap ordinal (1) is
	// excluded by its own index; the two text ordinals (0, 2) are not.
	mixed := PlanFor("h264", "aac").WithSubtitles([]string{"subrip", "dvd_subtitle", "ass"})
	got = strings.Join(mixed.Args(QualityMedium), " ")
	if !strings.Contains(got, "-map -0:s:1?") {
		t.Errorf("mixed args should exclude only ordinal 1: %s", got)
	}
	if strings.Contains(got, "-map -0:s:0") || strings.Contains(got, "-map -0:s:2") {
		t.Errorf("mixed args must not exclude a surviving text ordinal: %s", got)
	}
	if !strings.Contains(got, "-c:s mov_text") {
		t.Errorf("mixed args missing -c:s mov_text for the surviving text tracks: %s", got)
	}
}

func TestPlanForAudioArgs(t *testing.T) {
	got := strings.Join(PlanForAudio("pcm_s16le").Args(Quality("low")), " ")
	for _, want := range []string{"-vn", "-c:a aac", "-b:a 128k"} {
		if !strings.Contains(got, want) {
			t.Errorf("audio args missing %q: %s", want, got)
		}
	}
	if got := strings.Join(PlanForAudio("aac").Args(Quality("")), " "); !strings.Contains(got, "-c:a copy") {
		t.Errorf("aac should stream-copy: %s", got)
	}
}

func TestLosslessSource(t *testing.T) {
	for path, want := range map[string]bool{
		"a.mov": true, "a.MOV": true, "a.mkv": true, "a.MKV": true,
		"a.mp4": false, "a.avi": false, "a.wmv": false, "a.flv": false, "a.webm": false,
	} {
		if got := LosslessSource(path); got != want {
			t.Errorf("LosslessSource(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestPlanLosslessPointsAtEncode: every refusal names the action that can
// actually handle the file.
func TestPlanLosslessPointsAtEncode(t *testing.T) {
	for _, c := range [][2]string{{"vp8", "opus"}, {"h264", "vorbis"}, {"wmv3", "wmav2"}} {
		if p := PlanLossless(c[0], c[1]); p.OK() || !strings.HasSuffix(p.Refusal, "use Encode… instead") {
			t.Errorf("PlanLossless(%q, %q).Refusal = %q, want a refusal pointing at Encode…", c[0], c[1], p.Refusal)
		}
	}
}

func TestPlanNotes(t *testing.T) {
	streams := []mediainfo.Stream{
		{Type: "video", Codec: "h264"},
		{Type: "audio", Ordinal: 0, Codec: "ac3", Channels: 6, Layout: "5.1(side)"},
		{Type: "audio", Ordinal: 1, Codec: "aac", Channels: 2, Language: "fra"},
		{Type: "audio", Ordinal: 2, Codec: "none", Tag: "apac", Channels: 4},
		{Type: "audio", Ordinal: 3, Codec: "pcm_u8", Channels: 1},
		{Type: "data", Ordinal: 0, Codec: "none", Tag: "mebx"},
	}
	p := PlanLossless("h264", "ac3").WithAudioStreams([]string{"ac3", "aac", "none", "pcm_u8"})
	got := p.Notes(streams, "ac3")
	for _, want := range []string{
		"Audio 3: Apple spatial audio (APAC), 4 ch (dropped) — ffmpeg cannot decode it",
		"Audio 4: PCM (8-bit), mono (dropped) — an MP4 cannot carry pcm_u8 audio",
		"Kept Audio 1: AC-3, 5.1 (copy); Audio 2: AAC, stereo, fra (copy)",
		"AC-3 audio is copied as-is",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Notes = %q, want it to contain %q", got, want)
		}
	}
	if strings.Contains(got, "Data") {
		t.Errorf("Notes = %q: a data stream is never named in the short note", got)
	}
	two := []mediainfo.Stream{{Type: "audio", Codec: "aac"}, {Type: "audio", Ordinal: 1, Codec: "aac"}}
	if n := PlanLossless("h264", "aac").WithAudioStreams([]string{"aac", "aac"}).Notes(two, "aac"); n != "" {
		t.Errorf("two AAC tracks: Notes = %q, want none — both are carried", n)
	}
}

// TestFatesListEveryStream: the log's one-line-per-stream list covers
// every stream, data included, with copy/encode/dropped.
func TestFatesListEveryStream(t *testing.T) {
	streams := []mediainfo.Stream{
		{Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
		{Type: "audio", Codec: "aac", Channels: 2},
		{Type: "audio", Ordinal: 1, Codec: "none", Tag: "apac", Channels: 4},
		{Type: "subtitle", Codec: "subrip", Language: "eng"},
		{Type: "data", Codec: "none", Tag: "mebx"},
	}
	p := PlanLossless("hevc", "aac").
		WithAudioStreams([]string{"aac", "none"}).
		WithSubtitles([]string{"subrip"})
	got := mediainfo.Lines(p.Fates(streams))
	want := []string{
		"Video 1: HEVC, 1920×1080 (copy)",
		"Audio 1: AAC, stereo (copy)",
		"Audio 2: Apple spatial audio (APAC), 4 ch (dropped)",
		"Subtitle 1: SRT, eng (encode)",
		"Data 1: unknown codec (mebx) (dropped)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestWithAudioStreamsCarriesEveryTrack: every audio track MP4 can hold is
// mapped with its own per-output codec; a lossless plan drops (never
// re-encodes) one MP4 cannot hold, while PlanFor re-encodes it.
func TestWithAudioStreamsCarriesEveryTrack(t *testing.T) {
	join := func(p Plan) string { return strings.Join(p.Args(QualityMedium), " ") }

	lossless := PlanLossless("h264", "aac").WithAudioStreams([]string{"aac", "pcm_u8", "ac3", "none"})
	got := join(lossless)
	for _, want := range []string{"-map 0:a?", "-map -0:a:1?", "-map -0:a:3?", "-c:a:0 copy", "-c:a:1 copy"} {
		if !strings.Contains(got, want) {
			t.Errorf("lossless args %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "-c:a:2") || strings.Contains(got, "aac -b:a") {
		t.Errorf("lossless args %q address a third output track or re-encode", got)
	}
	if !lossless.Lossless() {
		t.Error("a lossless plan with dropped extras must still be Lossless")
	}

	reenc := PlanFor("h264", "aac").WithAudioStreams([]string{"aac", "pcm_u8"})
	got = join(reenc)
	if !strings.Contains(got, "-c:a:1 aac -b:a:1") || strings.Contains(got, "-map -0:a:1?") {
		t.Errorf("PlanFor args %q should re-encode the pcm_u8 track, not drop it", got)
	}
	if reenc.Lossless() {
		t.Error("re-encoding an extra track is not lossless")
	}
}

// TestArgsTagsCopiedHEVC: HEVC copied from a container with no fourcc
// (Matroska) must be tagged hvc1, or AVFoundation will not play it.
func TestArgsTagsCopiedHEVC(t *testing.T) {
	has := func(args []string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-tag:v" && args[i+1] == "hvc1" {
				return true
			}
		}
		return false
	}
	if !has(PlanLossless("hevc", "aac").Args(QualityMedium)) {
		t.Error("copied hevc is not tagged hvc1")
	}
	if has(PlanLossless("h264", "aac").Args(QualityMedium)) {
		t.Error("h264 must not be tagged hvc1")
	}
}

// An ASS/SSA track survives only as plain mov_text, so both the dashboard's
// note and the CLI's say its styling is lost. Other text tracks say nothing.
func TestStyledSubtitlesAreNamed(t *testing.T) {
	for _, codec := range []string{"ass", "ssa"} {
		p := PlanLossless("h264", "aac").WithSubtitles([]string{codec, "subrip"})
		for name, note := range map[string]string{"Notes": p.Notes(nil, "aac"), "SubtitleNote": p.SubtitleNote()} {
			if !strings.Contains(note, "1 ASS/SSA subtitle track(s) become plain text") {
				t.Errorf("%s for %s = %q, want the styling warning", name, codec, note)
			}
		}
	}
	p := PlanLossless("h264", "aac").WithSubtitles([]string{"subrip"})
	if note := p.Notes(nil, "aac") + p.SubtitleNote(); note != "" {
		t.Errorf("subrip note = %q, want none", note)
	}
}

// TestSpatialAudioIsDroppedUnderEitherName: ffprobe calls an iPhone's
// spatial-audio track "none" up to ffmpeg 8 and "apple_apac" from 9. Taken
// for decodable, it fails the whole encode ("no decoder found").
func TestSpatialAudioIsDroppedUnderEitherName(t *testing.T) {
	for _, codec := range []string{"none", "apple_apac"} {
		streams := []mediainfo.Stream{
			{Type: "video", Codec: "hevc"},
			{Type: "audio", Codec: "aac", Channels: 2},
			{Type: "audio", Ordinal: 1, Codec: codec, Tag: "apac", Channels: 4},
		}
		want := "Audio 2: Apple spatial audio (APAC), 4 ch (dropped)"
		fates := EncodeFates(streams)
		if fates[1].Fate != mediainfo.FateEncode || fates[2].Fate != mediainfo.FateDropped {
			t.Errorf("%s: EncodeFates = %v", codec, mediainfo.Lines(fates))
		}
		if note := mediainfo.DropNote(fates); !strings.HasPrefix(note, want) {
			t.Errorf("%s: encode note = %q", codec, note)
		}
		plan := PlanLossless("hevc", "aac").WithAudioStreams([]string{"aac", codec})
		if got := mediainfo.Lines(plan.Fates(streams)); got[2] != want {
			t.Errorf("%s: a lossless convert gives %q", codec, got[2])
		}
	}
}
