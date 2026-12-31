// Package ffmpegcompat is a test-only suite that answers one question: does
// the ffmpeg this server runs against still do what the server relies on?
//
// It exists because the 0.1.6 image refused HEVC smart cuts the previous image
// made, and nothing noticed. The existing tests built each HEVC source with the
// same encoder, and the same x265 defaults, as the smart cut's re-encoded edges,
// so the two always agreed. Here the sources are generated with settings chosen
// on purpose (WPP, GOP type, CTU size, bit depth, slices, ...) and, on a Mac,
// by Apple's own encoders, which is what a phone produces.
//
// Everything is synthetic: generated pictures and tones, no library media.
//
// # Running it
//
// It is an ordinary part of "go test ./...", so the Dockerfile's test stage
// runs it against the ffmpeg each image ships, on every architecture. To also
// keep a record of what happened, set COMPAT_REPORT to a file name: one JSON
// object per line, one per source and cut, sorted. scripts/ffmpeg-compat/
// compare.sh runs the same compiled suite in two images and prints what
// differs, which is how an ffmpeg, x264 or x265 bump is reviewed.
//
// # What it covers
//
// Smart cut (smartcut_test.go): every source in a matrix of encoder settings,
// cut three ways. Encode (encode_test.go): both profiles over eight inputs.
// HLS (hls_test.go): stream copy, audio-only and full re-encode, plus a seek.
// Loudness (loudness_test.go): loud, quiet and silent files of a known level.
// Pictures are compared by PSNR computed in Go from raw frames
// (media_test.go), because ffmpeg's psnr filter misreads B-frame streams.
//
// # What a case is allowed to do
//
// Each source says what it expects: a smart cut that works, or one that is
// refused or does not decode cleanly (a known gap, with the reason). A known
// gap that stops happening fails the test too, so a limitation cannot quietly
// go away or come back.
//
// # Adding to it
//
// A new kind of check (an encode, an HLS segment, a thumbnail) goes in its own
// *_test.go file and records its outcome with record(), so the comparison
// script sees it without changing.
package ffmpegcompat
