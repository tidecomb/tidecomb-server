package mediainfo

import (
	"context"
	"path/filepath"
	"strings"
)

// UndecodableAudio reports whether ffprobe named no codec ffmpeg can decode: an
// iPhone recording's spatial-audio track reports as "none" up to ffmpeg 8, and
// as "apple_apac" from 9, which names it but still has no decoder.
func UndecodableAudio(codec string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	return c == "" || c == "none" || c == "apple_apac"
}

// FirstDecodableAudio is the position among a file's audio streams
// (Tech.AudioCodecs) of the first one ffmpeg can decode, or -1.
//
// ⚠️ It is not always 0. An iPhone writes the AAC track first, but a recording
// trimmed in Apple Photos has the spatial one first, and every "-map 0:a:0"
// then fails on a file that has perfectly good sound (TC-0259).
func FirstDecodableAudio(codecs []string) int {
	for i, c := range codecs {
		if !UndecodableAudio(c) {
			return i
		}
	}
	return -1
}

// CanHideAudio reports whether path's container can hold an audio stream ffmpeg
// cannot decode. Only the MP4 family carries Apple's, so nothing else is worth
// a probe.
func CanHideAudio(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mov", ".mp4", ".m4v", ".m4a", ".m4b":
		return true
	}
	return false
}

// AudioStream is the N for "-map 0:a:N" that reads path's sound. It is 0 when
// nothing better is known, so ffmpeg is the one to say what is wrong.
func AudioStream(ctx context.Context, path string, niceLevel int) int {
	if !CanHideAudio(path) {
		return 0
	}
	tech, err := ProbeNice(ctx, path, niceLevel)
	if err != nil {
		return 0
	}
	return max(FirstDecodableAudio(tech.AudioCodecs), 0)
}
