// Package audiocut trims an audio file losslessly: a stream copy of the part
// between two marks, with tags, cover art and rating carried over.
//
// It is the audio sibling of internal/videocut (TC-0249) and shares its Range,
// its validation and its remux plumbing. What differs is what an audio file does
// not need: every packet decodes on its own, so there is no keyframe to find, no
// 422 for an unaligned start and no smart cut.
//
// # How precise a cut is
//
// A stream copy can only begin and end on a whole codec frame, so the cut is
// frame-granular, but not as coarsely as the first reading suggests (measured
// with ffmpeg 9.1 on synthetic AAC, TC-0249 stage 1):
//
//   - The start is sample-exact. ffmpeg seeks to the frame holding the start and
//     the MP4 edit list hides the samples before it.
//   - The end is the end of the frame holding it, so the result can run up to one
//     frame (about 23 ms for AAC at 44.1 kHz) past the requested end, never short.
//
// # The warm-up click (the one non-obvious part)
//
// AAC frames overlap-add with the frame before them. A copy that begins at frame
// k decodes k without k-1, and the first 1024 samples come out wrong (measured:
// an error as large as the signal itself over the first 256 samples, fading over
// the next 768), which is an audible click. An ordinary "-ss" copy does exactly
// this. The fix is not to re-encode: begin the copy [preroll] seconds early so a
// whole frame precedes the start, and shift the timestamps back by the same
// amount ("-itsoffset", negative), so the muxer writes that extra frame as
// negative-time priming that the edit list skips. A decoder runs the priming
// frame, discards its output, and the first audible sample is exact. Do not
// "simplify" SrcArgs to a plain "-ss": the cut then clicks, and nothing fails.
//
// Output-side "-ss" is not a substitute: it drops the priming frame as well.
//
// # Refusals
//
// An MP4 file with chapters is refused (ErrHasChapters): the copy cannot carry
// them across a trim, and dropping them silently would destroy an audiobook's
// chapter marks. Re-timing them is a separate feature (TC-0249, "Audio
// chapters"). Only formats in Supported are cut; each is added with a test that
// measures it, because the quirks differ (a cut FLAC keeps the source's length
// in its header; an Ogg Opus cut has the wrong preroll and loses its tags).
package audiocut
