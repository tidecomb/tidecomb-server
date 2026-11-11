package hls

import (
	"fmt"
	"math"
	"strings"
)

// SegmentDuration is the nominal length of one segment, in seconds.
//
// Four seconds is a compromise between two costs that pull opposite ways.
// Shorter segments start playback and land a seek sooner — which matters,
// because the fallback is verified against a deliberately bad link (a USB
// 2.0 WiFi adapter on the Linux server) where the current player is
// already reported responsive and must not regress. Longer segments cost
// proportionally less per-segment overhead: an HTTP round trip, a TS
// header, and on the encode path an encoder re-init and a forced keyframe.
// Apple's own VOD guidance is six seconds; four keeps a little more of the
// latency and gives the window below a finer grain, which is what a seek
// pays for.
//
// It is a constant rather than a setting on purpose. It is baked into
// every segment URL the player has already been handed, so changing it
// under a live session would silently reinterpret the whole timeline;
// stage 4's configuration surface is about *limits*, not about this.
const SegmentDuration = 4.0

// SegmentCount is how many segments a file of the given duration is cut
// into. The last one is short unless the duration divides exactly.
func SegmentCount(duration float64) int {
	if duration <= 0 {
		return 0
	}
	return int(math.Ceil(duration / SegmentDuration))
}

// Playlist renders the HLS media playlist for a file of the given
// duration.
//
// It is computed entirely from the duration already in the index —
// **no ffmpeg runs to produce it**. That is what lets the player have the
// full timeline, and therefore a working scrub bar, from the first
// request: it can ask for any segment immediately and the engine seeks
// there, rather than the player discovering the timeline as production
// crawls through the file. It also means fetching the playlist costs
// nothing, so a client may ask for it speculatively.
//
// The advertised segment durations are exact on the re-encode path, where
// ffmpeg is told to force a keyframe on every boundary. On the stream-copy
// path they are nominal: a copied track can only be cut at the keyframes
// the source already has, so real boundaries drift by up to a GOP. Players
// tolerate that — EXTINF steers a seek to a segment, and the media's own
// timestamps place it precisely once loaded — and the alternative would be
// probing every keyframe in the file up front, which is the whole-file
// read this design exists to avoid.
//
// ⚠️ "Up to a GOP" holds only while keyframes come at least once per
// segment on average; past that the drift has no bound, and the server
// re-encodes instead after a bounded probe. See CopyDrifts (drift.go).
//
// Segment URIs are relative ("0.ts"), so they resolve against whatever URL
// the playlist was served from and this package needs to know nothing
// about the server's routes.
func Playlist(duration float64) string {
	n := SegmentCount(duration)
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	// Version 3 is the floor for fractional EXTINF, which the last
	// segment needs; nothing here uses a tag beyond it.
	b.WriteString("#EXT-X-VERSION:3\n")
	// VOD, not EVENT or live: the file has a known end, the player may
	// seek anywhere in it immediately, and it must never poll this
	// playlist for additions.
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", int(math.Ceil(SegmentDuration))))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := 0; i < n; i++ {
		d := SegmentDuration
		if rem := duration - float64(i)*SegmentDuration; rem < d {
			d = rem
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%d.ts\n", d, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}
