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
// # mp3 (TC-0249 stage 3)
//
// mp3 is cut by this package, frame by frame (mp3.go), not by ffmpeg. Measured on
// synthetic CBR and VBR files: an ffmpeg copy decodes its first ~1700 samples
// wrong, because a layer III frame reads up to 511 bytes back into the frames
// before it (the bit reservoir) and the copy has dropped them. The "-itsoffset"
// trick of AAC does not carry over: an mp3 has no edit list, and the only
// "skip this many samples" there is lives in the LAME tag of a leading Xing/Info
// frame, which ffmpeg writes as zero for a copy. So the cut starts one or two
// frames early, behind a silent priming frame whose payload is the 511 bytes
// that preceded them, and the tag's delay field hides the priming frame and
// the little the decoder cannot reproduce (half a frame of overlap-add and the
// filterbank's memory). From there every frame decodes exactly as it does in
// the source, which the tests compare sample for sample. The padding field
// trims the end to the sample for a player that honors it (ffmpeg does); one
// that does not runs up to a frame (26 ms) long. The source's ID3v2 tag is copied
// byte for byte, so cover art, the POPM rating and unknown frames survive, except a
// TLEN (length) frame, which the cut makes wrong and so is dropped. APE tags and
// anything between frames are not carried. A first frame that is a Xing/Info
// header is replaced by one with the new frame count, byte count, seek table and
// delay; a source without one gets one.
//
// # FLAC and WAV
//
// Both are decoded and encoded again to the same codec, not copied. Measured:
// a copied FLAC begins at the frame holding the start (122 samples early here,
// up to a frame of 4096) and keeps the source's length and MD5 in STREAMINFO;
// a copied WAV ends on a 1024-sample packet. Patching the header would have fixed
// the length and not the start. A lossless re-encode is bit-exact PCM, so the
// cut is exact to the sample at both ends, with a STREAMINFO and RIFF sizes the
// muxer writes itself, at the price of encoding time and a file whose size can
// differ a little (FLAC's compression level is ffmpeg's default). Bit depth is
// kept (16 and 24 bit FLAC, 16, 24 and float WAV are tested). Tags are mapped
// across, FLAC's cover too; a WAV has no cover.
//
// # Refusals
//
// An MP4 file with chapters is refused (ErrHasChapters): the copy cannot carry
// them across a trim, and dropping them silently would destroy an audiobook's
// chapter marks. Re-timing them is a separate feature (TC-0249, "Audio
// chapters"). Only formats in Supported are cut; each is added with a test that
// measures it, because the quirks differ. Ogg Opus and Vorbis are refused by
// name (Refusal): an Opus cut has a negative start and the wrong preroll and
// loses its tags.
package audiocut
