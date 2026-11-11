package mediainfo

// bitmapSubtitleCodecs are the ffprobe codec_name values for subtitle
// formats that carry rendered images rather than text. Verified against
// the local ffmpeg 2026-09-09: `ffmpeg -codecs` lists hdmv_pgs_subtitle
// and dvd_subtitle both as decode-only ("D.S..." — no encoder), so
// "-c:s webvtt" cannot turn one into text without OCR; dvb_subtitle and
// xsub are the same shape for their respective containers.
var bitmapSubtitleCodecs = map[string]bool{
	"hdmv_pgs_subtitle": true,
	"dvd_subtitle":      true,
	"dvb_subtitle":      true,
	"xsub":              true,
}

// IsBitmapSubtitleCodec reports whether codec — an ffprobe codec_name —
// names a bitmap subtitle format rather than a text one. This is the one
// classification list the server keeps; nothing downstream (the write
// path's 415 refusal, the web client's CC controls) re-derives it, so it
// cannot drift out of sync with itself.
//
// An empty codec — a track indexed before db.SubtitleTrack.Codec
// existed, or one ffprobe genuinely could not name — reports false.
// Unknown keeps today's behavior: for a text track, that behavior is
// "the CC button works", and treating unknown as bitmap would hide every
// already-indexed subtitle track library-wide until a rescan.
func IsBitmapSubtitleCodec(codec string) bool {
	return bitmapSubtitleCodecs[codec]
}

// SubtitleCodecs extracts each stream's codec, in ffprobe's own order —
// which is also ffmpeg's own "0:s:N" numbering, the ordinal
// internal/subwrite's WriteTrack already keys writes on. A shared helper
// so every caller that needs a plain codec list (internal/convert's
// Plan.WithSubtitles among them) reads Tech.Subtitles the same way rather
// than re-deriving the loop.
func SubtitleCodecs(subs []SubtitleStream) []string {
	codecs := make([]string, len(subs))
	for i, s := range subs {
		codecs[i] = s.Codec
	}
	return codecs
}
