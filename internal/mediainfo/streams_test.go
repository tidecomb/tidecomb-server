package mediainfo

import (
	"strings"
	"testing"
)

// TestParseProbeStreams: every stream is listed in file order with its own
// per-type ordinal, and a stream ffmpeg cannot decode keeps its fourcc —
// the only thing that identifies an iPhone's spatial-audio track, whose
// codec_name is "none". The shape mirrors ffprobe's JSON for such a file.
func TestParseProbeStreams(t *testing.T) {
	out := []byte(`{"format":{"duration":"1.0"},"streams":[
	 {"index":0,"codec_type":"video","codec_name":"hevc","codec_tag_string":"hvc1","width":1920,"height":1080,
	  "tags":{"handler_name":"Core Media Video"}},
	 {"index":1,"codec_type":"audio","codec_name":"aac","codec_tag_string":"mp4a","channels":2,"channel_layout":"stereo",
	  "tags":{"handler_name":"Core Media Audio","language":"und"}},
	 {"index":2,"codec_type":"audio","codec_name":"none","codec_tag_string":"apac","channels":4,
	  "tags":{"handler_name":"Core Media Audio"}},
	 {"index":3,"codec_type":"data","codec_name":"none","codec_tag_string":"mebx",
	  "tags":{"handler_name":"Core Media Metadata"}}]}`)
	tech, err := parseProbe(out)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(tech.Streams))
	for i, s := range tech.Streams {
		got[i] = s.Line(FateCopy)
	}
	want := []string{
		"Video 1: HEVC, 1920×1080 (copy)",
		"Audio 1: AAC, stereo (copy)",
		"Audio 2: Apple spatial audio (APAC), 4 ch (copy)",
		"Data 1: unknown codec (mebx) (copy)",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %q, want %q", got, want)
	}
	if strings.Join(tech.AudioCodecs, ",") != "aac,none" {
		t.Errorf("AudioCodecs = %v", tech.AudioCodecs)
	}
}

func TestDescribe(t *testing.T) {
	cases := []struct {
		s    Stream
		want string
	}{
		{Stream{Type: "audio", Codec: "eac3", Channels: 6, Layout: "5.1(side)", Language: "eng", Title: "Commentary"},
			`E-AC-3, 5.1, eng, "Commentary"`},
		// A meaningful handler shows when there is no title; a generic one never does.
		{Stream{Type: "audio", Codec: "aac", Channels: 1, Handler: "Director's cut"}, `AAC, mono, "Director's cut"`},
		{Stream{Type: "audio", Codec: "aac", Channels: 2, Handler: "SoundHandler"}, "AAC, stereo"},
		{Stream{Type: "audio", Codec: "", Channels: 3}, "unknown codec, 3 ch"},
		{Stream{Type: "video", Codec: "mjpeg", Width: 300, Height: 300, Cover: true}, "Motion JPEG, 300×300, cover art"},
		{Stream{Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "fra"}, "PGS (bitmap), fra"},
		{Stream{Type: "audio", Codec: "none", Tag: "[0][0][0][0]"}, "unknown codec"},
		{Stream{Type: "audio", Codec: "apple_apac", Tag: "apac", Channels: 4}, "Apple spatial audio (APAC), 4 ch"}, // ffmpeg 9
	}
	for _, c := range cases {
		if got := c.s.Describe(); got != c.want {
			t.Errorf("Describe(%+v) = %q, want %q", c.s, got, c.want)
		}
	}
}

// TestDropNoteSaysWhatWasKept: the note never reads as "lost the sound" —
// it names the kept audio, or says outright that none is kept.
func TestDropNoteSaysWhatWasKept(t *testing.T) {
	apac := Stream{Type: "audio", Ordinal: 1, Codec: "none", Tag: "apac", Channels: 4}
	fates := []StreamFate{
		{Stream: Stream{Type: "video", Codec: "hevc"}, Fate: FateEncode},
		{Stream: Stream{Type: "audio", Codec: "aac", Channels: 2}, Fate: FateEncode},
		{Stream: apac, Fate: FateDropped, Why: "ffmpeg cannot decode it"},
		{Stream: Stream{Type: "data", Codec: "none", Tag: "mebx"}, Fate: FateDropped},
	}
	want := "Audio 2: Apple spatial audio (APAC), 4 ch (dropped) — ffmpeg cannot decode it. Kept Audio 1: AAC, stereo (encode)"
	if got := DropNote(fates); got != want {
		t.Errorf("DropNote = %q, want %q", got, want)
	}
	only := []StreamFate{{Stream: apac, Fate: FateDropped}}
	if got := DropNote(only); !strings.HasSuffix(got, "No audio track is kept") {
		t.Errorf("DropNote = %q, want it to say no audio is kept", got)
	}
	// A dropped data stream alone is not worth a note.
	if got := DropNote(fates[3:]); got != "" {
		t.Errorf("DropNote(data only) = %q, want empty", got)
	}
}
