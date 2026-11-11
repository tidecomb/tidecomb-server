// Package hoverframes computes the seek offsets for a video's hover-preview
// frame set.
//
// It is deliberately a pure function of (duration, count) with no clock, no
// I/O and no ffmpeg of its own — the same shape as internal/schedule and
// search.BuildWhere, and testable without any of them. The server's own
// GET /files/{id}/preview/{n} route (internal/server/hoverpreview.go) is the
// only caller: the offset ladder lives here, server-side, precisely so that
// no client (web, Mac, iOS) ever reimplements it and risks drifting from it.
package hoverframes

// minDuration is the shortest clip that gets a hover-preview set at all.
// Below it, Offsets returns nothing and the route 404s — the client's
// hold-until-ready rule already degrades an absent frame to "keep showing
// the poster", so no client needs to know this threshold exists.
const minDuration = 2.0

// maxMargin and marginFrac bound the fixed edge margin kept clear of the
// very start and end of the clip, where a frame is least representative
// (black leader, a fade, a title card). margin = min(maxMargin,
// marginFrac*duration), so the 20s figure self-disables on a short clip
// instead of needing a separate short-video regime: at duration < 200s the
// fractional arm is already smaller, and the two arms agree exactly at
// duration == 200 (maxMargin == marginFrac*200), which is what makes the
// formula continuous rather than a step at that boundary.
//
// A prior revision paired this with a 60-second minimum spacing between
// frames, enforced by silently reducing the count on a short clip. That was
// removed 2026-09-07: its only real effect was making the frame count
// non-monotonic in duration (a 2:59 clip showed five frames, a 3:00 clip
// showed three), and it made the feature inert on exactly the short
// phone-shot clips a family library is full of. The count is now always
// exactly the library's configured N, for any duration >= minDuration.
const (
	maxMargin  = 20.0
	marginFrac = 0.10
)

// Offsets returns the count seek offsets, in seconds, for a hover-preview
// set spread across a video of the given duration.
//
// The frames land at margin, and evenly across the span between the two
// margins:
//
//	margin = min(maxMargin, marginFrac * duration)
//	span   = duration - 2*margin
//	t(i)   = margin + i*span/(count-1),   i = 0 .. count-1
//
// Offsets returns nil when duration is unknown, zero, or below minDuration,
// or when count is not positive — the caller (the /preview route) treats an
// empty result as "this file has no hover-preview set" and 404s rather than
// guessing at a smaller set.
func Offsets(duration float64, count int) []float64 {
	if duration < minDuration || count <= 0 {
		return nil
	}
	if count == 1 {
		// Not a shape the server ever configures (MinHoverPreviewFrames is
		// 2), but a pure function should not divide by zero if it is ever
		// asked for one frame: the midpoint is the least-arbitrary answer.
		return []float64{duration / 2}
	}

	margin := marginFrac * duration
	if margin > maxMargin {
		margin = maxMargin
	}
	span := duration - 2*margin

	out := make([]float64, count)
	for i := range out {
		out[i] = margin + float64(i)*span/float64(count-1)
	}
	return out
}
