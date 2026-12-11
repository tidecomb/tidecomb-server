package mediainfo

import "testing"

// canned ffprobe JSON (-show_format -show_streams -show_chapters) for a
// video with two chapters.
const chapterProbeJSON = `{
  "streams": [
    {"codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080},
    {"codec_type": "audio", "codec_name": "aac", "sample_rate": "48000", "channels": 2}
  ],
  "chapters": [
    {"start_time": "0.000000", "end_time": "60.500000", "tags": {"title": "Intro"}},
    {"start_time": "60.500000", "end_time": "120.000000", "tags": {"title": "Part 2"}}
  ],
  "format": {"duration": "120.000000", "bit_rate": "846188", "tags": {"title": "Movie"}}
}`

func TestParseProbeChapters(t *testing.T) {
	tech, err := parseProbe([]byte(chapterProbeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.VideoCodec != "hevc" || tech.Width != 1920 || tech.Height != 1080 {
		t.Errorf("technical fields wrong: %+v", tech)
	}
	if len(tech.Chapters) != 2 {
		t.Fatalf("got %d chapters, want 2", len(tech.Chapters))
	}
	want := []Chapter{
		{Start: 0, End: 60.5, Title: "Intro"},
		{Start: 60.5, End: 120, Title: "Part 2"},
	}
	for i, w := range want {
		if tech.Chapters[i] != w {
			t.Errorf("chapter %d = %+v, want %+v", i, tech.Chapters[i], w)
		}
	}
}

// TestParseProbeOggStreamTags is the regression test for .ogg files
// appearing permanently untagged: Ogg and Opus carry their Vorbis comments
// on the audio stream rather than the container, so ffprobe reports an
// empty "format".tags for them and the descriptive metadata was never read.
func TestParseProbeOggStreamTags(t *testing.T) {
	const oggJSON = `{
	  "streams": [
	    {"codec_type": "audio", "codec_name": "vorbis", "sample_rate": "44100", "channels": 1,
	     "tags": {"ENCODER": "Lavc62 libvorbis", "TITLE": "Autumn Leaves", "ARTIST": "Grace", "RATING": "80"}}
	  ],
	  "chapters": [],
	  "format": {"duration": "1.0"}
	}`
	tech, err := parseProbe([]byte(oggJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	for _, c := range []struct{ key, want string }{
		{"title", "Autumn Leaves"},
		{"artist", "Grace"},
		{"rating", "80"},
	} {
		if got := tech.Tags[c.key]; got != c.want {
			t.Errorf("Tags[%q] = %q, want %q", c.key, got, c.want)
		}
	}
}

// TestParseProbeContainerTagsWinOverStream pins the precedence rule. In
// Matroska a stream tag is a *track* title while the file's own title sits
// at the container level, so folding stream tags in must only fill gaps —
// otherwise an audio track named "English 5.1" would overwrite the title.
func TestParseProbeContainerTagsWinOverStream(t *testing.T) {
	const mkvJSON = `{
	  "streams": [
	    {"codec_type": "video", "codec_name": "h264", "width": 64, "height": 64,
	     "tags": {"TITLE": "Video track"}},
	    {"codec_type": "audio", "codec_name": "aac", "sample_rate": "48000", "channels": 2,
	     "tags": {"TITLE": "English 5.1", "LANGUAGE": "eng"}}
	  ],
	  "chapters": [],
	  "format": {"duration": "1.0", "tags": {"TITLE": "Real Movie Title", "ARTIST": "Grace"}}
	}`
	tech, err := parseProbe([]byte(mkvJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if got := tech.Tags["title"]; got != "Real Movie Title" {
		t.Errorf("container title must win: got %q", got)
	}
	// A key the container does not carry still comes from the stream.
	if got := tech.Tags["language"]; got != "eng" {
		t.Errorf("Tags[language] = %q, want %q", got, "eng")
	}
}

func TestParseProbeNoChapters(t *testing.T) {
	const noChapters = `{"streams": [], "chapters": [], "format": {"duration": "10.0"}}`
	tech, err := parseProbe([]byte(noChapters))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.Chapters != nil {
		t.Errorf("expected nil chapters, got %+v", tech.Chapters)
	}
}

// TestParseProbeCoverStreamAfterRealVideo is the ordinary case: a cover
// (attached_pic) stream sorted after the real video track. VideoCodec/
// Width/Height must come from the real track, and CoverStreamIndex must
// name the cover.
func TestParseProbeCoverStreamAfterRealVideo(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"index": 0, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080},
	    {"index": 1, "codec_type": "audio", "codec_name": "aac"},
	    {"index": 2, "codec_type": "video", "codec_name": "mjpeg", "width": 320, "height": 240,
	     "disposition": {"attached_pic": 1}}
	  ],
	  "format": {"duration": "10.0"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.VideoCodec != "hevc" || tech.Width != 1920 || tech.Height != 1080 {
		t.Errorf("technical fields should come from the real video stream, got %+v", tech)
	}
	if tech.CoverStreamIndex == nil || *tech.CoverStreamIndex != 2 {
		t.Errorf("CoverStreamIndex = %v, want 2", tech.CoverStreamIndex)
	}
}

// TestParseProbeCoverStreamBeforeRealVideo is the muxer-order case the fix
// exists for: a cover stream sorted *before* the real video track must not
// be mistaken for it, regardless of stream order.
func TestParseProbeCoverStreamBeforeRealVideo(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"index": 0, "codec_type": "video", "codec_name": "mjpeg", "width": 320, "height": 240,
	     "disposition": {"attached_pic": 1}},
	    {"index": 1, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080},
	    {"index": 2, "codec_type": "audio", "codec_name": "aac"}
	  ],
	  "format": {"duration": "10.0"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.VideoCodec != "hevc" || tech.Width != 1920 || tech.Height != 1080 {
		t.Errorf("technical fields should come from the real video stream even when the cover sorts first, got %+v", tech)
	}
	if tech.CoverStreamIndex == nil || *tech.CoverStreamIndex != 0 {
		t.Errorf("CoverStreamIndex = %v, want 0", tech.CoverStreamIndex)
	}
}

// TestParseProbeVideoStreamCount is the count internal/thumbembed's Apply
// uses to name the output stream it appends, rather than assuming "v:1" —
// two real video tracks plus a cover must count all three, not just the
// one TestParseProbeCoverStreamAfterRealVideo checks Width/Height against.
func TestParseProbeVideoStreamCount(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"index": 0, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080},
	    {"index": 1, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080},
	    {"index": 2, "codec_type": "audio", "codec_name": "aac"},
	    {"index": 3, "codec_type": "video", "codec_name": "mjpeg", "width": 320, "height": 240,
	     "disposition": {"attached_pic": 1}}
	  ],
	  "format": {"duration": "10.0"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.VideoStreamCount != 3 {
		t.Errorf("VideoStreamCount = %d, want 3 (two real tracks + the cover)", tech.VideoStreamCount)
	}
}

// TestParseProbeRotationFromSideData is the shape a real iPhone .mov
// takes: a "Display Matrix" side-data entry on the video stream, decoded
// by ffprobe into a friendly `rotation` field, alongside other side-data
// entries (DOVI, ambient viewing environment) that carry no `rotation`
// key at all — the loop must not stop at the first entry or pick one of
// those up as a false 0. Canned from a real device recording (rotation
// -90, coded 1920x1080), the exact fixture that exposed the thumbnail
// picker's crop bug (see internal/thumbembed).
func TestParseProbeRotationFromSideData(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"index": 0, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080,
	     "side_data_list": [
	       {"side_data_type": "DOVI configuration record"},
	       {"side_data_type": "Display Matrix", "rotation": -90},
	       {"side_data_type": "Ambient viewing environment"}
	     ]}
	  ],
	  "format": {"duration": "6.8"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.Rotation != -90 {
		t.Errorf("Rotation = %d, want -90", tech.Rotation)
	}
	// Width/Height must stay the coded dimensions — Rotation is reported
	// alongside them, never folded in, per Tech's own doc comment.
	if tech.Width != 1920 || tech.Height != 1080 {
		t.Errorf("Width/Height = %dx%d, want unrotated 1920x1080", tech.Width, tech.Height)
	}
}

// TestParseProbeRotationFromTag covers an older file that predates
// ffprobe's side-data decoding and carries the rotation as a plain stream
// tag instead.
func TestParseProbeRotationFromTag(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"index": 0, "codec_type": "video", "codec_name": "h264", "width": 640, "height": 480,
	     "tags": {"rotate": "90"}}
	  ],
	  "format": {"duration": "3.0"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.Rotation != 90 {
		t.Errorf("Rotation = %d, want 90", tech.Rotation)
	}
}

// TestParseProbeNoRotation is the ordinary, unrotated case: no side data,
// no tag, Rotation stays the zero value.
func TestParseProbeNoRotation(t *testing.T) {
	tech, err := parseProbe([]byte(chapterProbeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.Rotation != 0 {
		t.Errorf("Rotation = %d, want 0", tech.Rotation)
	}
}

// TestParseProbeAudioWithCoverArt is today's audio-cover-art behavior,
// preserved: an audio file's embedded artwork is the only video-type
// stream ffprobe reports, so VideoCodec/Width/Height fall back to it (the
// existing generateImage default-case relies on this to find the artwork
// at all), while CoverStreamIndex also correctly names it.
func TestParseProbeAudioWithCoverArt(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"index": 0, "codec_type": "audio", "codec_name": "aac"},
	    {"index": 1, "codec_type": "video", "codec_name": "mjpeg", "width": 500, "height": 500,
	     "disposition": {"attached_pic": 1}}
	  ],
	  "format": {"duration": "180.0"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.VideoCodec != "mjpeg" || tech.Width != 500 || tech.Height != 500 {
		t.Errorf("an audio file's only video-type stream (its cover) should still populate these, got %+v", tech)
	}
	if tech.CoverStreamIndex == nil || *tech.CoverStreamIndex != 1 {
		t.Errorf("CoverStreamIndex = %v, want 1", tech.CoverStreamIndex)
	}
}

func TestParseProbeNoCoverStream(t *testing.T) {
	tech, err := parseProbe([]byte(chapterProbeJSON))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	if tech.CoverStreamIndex != nil {
		t.Errorf("CoverStreamIndex = %v, want nil", tech.CoverStreamIndex)
	}
}

func TestParseProbeVideoDetail(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"codec_type": "video", "codec_name": "hevc", "profile": "Main 10", "level": 150,
	     "width": 3840, "height": 2160, "avg_frame_rate": "30000/1001",
	     "pix_fmt": "yuv420p10le", "color_range": "tv", "color_space": "bt2020nc",
	     "color_transfer": "smpte2084", "color_primaries": "bt2020"}
	  ],
	  "format": {"duration": "6.8"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoProfile != "Main 10" || tech.VideoLevel != 150 {
		t.Errorf("profile/level = %q/%d", tech.VideoProfile, tech.VideoLevel)
	}
	if tech.FrameRate < 29.96 || tech.FrameRate > 29.98 {
		t.Errorf("FrameRate = %v, want 29.97", tech.FrameRate)
	}
	if tech.VideoFormat.PixFmt != "yuv420p10le" || tech.VideoFormat.Transfer != "smpte2084" {
		t.Errorf("VideoFormat = %+v", tech.VideoFormat)
	}
}

// ffprobe says "unknown" and -99 for what a stream does not carry; neither
// may reach the record.
func TestParseProbeVideoDetailUnknown(t *testing.T) {
	const probeJSON = `{
	  "streams": [
	    {"codec_type": "video", "codec_name": "mpeg4", "profile": "unknown", "level": -99,
	     "width": 320, "height": 240, "avg_frame_rate": "0/0"}
	  ],
	  "format": {"duration": "1"}
	}`
	tech, err := parseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatal(err)
	}
	if tech.VideoProfile != "" || tech.VideoLevel != 0 || tech.FrameRate != 0 {
		t.Errorf("unknown leaked: %q %d %v", tech.VideoProfile, tech.VideoLevel, tech.FrameRate)
	}
}

func TestBitDepth(t *testing.T) {
	for pf, want := range map[string]int{
		"": 0, "unknown": 0,
		"yuv420p": 8, "yuvj420p": 8, "nv12": 8, "rgb24": 8, "gray": 8, "yuv444p": 8, "pal8": 8,
		"yuv420p9le": 9, "yuv420p10le": 10, "yuv422p10le": 10, "yuv444p12le": 12,
		"yuva420p10le": 10, "gray10le": 10, "gbrp10le": 10, "yuv420p16le": 16,
		"p010le": 10, "p210le": 10, "p012le": 12, "p016le": 16, "rgb48le": 16, "rgba64le": 16,
	} {
		if got := BitDepth(pf); got != want {
			t.Errorf("BitDepth(%q) = %d, want %d", pf, got, want)
		}
	}
}
