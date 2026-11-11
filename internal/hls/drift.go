package hls

// ProbeWindow is how much of the file, in seconds, the keyframe probe
// behind CopyDrifts reads: enough for several keyframes at x264's default
// 10 s ceiling, and a bounded read (internal/keyframes measured 0.26 s for
// a 60 s window) rather than the whole-file one playlist.go refuses.
const ProbeWindow = 30.0

// driftTolerance absorbs ffprobe's six-decimal timestamps, so a stream
// keyed exactly every SegmentDuration is not mistaken for a longer one.
const driftTolerance = 0.001

// CopyDrifts reports whether stream-copying a video whose keyframes fall at
// these times (seconds, ascending, from a bounded probe) would drift off
// the playlist's timeline without bound, so the video must be re-encoded
// with a keyframe forced on every segment boundary instead.
//
// ⚠️ **The playlist's "up to a GOP" promise only holds when keyframes come
// at least once per segment on average.** ffmpeg's HLS muxer cuts a copied
// track at the first keyframe at or after the next cumulative target
// (k × SegmentDuration), and every cut is one segment. When keyframes are
// further apart than that on average, each segment carries more media than
// the playlist says and the error grows with every segment: an 8.33 s GOP
// (x264's default keyint=250 at 30 fps) ran 43.7 s ahead after 11 segments,
// and a 4.17 s one (the same keyint at 60 fps) 0.17 s a segment. The run
// then reaches the end of the file with segment indexes still to come, and
// the next request restarts ffmpeg minutes earlier than the media already
// played: Media3 stalled on it and gave up after 30 s, on an Android client
// and on the tablet AVD. Found 2026-10-11 against video record
// d644d8c5d54fbb00711f3787 (H.264 High, MP4, 49.6 min, 8.33 s GOP); 40% of
// a 60-file sample of H.264 over 5 min had a GOP over 4 s, so this is
// x264's default, not an edge case.
//
// The mean, not the longest gap, is the test: a single long gap among
// shorter ones is caught up again at the next cut, which is the bounded
// drift the copy path always accepted. Fewer than two keyframes in the
// window means a GOP longer than the window, which drifts.
func CopyDrifts(keyframes []float64) bool {
	n := len(keyframes)
	if n < 2 {
		return true
	}
	mean := (keyframes[n-1] - keyframes[0]) / float64(n-1)
	return mean > SegmentDuration+driftTolerance
}
