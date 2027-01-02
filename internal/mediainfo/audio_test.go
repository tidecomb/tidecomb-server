package mediainfo

import "testing"

func TestFirstDecodableAudio(t *testing.T) {
	for _, tc := range []struct {
		name   string
		codecs []string
		want   int
	}{
		{"no audio", nil, -1},
		{"ordinary", []string{"aac"}, 0},
		{"iPhone, straight from the camera", []string{"aac", "apple_apac"}, 0},
		{"iPhone, trimmed in Photos", []string{"apple_apac", "aac"}, 1},
		{"the same, ffmpeg 8", []string{"none", "aac"}, 1},
		{"no name at all", []string{"", "aac"}, 1},
		{"spatial only", []string{"apple_apac"}, -1},
	} {
		if got := FirstDecodableAudio(tc.codecs); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}
