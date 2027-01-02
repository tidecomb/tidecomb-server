package hls

// The bitrate ceiling on a re-encoded **download** (TC-0246). CRF alone has no
// size limit, and H.264 needs more bits than the HEVC, VP9 or AV1 it is made
// from, so a converted copy could come out larger than its source. The client
// sizes a sync before it starts, so the output has to be bounded by something
// it can compute from the record.
//
// Only internal/server's download transcode applies this. The live HLS fallback
// (args) deliberately does not: nothing there is kept, and EncodeArgs stays the
// one codec recipe both share.
const (
	// efficientCodecFactor is the headroom over an HEVC, VP9 or AV1 source.
	efficientCodecFactor = 1.5
	// olderCodecFactor applies to everything else, which H.264 matches or
	// beats at the same bitrate.
	olderCodecFactor = 1.0
	// minMaxrate keeps a very low-bitrate source from being starved.
	minMaxrate = 1_000_000
	// maxDownscaledMaxrate bounds a source too large for the resolution
	// ceiling: its bitrate pays for pixels the output does not have.
	maxDownscaledMaxrate = 8_000_000
)

// DownloadRateCap returns the -maxrate and -bufsize, in bits per second and
// bits, for re-encoding a source with the given video codec, bitrate and size.
// ok is false when the bitrate is unknown, and the encode is then uncapped.
//
// bitrate is the record's, which is the whole file's (audio included), so the
// ceiling errs high. An unknown size (0) is treated as not downscaled, which
// also errs high.
//
// ⚠️ A portrait source taller than the ceiling still gets the downscaled cap,
// although EncodeArgs turns the ceiling for it and keeps its size: the clients
// predict a sync's size with this same rule.
func (o Options) DownloadRateCap(videoCodec string, bitrate int64, width, height int) (maxrate, bufsize int64, ok bool) {
	if bitrate <= 0 {
		return 0, 0, false
	}
	factor := olderCodecFactor
	switch videoCodec {
	case "hevc", "vp9", "av1":
		factor = efficientCodecFactor
	}
	maxrate = max(int64(float64(bitrate)*factor), minMaxrate)
	if ceilW, ceilH := o.Ceiling(); width > ceilW || height > ceilH {
		maxrate = min(maxrate, maxDownscaledMaxrate)
	}
	// Two seconds of the ceiling: room for a hard scene to borrow from the
	// easy ones around it, small against the length of a whole file.
	return maxrate, 2 * maxrate, true
}
