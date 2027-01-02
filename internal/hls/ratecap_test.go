package hls

import (
	"slices"
	"testing"
)

func TestDownloadRateCap(t *testing.T) {
	for _, tc := range []struct {
		name          string
		opts          Options
		codec         string
		bitrate       int64
		width, height int
		want          int64 // 0 = no cap
	}{
		{name: "hevc", codec: "hevc", bitrate: 2_000_000, width: 1920, height: 1080, want: 3_000_000},
		{name: "vp9", codec: "vp9", bitrate: 2_000_000, width: 1280, height: 720, want: 3_000_000},
		{name: "av1", codec: "av1", bitrate: 2_000_000, width: 1280, height: 720, want: 3_000_000},
		{name: "older codec", codec: "mpeg2video", bitrate: 6_000_000, width: 720, height: 480, want: 6_000_000},
		{name: "unknown codec", codec: "", bitrate: 6_000_000, want: 6_000_000},
		{name: "floor", codec: "hevc", bitrate: 300_000, width: 640, height: 360, want: 1_000_000},
		{name: "floor older codec", codec: "mpeg4", bitrate: 300_000, width: 640, height: 360, want: 1_000_000},
		{name: "4K is downscaled", codec: "hevc", bitrate: 20_000_000, width: 3840, height: 2160, want: 8_000_000},
		{name: "low-bitrate 4K stays under the downscale cap", codec: "vp9", bitrate: 4_000_000, width: 3840, height: 2160, want: 6_000_000},
		{name: "1080p above 8M is not downscaled", codec: "hevc", bitrate: 10_000_000, width: 1920, height: 1080, want: 15_000_000},
		{name: "portrait keeps the cap the clients predict", codec: "hevc", bitrate: 10_000_000, width: 1080, height: 1920, want: 8_000_000},
		{name: "wider than the ceiling", codec: "hevc", bitrate: 10_000_000, width: 2560, height: 1080, want: 8_000_000},
		{name: "operator's lower ceiling", opts: Options{MaxWidth: 1280, MaxHeight: 720}, codec: "hevc", bitrate: 10_000_000, width: 1920, height: 1080, want: 8_000_000},
		{name: "unknown size", codec: "hevc", bitrate: 20_000_000, want: 30_000_000},
		{name: "unknown bitrate", codec: "hevc", width: 1920, height: 1080},
		{name: "negative bitrate", codec: "hevc", bitrate: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maxrate, bufsize, ok := tc.opts.DownloadRateCap(tc.codec, tc.bitrate, tc.width, tc.height)
			if ok != (tc.want != 0) || maxrate != tc.want || bufsize != 2*tc.want {
				t.Errorf("got maxrate %d bufsize %d ok %v, want maxrate %d", maxrate, bufsize, ok, tc.want)
			}
		})
	}
}

// The ceiling belongs to the download alone: the live fallback's arguments must
// never carry it (TC-0246).
func TestLiveArgsHaveNoRateCap(t *testing.T) {
	args := Options{Plan: Plan{Video: Encode, Audio: Encode}, Src: "in.mkv", Dir: "out"}.args(0)
	for _, a := range []string{"-maxrate", "-maxrate:v", "-bufsize", "-bufsize:v"} {
		if slices.Contains(args, a) {
			t.Errorf("live HLS args carry %s: %v", a, args)
		}
	}
}
