package mediainfo

import "testing"

func TestIsBitmapSubtitleCodec(t *testing.T) {
	cases := []struct {
		codec string
		want  bool
	}{
		// Text codecs — the shapes finding 1's real library carries plus
		// the other common ones.
		{"mov_text", false},
		{"subrip", false},
		{"ass", false},
		{"ssa", false},
		{"webvtt", false},
		{"text", false},
		// Bitmap codecs — decode-only in ffmpeg, per the doc comment.
		{"hdmv_pgs_subtitle", true},
		{"dvd_subtitle", true},
		{"dvb_subtitle", true},
		{"xsub", true},
		// Unknown/absent must not read as bitmap — an already-indexed
		// file's CC button must keep working until it is rescanned.
		{"", false},
		{"some_future_codec_this_list_has_never_heard_of", false},
	}
	for _, c := range cases {
		if got := IsBitmapSubtitleCodec(c.codec); got != c.want {
			t.Errorf("IsBitmapSubtitleCodec(%q) = %v, want %v", c.codec, got, c.want)
		}
	}
}
