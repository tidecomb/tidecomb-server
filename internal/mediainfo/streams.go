package mediainfo

import (
	"fmt"
	"strings"
)

// Stream is one elementary stream as ffprobe reports it — just the
// identifying fields a person needs to tell streams apart ("which audio
// track was that?"), not ffprobe's full per-stream dump. Tech.Streams
// lists every stream in file order; writers use it to say, one line each,
// what they carry and what they drop (Line).
type Stream struct {
	// Type is ffprobe's codec_type: video, audio, subtitle, data or
	// attachment.
	Type string
	// Ordinal is the stream's 0-based position among streams of its own
	// Type — ffmpeg's "0:a:N" numbering, and N+1 in Label.
	Ordinal int
	// Codec is ffprobe's codec_name — "none" (or empty) when ffmpeg has no
	// decoder for it, which is exactly when Tag is the only identifier.
	Codec string
	// Tag is ffprobe's codec_tag_string (the container's fourcc, e.g.
	// "apac" for Apple's spatial audio), empty when the container has none.
	Tag      string
	Channels int
	Layout   string // ffprobe channel_layout, e.g. "5.1(side)"
	Width    int
	Height   int
	Language string
	Title    string // the stream's own "title" tag
	Handler  string // the mov 'hdlr' name, shown only when not a generic default
	Cover    bool   // disposition.attached_pic
	// ChapterPictures marks a Cover that is really a track of pictures shown
	// with the chapters (disposition.timed_thumbnails), not a cover.
	ChapterPictures bool
}

// Label is the stream's short name as a person counts: "Audio 2".
func (s Stream) Label() string {
	kind := s.Type
	if kind == "" {
		kind = "stream"
	}
	return fmt.Sprintf("%s%s %d", strings.ToUpper(kind[:1]), kind[1:], s.Ordinal+1)
}

// codecNames are friendlier names for the codecs people actually meet.
// Anything unlisted shows its ffprobe name.
var codecNames = map[string]string{
	"h264": "H.264", "hevc": "HEVC", "av1": "AV1", "vp9": "VP9", "vp8": "VP8",
	"mpeg4": "MPEG-4", "mpeg2video": "MPEG-2", "mpeg1video": "MPEG-1", "mjpeg": "Motion JPEG",
	"prores": "ProRes", "msmpeg4v3": "DivX 3", "wmv1": "WMV 7", "wmv2": "WMV 8", "wmv3": "WMV 9",
	"vc1": "VC-1", "flv1": "Sorenson Spark",
	"aac": "AAC", "mp3": "MP3", "mp2": "MP2", "ac3": "AC-3", "eac3": "E-AC-3", "dts": "DTS",
	"truehd": "TrueHD", "flac": "FLAC", "alac": "ALAC", "opus": "Opus", "vorbis": "Vorbis",
	"wmav2": "WMA", "pcm_s16le": "PCM", "pcm_s24le": "PCM", "pcm_s16be": "PCM", "pcm_u8": "PCM (8-bit)",
	"apple_apac": "Apple spatial audio (APAC)",
	"mov_text":   "text", "subrip": "SRT", "ass": "ASS", "ssa": "SSA", "webvtt": "WebVTT",
	"hdmv_pgs_subtitle": "PGS (bitmap)", "dvd_subtitle": "VobSub (bitmap)",
	"dvb_subtitle": "DVB (bitmap)", "xsub": "XSub (bitmap)",
}

// tagNames name codecs ffmpeg cannot decode, by the container fourcc that
// is then the only thing identifying them.
var tagNames = map[string]string{
	"apac": "Apple spatial audio (APAC)",
}

// genericHandlers are handler names muxers write by default, which say
// nothing about the stream and are not shown.
var genericHandlers = map[string]bool{
	"soundhandler": true, "videohandler": true, "subtitlehandler": true,
	"core media audio": true, "core media video": true, "core media metadata": true,
	"core media data handler": true, "datahandler": true, "timecodehandler": true,
	"apple video media handler": true, "apple sound media handler": true,
	"apple text media handler": true, "mainconcept video media handler": true,
	"iso media file produced by google inc.": true,
}

// Describe is the stream's identity in a few comma-separated words:
// "AAC, stereo, eng" or "Apple spatial audio (APAC), 4 ch".
func (s Stream) Describe() string {
	var parts []string
	codec := strings.ToLower(strings.TrimSpace(s.Codec))
	switch {
	case codec == "" || codec == "none":
		tag := strings.ToLower(strings.TrimSpace(s.Tag))
		if name, ok := tagNames[tag]; ok {
			parts = append(parts, name)
		} else if tag != "" && !strings.HasPrefix(tag, "[0]") && !strings.HasPrefix(tag, "0x") {
			parts = append(parts, "unknown codec ("+tag+")")
		} else {
			parts = append(parts, "unknown codec")
		}
	case codecNames[codec] != "":
		parts = append(parts, codecNames[codec])
	default:
		parts = append(parts, codec)
	}
	switch s.Type {
	case "video":
		if s.Width > 0 && s.Height > 0 {
			parts = append(parts, fmt.Sprintf("%d×%d", s.Width, s.Height))
		}
		if s.Cover {
			parts = append(parts, "cover art")
		}
	case "audio":
		if ch := channelWords(s.Channels, s.Layout); ch != "" {
			parts = append(parts, ch)
		}
	}
	if l := strings.TrimSpace(s.Language); l != "" && l != "und" {
		parts = append(parts, l)
	}
	if t := strings.TrimSpace(s.Title); t != "" {
		parts = append(parts, fmt.Sprintf("%q", t))
	} else if h := strings.TrimSpace(s.Handler); h != "" && !genericHandlers[strings.ToLower(h)] {
		parts = append(parts, fmt.Sprintf("%q", h))
	}
	return strings.Join(parts, ", ")
}

func channelWords(n int, layout string) string {
	switch l := strings.ToLower(layout); {
	case l == "mono" || (l == "" && n == 1):
		return "mono"
	case l == "stereo" || (l == "" && n == 2):
		return "stereo"
	case l != "" && !strings.HasPrefix(l, "unknown"):
		// "5.1(side)" -> "5.1": the qualifier is noise to anyone reading.
		if i := strings.IndexByte(l, '('); i > 0 {
			l = l[:i]
		}
		return l
	case n > 0:
		return fmt.Sprintf("%d ch", n)
	}
	return ""
}

// Stream fates, as Line prints them.
const (
	FateEncode  = "encode"
	FateCopy    = "copy"
	FateDropped = "dropped"
)

// Line is the one-line form every writer prints per stream:
// "Audio 2: Apple spatial audio (APAC), 4 ch (dropped)".
func (s Stream) Line(fate string) string {
	return fmt.Sprintf("%s: %s (%s)", s.Label(), s.Describe(), fate)
}

// StreamFate pairs a stream with what a write does to it. Why is set only
// for a dropped stream a person would care about (audio, subtitles): the
// reason no MP4 can carry it.
type StreamFate struct {
	Stream Stream
	Fate   string
	Why    string
}

// Lines renders every fate, one per stream, in file order.
func Lines(fates []StreamFate) []string {
	out := make([]string, len(fates))
	for i, f := range fates {
		out[i] = f.Stream.Line(f.Fate)
	}
	return out
}

// DropNote is the short note shown wherever a write reports what it lost:
// each dropped audio or subtitle stream by name, with why, followed by the
// audio that *was* kept — so "dropped Audio 2" never reads as "lost the
// sound". Video, data and attachment streams are left out: a data stream
// (timecode, Apple per-frame metadata) has always been dropped and would
// turn every note into noise; the full list is in the log (Lines). Empty
// when no audio or subtitle stream is dropped.
func DropNote(fates []StreamFate) string {
	var dropped, keptAudio []string
	for _, f := range fates {
		switch {
		case f.Fate == FateDropped && (f.Stream.Type == "audio" || f.Stream.Type == "subtitle"):
			d := f.Stream.Line(FateDropped)
			if f.Why != "" {
				d += " — " + f.Why
			}
			dropped = append(dropped, d)
		case f.Fate != FateDropped && f.Stream.Type == "audio":
			keptAudio = append(keptAudio, fmt.Sprintf("%s: %s (%s)", f.Stream.Label(), f.Stream.Describe(), f.Fate))
		}
	}
	if len(dropped) == 0 {
		return ""
	}
	note := strings.Join(dropped, "; ")
	if len(keptAudio) > 0 {
		note += ". Kept " + strings.Join(keptAudio, "; ")
	} else {
		note += ". No audio track is kept"
	}
	return note
}
