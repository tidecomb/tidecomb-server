// Package convert remuxes legacy containers into MP4 without re-encoding
// the picture.
//
// It exists for one reason: .avi has no usable tag model at all. kid3-cli
// writes nothing to it and RIFF INFO has no rating concept, so an .avi can
// never carry a title, a star rating or chapters while it stays an .avi.
// Converting the container is the only way those files can participate in
// the library. See TC-0008.
//
// It is deliberately not a storage feature. A container change leaves the
// elementary streams byte-identical — measured at 0.0015% on a 3.5 MB
// sample — so nothing here will make a library smaller. Anything that
// would is a re-encode, which is a different feature with a different risk
// profile.
package convert

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
)

// Action is what has to happen to one elementary stream.
type Action string

const (
	// Copy stream-copies the track: bit-identical, near-instant.
	Copy Action = "copy"
	// Encode re-encodes the track. Only ever chosen for audio.
	Encode Action = "encode"
	// Drop omits the track, used when a file has no stream of that kind.
	Drop Action = "drop"
)

// Plan is the decision for one file. A Plan with a non-empty Refusal is not
// actionable; nothing else on it is meaningful.
type Plan struct {
	Video Action
	Audio Action
	// Subtitles is one entry per subtitle stream the source carries, in
	// ffprobe's own order (which is also ffmpeg's "0:s:N" numbering). Set
	// via WithSubtitles; empty when the source has none, or when nobody
	// asked — PlanFor/PlanLossless/PlanForAudio never populate it
	// themselves, since not every source this policy plans for was ever
	// probed for subtitle streams.
	Subtitles []SubtitleTrack
	// AudioTracks is one entry per audio stream the source carries, in
	// ffprobe's order (ffmpeg's "0:a:N" numbering). Set via
	// WithAudioStreams; when empty, Args maps only the first audio stream
	// and treats it per Audio — the shape callers that never probed every
	// stream (the `tidecomb convert` CLI) still get.
	AudioTracks []AudioTrack
	// lossless marks a PlanLossless plan: an extra track MP4 cannot hold
	// is dropped (and named) rather than re-encoded.
	lossless bool
	// hevc marks a copied HEVC video stream, which Args tags hvc1 — see
	// there.
	hevc bool
	// Refusal, when non-empty, is a human-readable reason the file cannot
	// be converted — always because its *video* codec has no MP4 mapping.
	Refusal string
}

// SubtitleTrack is one subtitle stream's fate in a conversion plan.
type SubtitleTrack struct {
	Codec string
	// Keep reports whether the track survives into the output. A bitmap
	// codec (PGS, VobSub, DVB, XSub — see mediainfo.IsBitmapSubtitleCodec)
	// has no text encoder, so it cannot become mov_text and is dropped
	// instead of aborting the whole remux; every text codec is kept.
	Keep bool
}

// AudioTrack is one audio stream's fate in a conversion plan.
type AudioTrack struct {
	Codec  string
	Action Action // Copy, Encode or Drop
}

// Undecodable reports whether ffprobe named no codec ffmpeg can decode —
// a real iPhone .mov's spatial-audio companion track reports as "none".
// Nothing can re-encode such a track and no MP4 can carry it, so every
// writer drops it and says so.
func Undecodable(codec string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	return c == "" || c == "none"
}

// WithSubtitles attaches the source's subtitle streams to an existing
// plan, classifying each by internal/mediainfo's own bitmap/text list so
// nothing here re-derives it and drifts. It is a separate step from
// PlanFor/PlanLossless/PlanForAudio, rather than a parameter on them,
// because most of their existing tests assert the video/audio codec
// matrix and have no reason to know about subtitles at all.
//
// A no-op on an already-refused plan: Refusal already makes it
// non-actionable, and describing a phantom subtitle drop alongside a
// video refusal would only be confusing.
func (p Plan) WithSubtitles(codecs []string) Plan {
	if !p.OK() || len(codecs) == 0 {
		return p
	}
	p.Subtitles = make([]SubtitleTrack, len(codecs))
	for i, c := range codecs {
		p.Subtitles[i] = SubtitleTrack{Codec: c, Keep: !mediainfo.IsBitmapSubtitleCodec(c)}
	}
	return p
}

// DroppedSubtitles names the codecs of subtitle tracks a plan will not
// carry across — always bitmap formats, since every text codec is kept.
// Empty means every subtitle stream survives, including the common case
// of a source with none at all.
func (p Plan) DroppedSubtitles() []string {
	var codecs []string
	for _, t := range p.Subtitles {
		if !t.Keep {
			codecs = append(codecs, t.Codec)
		}
	}
	return codecs
}

// styleNote warns that an ASS/SSA track is kept as text only: it becomes
// mov_text, which carries none of its styling, positioning or karaoke
// timing. Empty when the plan has no such track or cannot be carried out.
func (p Plan) styleNote() string {
	n := 0
	for _, t := range p.Subtitles {
		switch strings.ToLower(t.Codec) {
		case "ass", "ssa":
			if t.Keep {
				n++
			}
		}
	}
	if n == 0 || !p.OK() {
		return ""
	}
	return fmt.Sprintf("%d ASS/SSA subtitle track(s) become plain text — styling, positioning and karaoke timing are lost", n)
}

// SubtitleNote is a human-readable line describing what this plan does to
// subtitle tracks (a bitmap track dropped, an ASS/SSA track losing its
// styling), empty when there is nothing to say. It exists so a
// caller can fold a dropped bitmap track into the same plan-description
// text a Refusal already gets, rather than the drop happening silently —
// mov_text (MP4-family's only text subtitle codec) has no bitmap-to-text
// encoder, so this is the honest alternative to failing the whole remux.
func (p Plan) SubtitleNote() string {
	var notes []string
	if dropped := p.DroppedSubtitles(); len(dropped) > 0 {
		notes = append(notes, fmt.Sprintf("dropping %d bitmap subtitle track(s) (%s) — no encoder can convert a bitmap subtitle to text",
			len(dropped), strings.Join(dropped, ", ")))
	}
	if n := p.styleNote(); n != "" {
		notes = append(notes, n)
	}
	return strings.Join(notes, ". ")
}

// OK reports whether the plan can be carried out.
func (p Plan) OK() bool { return p.Refusal == "" }

// Lossless reports whether the conversion touches no sample data at all.
// A dropped bitmap subtitle track does not affect this: Lossless is about
// the picture and the audio, and SubtitleNote/DroppedSubtitles is the
// separate, always-reported signal for a lost subtitle stream.
func (p Plan) Lossless() bool {
	if !p.OK() || p.Audio == Encode {
		return false
	}
	for _, t := range p.AudioTracks {
		if t.Action == Encode {
			return false
		}
	}
	return true
}

// mp4Video are the video codecs the MP4 container can carry, so they
// stream-copy. Verified against ffmpeg 8.0.1 by muxing each into MP4.
//
// hevc/vp9/av1 never actually occur in an AVI — the AVI muxer cannot carry
// them — but the set describes "what MP4 accepts", not "what AVI produces",
// so they belong here and make the policy reusable for other sources.
var mp4Video = map[string]bool{
	"h264": true, "hevc": true, "mpeg4": true, "mjpeg": true,
	"mpeg2video": true, "mpeg1video": true, "vp9": true, "av1": true,
}

// mp4Audio are the audio codecs the MP4 container can carry.
var mp4Audio = map[string]bool{
	"aac": true, "mp3": true, "mp2": true, "ac3": true, "eac3": true,
	"alac": true, "flac": true, "opus": true, "dts": true,
	// PCM is accepted by the MP4 muxer in its signed little-endian forms
	// only; pcm_u8 and the ADPCM variants are not (both measured).
	"pcm_s16le": true, "pcm_s24le": true, "pcm_s32le": true,
}

// m4aAudio are the audio codecs an .m4a is left holding as a stream copy.
//
// It is deliberately much smaller than mp4Audio, which lists everything the
// MP4 *container* accepts. The two answer different questions: mp4Audio asks
// "can this ride along beside the video we came here to preserve", while an
// audio-only conversion has nothing to preserve but the audio itself, so the
// only codecs worth copying are the ones already native to .m4a. Notably PCM
// is in mp4Audio and not here — reusing PlanFor for a .wav would stream-copy
// it into an .m4a that is no smaller than the .wav and that many players
// will not open, which is not a conversion anyone wanted.
var m4aAudio = map[string]bool{"aac": true, "alac": true}

// legacyVideo names the codecs that show up in real AVI files and have no
// MP4 mapping, so the refusal can say something more useful than the codec
// name. Anything not listed still refuses, just more tersely.
var legacyVideo = map[string]string{
	"msmpeg4v3": "MS-MPEG4 v3 (the original DivX 3)",
	"msmpeg4v2": "MS-MPEG4 v2",
	"msmpeg4v1": "MS-MPEG4 v1",
	"cinepak":   "Cinepak",
	"dvvideo":   "DV",
	"huffyuv":   "HuffYUV",
	"flv1":      "Sorenson Spark",
	"wmv1":      "WMV 7",
	"wmv2":      "WMV 8",
	"wmv3":      "WMV 9",
	"vc1":       "VC-1",
	"indeo3":    "Indeo 3",
	"indeo4":    "Indeo 4",
	"indeo5":    "Indeo 5",
	"rawvideo":  "uncompressed video",
	"svq1":      "Sorenson Video 1",
	"msvideo1":  "Microsoft Video 1",
	"rpza":      "Apple Video",
}

// PlanFor decides how to convert a file carrying the given codecs, as
// reported by ffprobe (mediainfo.Tech's VideoCodec/AudioCodec). Either may
// be empty, meaning the file has no stream of that kind.
//
// The policy is deliberately asymmetric. **Video is never re-encoded**: a
// file whose picture cannot be stream-copied is refused and reported, so no
// conversion ever silently degrades the image or burns minutes of CPU.
// **Audio is re-encoded when it must be**, because the single most common
// real case — a digital camera's AVI — pairs MJPEG video, which copies
// cleanly, with ADPCM audio, which cannot be muxed into MP4 at all. Refusing
// those would refuse most of the files this exists to rescue, and re-encoding
// a camera microphone track to AAC is imperceptible.
//
// It is a pure function so the whole matrix is testable without ffmpeg.
// ffmpeg remains the final arbiter: an unlisted codec that would actually
// have worked is merely refused, and a listed one that does not is caught by
// the remux failing, which leaves the original untouched either way.
func PlanFor(videoCodec, audioCodec string) Plan {
	v := strings.ToLower(strings.TrimSpace(videoCodec))
	a := strings.ToLower(strings.TrimSpace(audioCodec))

	var p Plan

	switch {
	case v == "":
		// Audio-only AVI. Unusual, but nothing about the plan breaks.
		p.Video = Drop
	case mp4Video[v]:
		p.Video = Copy
		p.hevc = v == "hevc"
	default:
		name, ok := legacyVideo[v]
		if !ok {
			name = v
		}
		return Plan{Refusal: name + " video cannot be stored in an MP4 container; converting it would require re-encoding the picture"}
	}

	switch {
	case a == "":
		p.Audio = Drop
	case mp4Audio[a]:
		p.Audio = Copy
	default:
		p.Audio = Encode
	}
	return p
}

// PlanLossless decides how to remux a .mov or .mkv file into .mp4, as
// PlanFor does for a legacy video container — same video-codec table and
// refusal shape — but with one deliberate difference: audio is refused,
// never re-encoded, when it is not already MP4-native.
//
// PlanFor's "re-encode audio when it must be" default exists for AVI's
// single most common real case: a camera microphone track ffmpeg cannot
// mux into MP4 at all. That reasoning does not apply here — a .mov's
// audio is already virtually always AAC, and an .mkv very often holds
// exactly the h264/h265 + AAC/AC-3 streams an .mp4 would, only wrapped
// differently — and the entire point of this action is a *lossless*
// remux. A file whose audio genuinely cannot be copied (Vorbis, the usual
// .webm-style .mkv, is the common one) should refuse loudly and point at
// "Encode…", rather than silently take a generation-loss hit nobody asked
// for.
//
// It was PlanForMov until .mkv joined (encode-support-for-other-types
// tracker item, 2026-09-24); nothing in it was ever .mov-specific.
func PlanLossless(videoCodec, audioCodec string) Plan {
	p := PlanFor(videoCodec, audioCodec)
	if p.OK() && p.Audio == Encode {
		a := strings.ToLower(strings.TrimSpace(audioCodec))
		return Plan{Refusal: a + " audio cannot be copied into an MP4 container without re-encoding, and this action never re-encodes — use Encode… instead"}
	}
	if !p.OK() {
		p.Refusal += " — use Encode… instead"
	}
	p.lossless = true
	return p
}

// WithAudioStreams attaches every audio stream the source carries, in
// file order, so Args carries all of them rather than only the first — an
// .mkv's second-language or commentary track is the user's data. The first
// track keeps the decision PlanFor/PlanLossless already made from it. Each
// further track is copied when MP4 holds its codec; otherwise it is
// re-encoded to AAC, except that a lossless plan never re-encodes and an
// undecodable track cannot be, so those are dropped — and Notes names
// every drop, so nothing goes missing silently. A no-op on a refused plan,
// like WithSubtitles.
func (p Plan) WithAudioStreams(codecs []string) Plan {
	if !p.OK() || len(codecs) == 0 {
		return p
	}
	p.AudioTracks = make([]AudioTrack, len(codecs))
	for i, c := range codecs {
		a := strings.ToLower(strings.TrimSpace(c))
		t := AudioTrack{Codec: a}
		switch {
		case i == 0:
			t.Action = p.Audio
		case Undecodable(a):
			t.Action = Drop
		case mp4Audio[a]:
			t.Action = Copy
		case p.lossless:
			t.Action = Drop
		default:
			t.Action = Encode
		}
		p.AudioTracks[i] = t
	}
	return p
}

// losslessSources are the containers "Convert to MP4…" remuxes. .mov
// because ffmpeg's "mov" muxer cannot carry an embedded cover; .mkv
// because it so often holds exactly an .mp4's streams in a different
// wrapper. Deliberately not .avi/.wmv/.flv: their *typical* codecs are
// the ones legacyVideo names, which MP4 cannot hold, so they belong to
// "Encode…"'s full re-encode instead (and to `tidecomb convert` for the AVIs
// that happen to copy).
var losslessSources = map[string]bool{".mov": true, ".mkv": true}

// LosslessSource reports whether path is a container "Convert to MP4…"
// remuxes — by extension, the same way every writer's allow-list works.
func LosslessSource(path string) bool {
	return losslessSources[strings.ToLower(filepath.Ext(path))]
}

// limitedDecodeAudio are codecs the MP4 *container* legally holds
// (mp4Audio, verified by muxing) that common players still cannot
// *decode*: Firefox has never decoded AC-3 or E-AC-3 (the reason
// internal/hls re-encodes them rather than copying), Chrome decodes
// neither outside a few platforms, and DTS plays almost nowhere —
// AVFoundation included. A stream copy leaves that exactly as it was in
// the source container, so this is a note, never a refusal: the remux
// makes nothing less playable, and the dashboard's own HLS fallback
// re-encodes the audio for a browser that cannot play it.
var limitedDecodeAudio = map[string]string{
	"ac3": "AC-3", "eac3": "E-AC-3", "dts": "DTS",
}

// Fates maps the plan onto the source's own streams (mediainfo.Tech.
// Streams), one per stream, in file order: the first video stream is
// copied; each audio stream follows AudioTracks (or, without them, only
// the first is carried, per Audio); each subtitle follows Subtitles, text
// written as mov_text (a copy when it already is); every other stream —
// a second video track, data (timecode, Apple per-frame metadata),
// attachments — is dropped, since Args maps none of them.
func (p Plan) Fates(streams []mediainfo.Stream) []mediainfo.StreamFate {
	fates := make([]mediainfo.StreamFate, 0, len(streams))
	for _, st := range streams {
		f := mediainfo.StreamFate{Stream: st, Fate: mediainfo.FateDropped}
		switch st.Type {
		case "video":
			if st.Ordinal == 0 && p.Video == Copy {
				f.Fate = mediainfo.FateCopy
			}
		case "audio":
			action := Drop
			switch {
			case st.Ordinal < len(p.AudioTracks):
				action = p.AudioTracks[st.Ordinal].Action
			case len(p.AudioTracks) == 0 && st.Ordinal == 0:
				action = p.Audio
			}
			switch action {
			case Copy:
				f.Fate = mediainfo.FateCopy
			case Encode:
				f.Fate = mediainfo.FateEncode
			default:
				if Undecodable(st.Codec) {
					f.Why = "ffmpeg cannot decode it, so no MP4 can carry it"
				} else {
					f.Why = "an MP4 cannot carry " + st.Codec + " audio, and this action never re-encodes"
				}
			}
		case "subtitle":
			if st.Ordinal < len(p.Subtitles) && p.Subtitles[st.Ordinal].Keep {
				f.Fate = mediainfo.FateEncode
				if st.Codec == "mov_text" {
					f.Fate = mediainfo.FateCopy
				}
			} else if st.Ordinal < len(p.Subtitles) {
				f.Why = "an MP4 cannot carry a picture-based subtitle"
			}
		}
		fates = append(fates, f)
	}
	return fates
}

// Notes is the one line a per-file plan row shows: each audio or subtitle
// stream the plan drops, by name and with why, plus the audio it keeps
// (mediainfo.DropNote), and a caution when the kept audio is AC-3/E-AC-3/
// DTS — copied as-is, but not every player decodes it. Empty when there is
// nothing to say.
func (p Plan) Notes(streams []mediainfo.Stream, audioCodec string) string {
	var notes []string
	if n := mediainfo.DropNote(p.Fates(streams)); n != "" {
		notes = append(notes, n)
	}
	if n := p.styleNote(); n != "" {
		notes = append(notes, n)
	}
	if name, ok := limitedDecodeAudio[strings.ToLower(strings.TrimSpace(audioCodec))]; ok && p.OK() && p.Audio == Copy {
		notes = append(notes, name+" audio is copied as-is — some players (Firefox, most Android devices) cannot decode it; Encode… re-encodes it to AAC")
	}
	return strings.Join(notes, ". ")
}

// PlanForAudio decides how to convert an audio-only file into .m4a, as
// PlanFor does for video into .mp4.
//
// It is a separate function rather than a branch of PlanFor because the two
// have opposite defaults. PlanFor refuses anything it cannot copy, because
// re-encoding a picture is slow and visibly lossy. An audio-only conversion
// cannot refuse on the same grounds and still be useful: the legacy formats
// worth converting — .wav's PCM, .wma's WMA — have no MP4-native form at
// all, so "copy or refuse" would refuse every file the action exists for.
//
// So audio is encoded to AAC at the caller's quality whenever it is not
// already .m4a-native. **This is the one place conversion is lossy**, and it
// is why the action is user-driven and reports its plan before doing
// anything: a .wav is lossless today, and converting it is a decision only
// its owner can make. Nothing forces it — a legacy file that can already
// carry a rating (see internal/id3, which reads POPM from .wav and .aac)
// keeps working untouched.
func PlanForAudio(audioCodec string) Plan {
	a := strings.ToLower(strings.TrimSpace(audioCodec))
	if a == "" {
		return Plan{Refusal: "file has no audio stream to convert"}
	}
	p := Plan{Video: Drop}
	if m4aAudio[a] {
		p.Audio = Copy
	} else {
		p.Audio = Encode
	}
	return p
}

// Args renders the ffmpeg output-side arguments for the plan at the given
// audio quality. Callers pass these to remux.Spec.Args.
//
// -map 0 keeps every stream; -movflags +faststart puts moov at the front so
// the dashboard can seek over HTTP range requests, matching what the chapter
// and normalize remuxes do.
//
// Note what is *not* set on the audio encode: no sample rate, no channel
// layout. ffmpeg carries the source's values through, so an 8 kHz mono
// camera track stays 8 kHz mono rather than being upsampled into a stereo
// track that is larger than the original and no better.
func (p Plan) Args(q Quality) []string {
	// Explicit per-type stream selectors, not a blanket "-map 0" (audio
	// is every stream the plan keeps when WithAudioStreams was called,
	// else the first — see there): a
	// source can carry more streams than "one video, one audio", and a
	// plain -map 0 tries to remux every one of them. That is a no-op for
	// the legacy sources this policy was originally written for (an AVI
	// or a legacy audio file never carries more than one stream of each
	// type), but a real iPhone .mov commonly carries Apple-only
	// companion streams ffprobe reports as codec "none" — a
	// spatial-audio track, opaque per-frame metadata tracks — that
	// ffmpeg's MP4 muxer refuses outright ("codec not currently
	// supported in container"), aborting the whole remux. `?` on each
	// selector means "map it if it exists, don't error if it doesn't":
	// Video/Audio Drop already means the source has no stream of that
	// type at all, so nothing is excluded here that -vn/-an below
	// wouldn't have stripped from the output anyway — this just keeps
	// ffmpeg from ever being handed the streams neither of those flags
	// was written to describe. Chapters are untouched by any of this:
	// ffmpeg copies them from the first input by default, independent
	// of which streams are mapped.
	args := []string{"-map", "0:v:0?"}
	if len(p.AudioTracks) > 0 {
		// Every audio stream, less the ones the plan drops, each excluded
		// by its own input ordinal — the same negative-map shape the
		// subtitle group below uses.
		args = append(args, "-map", "0:a?")
		for i, t := range p.AudioTracks {
			if t.Action == Drop {
				args = append(args, "-map", fmt.Sprintf("-0:a:%d?", i))
			}
		}
	} else {
		args = append(args, "-map", "0:a:0?")
	}
	args = append(args, "-map_metadata", "0")
	switch p.Video {
	case Copy:
		args = append(args, "-c:v", "copy")
		// A copied HEVC stream takes ffmpeg's default "hev1" sample-entry
		// tag unless the source already said "hvc1" — which a device .mov
		// does and an .mkv (no fourcc at all) never can. AVFoundation
		// refuses to play hev1, so a lossless .mkv conversion would
		// otherwise produce an .mp4 no Apple player opens. Forcing hvc1
		// is valid here because both sources keep the parameter sets in
		// the sample description (mov's hvcC, Matroska's CodecPrivate),
		// which is what hvc1 promises; encodeprofile.Profile.Args emits
		// the same flag for the same reason.
		if p.hevc {
			args = append(args, "-tag:v", "hvc1")
		}
	case Drop:
		args = append(args, "-vn")
	}
	switch {
	case len(p.AudioTracks) > 0:
		// Per output stream: the output ordinal j counts only the tracks
		// that survive, which is what ffmpeg's "-c:a:j" addresses.
		j, kept := 0, false
		for _, t := range p.AudioTracks {
			switch t.Action {
			case Copy:
				args = append(args, fmt.Sprintf("-c:a:%d", j), "copy")
			case Encode:
				args = append(args, fmt.Sprintf("-c:a:%d", j), "aac", fmt.Sprintf("-b:a:%d", j), q.Bitrate())
			default:
				continue
			}
			j++
			kept = true
		}
		if !kept {
			args = append(args, "-an")
		}
	case p.Audio == Copy:
		args = append(args, "-c:a", "copy")
	case p.Audio == Encode:
		args = append(args, "-c:a", "aac", "-b:a", q.Bitrate())
	case p.Audio == Drop:
		args = append(args, "-an")
	}
	// Subtitles are mapped as their own group, not folded into the
	// video/audio switches above: unlike Video/Audio, a source can carry
	// several subtitle streams needing different treatment from each
	// other (finding 2's four-track case). "-map 0:s?" takes every one of
	// them, then a negative map excludes each bitmap track by its own
	// ordinal — ffmpeg resolves "-0:s:N" against the *input's* stream
	// list regardless of what other maps surround it, so this is safe
	// however many tracks are being dropped. "-c:s mov_text" is only
	// added when at least one text track survives to need it; with none,
	// it would be a harmless no-op, but omitting it keeps the args
	// honest about what the plan actually does.
	if len(p.Subtitles) > 0 {
		args = append(args, "-map", "0:s?")
		kept := false
		for i, t := range p.Subtitles {
			if t.Keep {
				kept = true
				continue
			}
			args = append(args, "-map", fmt.Sprintf("-0:s:%d?", i))
		}
		if kept {
			args = append(args, "-c:s", "mov_text")
		}
	}
	return append(args, "-movflags", "+faststart")
}
