// Package synccap decides whether a synced audio file needs downsizing to
// a collection's sync_max_bitrate cap, and builds the ffmpeg arguments for
// the encode when it does.
//
// It is deliberately not part of internal/convert: convert's own package
// doc says it is "not a storage feature" and that anything shrinking a
// file "is a re-encode, which is a different feature with a different risk
// profile" — this is exactly that different feature. It also does not
// extend internal/convert.Quality with a fourth rung, for the reason
// recorded on the tracker item: a cap is a maximum, not a target, and its
// labels ("96k", "128k"...) already are the bitrates rather than semantic
// names ("low"/"medium"/"high") resolved through a table. There is nothing
// to name, so there is nothing to add to that ladder.
package synccap

import (
	"fmt"
	"strconv"
	"strings"
)

// Bitrate is a validated sync bitrate cap, in the exact ffmpeg -b:a form
// Collection.SyncMaxBitrate stores and internal/server's syncMaxBitrate
// validates on the way in. Kept as its own type (rather than a bare
// string) so a caller cannot hand Args an unvalidated value without an
// explicit conversion drawing attention to it — the
// internal/photoconvert/quality.go lesson this package exists to follow:
// never pass a caller's number to an encoder unmapped.
type Bitrate string

// The caps a collection may set. Order is weakest first, matching
// internal/convert.Qualities' convention.
const (
	Bitrate96  Bitrate = "96k"
	Bitrate128 Bitrate = "128k"
	Bitrate160 Bitrate = "160k"
	Bitrate192 Bitrate = "192k"
)

// Bitrates lists the valid caps, for CLI help and validation messages.
var Bitrates = []Bitrate{Bitrate96, Bitrate128, Bitrate160, Bitrate192}

// Valid reports whether b is one of the known caps. Unlike
// convert.Quality.Valid, the empty string is NOT valid here — "" means "no
// cap" at the Collection level, a state this package never sees: a caller
// checks for it before ever reaching for a Bitrate (see ShouldTranscode).
func (b Bitrate) Valid() bool {
	for _, v := range Bitrates {
		if b == v {
			return true
		}
	}
	return false
}

// bps parses b's numeric value in bits/second, for comparison against a
// source file's measured bitrate. Only ever called after Valid, so the
// four fixed suffix-'k' values always parse; anything else is a bug in
// this package, not a caller input, hence the panic rather than an error.
func (b Bitrate) bps() int64 {
	n, err := strconv.ParseInt(strings.TrimSuffix(string(b), "k"), 10, 64)
	if err != nil {
		panic(fmt.Sprintf("synccap: Bitrate %q is not a valid kbps suffix — call Valid first", b))
	}
	return n * 1000
}

// toleranceNumerator/toleranceDenominator admit a source up to 5% over the
// cap as "already at it" — found 2026-09-02 testing the feature end to end:
// real "128k" files measured 129496 and 129477 bps, both comfortably over
// 128,000 by the plain comparison this function used to make, and neither
// is a mislabeled higher-bitrate file. `Bitrate` is ffprobe's *whole-file*
// figure (total bytes*8/duration, see the doc comment below) — it moves
// with a VBR encoder's natural variance around its target and with
// container overhead (ID3v2, embedded cover art) that a raw audio-stream
// bitrate would not carry, so a source genuinely encoded at the cap
// routinely measures a little above it. Transcoding such a file buys
// nothing (it is already at the target quality) and costs a second lossy
// generation plus CPU for no size or quality benefit — exactly the kind of
// pointless work "a cap is a ceiling, not a target" already rules out for
// a source under it; this is the same principle applied to a source that
// is, for practical purposes, already *at* it. Integer arithmetic (rather
// than a float fraction) so the threshold is exact and reproducible.
const (
	toleranceNumerator   = 105
	toleranceDenominator = 100
)

// ShouldTranscode reports whether a source file's measured audio bitrate
// (bits/second — internal/db.AudioMeta.Bitrate, "whole file" per
// mediainfo.Tech.Bitrate) exceeds bitrate, with a small tolerance (see
// toleranceNumerator), and so needs downsizing.
//
// A cap is a ceiling, not a target: a source already at or below it comes
// back false, so it is served untouched rather than re-encoded upward —
// the single rule that keeps this a cap instead of a re-encode of the
// whole library (skipping the transcode is the caller's job; this only
// answers the question). An unknown source bitrate (<= 0, e.g. extraction
// failed or hasn't run) also comes back false: there is nothing to compare
// against, and guessing would risk re-encoding a file that may already be
// under the cap. An invalid cap likewise never triggers a transcode.
func ShouldTranscode(bitrate Bitrate, sourceBps int64) bool {
	if !bitrate.Valid() || sourceBps <= 0 {
		return false
	}
	return sourceBps > bitrate.bps()*toleranceNumerator/toleranceDenominator
}

// Args renders the ffmpeg output-side arguments that re-encode a file's
// audio stream down to bitrate, for a caller that has already decided to
// transcode (ShouldTranscode) — calling this on a source already under the
// cap just re-encodes it losslessly-in-vain, which is why the skip
// decision is a separate, mandatory step rather than folded in here.
//
// Mirrors internal/convert/policy.go's own audio Encode case (-c:a aac
// -b:a <bitrate>) rather than inventing a second convention for "how this
// codebase asks ffmpeg to re-encode audio". Stream mapping, container
// format and any faststart/movflags are the caller's concern (they depend
// on how the result is delivered — a temp-file remux or a streamed
// response — which this package does not need to know), matching how
// convert.Plan.Args layers its own -map/-movflags around the same codec
// choice rather than this package guessing at them.
//
// An invalid bitrate is refused rather than silently passed to ffmpeg
// unmapped — belt and braces alongside internal/server's own validation,
// since this package has callers other than the HTTP handler (e.g. tests,
// a future CLI action) that would otherwise skip that check entirely.
func Args(bitrate Bitrate) ([]string, error) {
	if !bitrate.Valid() {
		return nil, fmt.Errorf("synccap: unknown bitrate %q (want one of %v)", bitrate, Bitrates)
	}
	return []string{"-c:a", "aac", "-b:a", string(bitrate)}, nil
}

// Ext is the filename extension a transcoded variant gets — always "m4a"
// (AAC in an MP4 container), regardless of the source's own extension. The
// extension has to change with the codec: a player sniffs a local file's
// type from its extension (see SyncStore.filename(for:) on the Apple
// client), so a FLAC re-encoded to AAC but still named .flac would not
// play. No leading dot, matching the "<id>.<ext>" the client builds a
// synced filename from.
const Ext = "m4a"

// EstimatedSize projects a file's byte size after re-encoding its audio
// down to bitrate, for a sync's download-size planning. It scales
// originalSize in proportion to the bitrate reduction rather than
// computing duration*bitrate/8: size and bitrate are proportional for a
// fixed duration, so this needs no separate duration figure, and it
// inherits any container/tag overhead (cover art, metadata) at the same
// ratio instead of ignoring it — a duration*bitrate/8 estimate would count
// only the encoded audio stream and systematically under-count a file
// carrying embedded art. It is an estimate, not a promise: ffmpeg's -b:a
// targets an average, not an exact byte count.
//
// Meaningless, and not meant to be called, unless ShouldTranscode already
// said yes — scaling a file that will not be re-encoded just shrinks a
// size that will not change. sourceBps <= 0 or an invalid bitrate returns
// originalSize unchanged rather than dividing by zero or guessing.
func EstimatedSize(originalSize, sourceBps int64, bitrate Bitrate) int64 {
	if !bitrate.Valid() || sourceBps <= 0 || originalSize <= 0 {
		return originalSize
	}
	return originalSize * bitrate.bps() / sourceBps
}
