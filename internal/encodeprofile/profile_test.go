package encodeprofile

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// TestCodecValid/TestParseCodecRejectsUnmapped: only the known codecs and
// the empty string are valid.
func TestCodecValid(t *testing.T) {
	for _, c := range Codecs {
		if !c.Valid() {
			t.Errorf("%q should be valid", c)
		}
	}
	if !Codec("").Valid() {
		t.Error(`"" should be valid (means default)`)
	}
	for _, bad := range []Codec{"h263", "x264", "H264", "vp9"} {
		if bad.Valid() {
			t.Errorf("%q should not be valid", bad)
		}
	}
}

func TestParseCodecRejectsUnmapped(t *testing.T) {
	for _, bad := range []string{"h263", "x264", "vp9"} {
		if c, err := ParseCodec(bad); err == nil {
			t.Errorf("ParseCodec(%q) = %q, <nil>, want an error", bad, c)
		}
	}
	if c, err := ParseCodec("h264"); err != nil || c != CodecH264 {
		t.Errorf("ParseCodec(%q) = %q, %v, want %q, nil", "h264", c, err, CodecH264)
	}
}

// TestValidateCRF pins the only bound this package still enforces on a
// raw CRF — ffmpeg's own 0-51 range, identical for both codecs (unlike the
// retired Quality enum, there is no per-codec table left to test here).
func TestValidateCRF(t *testing.T) {
	for _, ok := range []int{MinCRF, MaxCRF, 0, 23, 28, 51} {
		if err := ValidateCRF(ok); err != nil {
			t.Errorf("ValidateCRF(%d) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []int{-1, 52, -100, 1000} {
		if err := ValidateCRF(bad); err == nil {
			t.Errorf("ValidateCRF(%d) = nil, want an error", bad)
		}
	}
}

func TestAudioBitrateValid(t *testing.T) {
	for _, b := range AudioBitrates {
		if !b.Valid() {
			t.Errorf("%q should be valid", b)
		}
	}
	if !AudioBitrate("").Valid() {
		t.Error(`"" should be valid (means default)`)
	}
	// 160k joined the set in the encode UI overhaul; 144k/"192"/"0k" never
	// were and must still be rejected.
	for _, bad := range []AudioBitrate{"144k", "192", "loud", "0k"} {
		if bad.Valid() {
			t.Errorf("%q should not be valid", bad)
		}
	}
}

func TestParseAudioBitrateRejectsUnmapped(t *testing.T) {
	for _, bad := range []string{"144k", "192", "loud"} {
		if b, err := ParseAudioBitrate(bad); err == nil {
			t.Errorf("ParseAudioBitrate(%q) = %q, <nil>, want an error", bad, b)
		}
	}
	if b, err := ParseAudioBitrate("160k"); err != nil || b != AudioBitrate160 {
		t.Errorf("ParseAudioBitrate(%q) = %q, %v, want %q, nil", "160k", b, err, AudioBitrate160)
	}
}

func TestProfileValidate(t *testing.T) {
	cases := []struct {
		name string
		p    Profile
		ok   bool
	}{
		{"empty name rejected", Profile{Name: ""}, false},
		{"whitespace-only name rejected", Profile{Name: "   "}, false},
		{"valid minimal profile", Profile{Name: "Archive"}, true},
		{"valid fully specified", Profile{Name: "Archive", Codec: CodecH264, CRF: 22, AudioBitrate: AudioBitrate256}, true},
		{"crf 0 is a real, valid request", Profile{Name: "Archive", CRF: 0}, true},
		{"unknown codec rejected", Profile{Name: "Archive", Codec: "vp9"}, false},
		{"crf below range rejected", Profile{Name: "Archive", CRF: -1}, false},
		{"crf above range rejected", Profile{Name: "Archive", CRF: 52}, false},
		{"unknown audio bitrate rejected", Profile{Name: "Archive", AudioBitrate: "999k"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.p.Validate()
			if c.ok && err != nil {
				t.Errorf("Validate() = %v, want nil", err)
			}
			if !c.ok && err == nil {
				t.Errorf("Validate() = nil, want an error")
			}
		})
	}
}

// TestArgsEmitsTheMappedValue proves that what reaches ffmpeg is exactly
// the CRF a caller supplied, never resolved through any enum, and that the
// fixed choices (tag, pix_fmt, fps mode) are all present and track the
// chosen codec.
func TestArgsEmitsTheMappedValue(t *testing.T) {
	for _, codec := range append([]Codec{""}, Codecs...) {
		for _, crf := range []int{0, 23, 28, 51} {
			for _, b := range append([]AudioBitrate{""}, AudioBitrates...) {
				p := Profile{Name: "x", Codec: codec, CRF: crf, AudioBitrate: b}
				got := p.Args()
				want := []string{
					"-c:v", codec.encoderName(),
					"-preset", "medium",
					"-crf", strconv.Itoa(crf),
					"-pix_fmt", "yuv420p",
				}
				if codec.OrDefault() == CodecH265 {
					want = append(want, "-tag:v", "hvc1")
				}
				want = append(want,
					"-fps_mode", "cfr",
					"-c:a", "aac", "-b:a", string(b.OrDefault()),
				)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("Profile{Codec:%q, CRF:%d, AudioBitrate:%q}.Args() = %v, want %v",
						codec, crf, b, got, want)
				}
			}
		}
	}
}

// TestArgsMatchesCodec is a banned-args assertion in the shape
// internal/hls/hls_test.go and internal/videocut use, proving each codec
// choice really produces its own recipe rather than a copy-paste that
// happens to look right today: the default (h265) profile must never
// mention libx264 or its "veryfast" HLS-fallback preset, and an explicit
// h264 profile must never carry HEVC's hvc1 tag or claim libx265.
func TestArgsMatchesCodec(t *testing.T) {
	h265 := strings.Join(Profile{Name: "x", CRF: 28}.Args(), " ")
	for _, banned := range []string{"libx264", "veryfast", "hev1", "-vf"} {
		if strings.Contains(h265, banned) {
			t.Errorf("default (h265) Args() contains banned token %q: %v", banned, h265)
		}
	}
	h264 := strings.Join(Profile{Name: "x", Codec: CodecH264, CRF: 23}.Args(), " ")
	for _, banned := range []string{"libx265", "hvc1", "hev1", "veryfast", "-vf"} {
		if strings.Contains(h264, banned) {
			t.Errorf("h264 Args() contains banned token %q: %v", banned, h264)
		}
	}
	if !strings.Contains(h264, "libx264") {
		t.Errorf("h264 Args() does not actually select libx264: %v", h264)
	}
}

// TestCodecFromFFprobeName pins the two mappings internal/smartcut depends
// on to match a source file's own codec, and that anything else this
// package cannot re-encode with (vp9, av1, ...) is reported unmapped
// rather than silently coerced to a default.
func TestCodecFromFFprobeName(t *testing.T) {
	if c, ok := CodecFromFFprobeName("h264"); !ok || c != CodecH264 {
		t.Errorf("h264 = %q, %v, want CodecH264, true", c, ok)
	}
	if c, ok := CodecFromFFprobeName("hevc"); !ok || c != CodecH265 {
		t.Errorf("hevc = %q, %v, want CodecH265, true", c, ok)
	}
	for _, unmapped := range []string{"vp9", "av1", "mpeg4", ""} {
		if c, ok := CodecFromFFprobeName(unmapped); ok {
			t.Errorf("%q = %q, true, want ok=false", unmapped, c)
		}
	}
}

// TestArgsMatchesProfileArgs pins Args(codec, crf, audio) as exactly the
// function Profile.Args() now delegates to, so the refactor that exposed
// it to internal/smartcut cannot silently drift the two apart.
func TestArgsMatchesProfileArgs(t *testing.T) {
	p := Profile{Name: "x", Codec: CodecH264, CRF: 18, AudioBitrate: AudioBitrate128}
	got := strings.Join(Args(p.Codec, p.CRF, p.AudioBitrate), " ")
	want := strings.Join(p.Args(), " ")
	if got != want {
		t.Errorf("Args() = %q, want %q (Profile.Args())", got, want)
	}
}
