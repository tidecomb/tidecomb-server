// Package encodeprofile defines server-level video encoding profiles: a
// short, named, validated recipe for shrinking a video on purpose, as
// opposed to internal/hls's own single recipe, which exists to get a
// client something it can decode *right now* and is tuned for speed over
// size.
//
// It is deliberately not part of internal/convert, whose own package doc
// says it is "not a storage feature" and that anything that would shrink a
// library "is a re-encode, which is a different feature with a different
// risk profile" — this is exactly that different feature. It is also
// deliberately its own package rather than a fourth rung on
// internal/convert.Quality, for the same reason internal/synccap gave for
// not becoming a third rung on that ladder: a profile and an audio quality
// preset are different semantics (video-first, multi-field, versus a
// single audio bitrate name), and overloading one type with both is how
// you get a setting nobody can reason about.
//
// The fields are deliberately few: a codec (h265 by default, h264 for
// compatibility with something that has no HEVC decoder — see Codec's own
// doc comment), the source's own frame rate held constant, a raw CRF
// number, an AAC audio bitrate, and nothing about dimensions, cropping or
// filters — a profile is a small set of named, validated fields, not an
// ffmpeg argument box. See the tracker item's decision log for "one knob
// that works beats two that argue".
//
// ⚠️ CRF used to be a closed three-level enum (Quality: high/medium/low),
// each level resolving to a fixed per-codec number via a CRF() method.
// That shipped, then a real user directly asked for finer control: "I
// couldn't set q30 or q32 as easily if I wanted to" — three tiers can
// never cover every CRF a person actually wants. The encode UI overhaul
// tracker item retired the enum in favor of this raw, validated int field:
// see ValidateCRF for the only bound this package still enforces (ffmpeg's
// own 0-51 range), and why no preset
// guidance is printed alongside it (good ranges vary by resolution and by
// codec, and the maintainer's own workflow already pushes past what a
// static "good range" would have suggested).
package encodeprofile

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Codec is the validated video encoder a profile targets. h265 is the
// default and the reason this package exists at all (it needs meaningfully
// fewer bits than h264 at the same perceptual quality, which is the whole
// point of a "shrink this on purpose" profile) — but it is not universal:
// an old TV, a stick player or an editing tool with no HEVC decoder can
// only take h264, and that is a real, ordinary reason to pick it, not a
// mistake to steer someone away from. So Codec is a first-class field
// rather than a hardcoded choice, and every place that turns a CRF into an
// ffmpeg argument takes one, because the two encoders do not share a
// quality scale (see ValidateCRF's own doc comment).
type Codec string

const (
	CodecH265 Codec = "h265"
	CodecH264 Codec = "h264"

	// DefaultCodec resolves every profile stored before this field
	// existed: h265 is exactly what Args() unconditionally produced then,
	// so an upgraded profile's output does not change underneath it.
	DefaultCodec = CodecH265
)

// Codecs lists the valid codecs, for validation messages and the
// dashboard's select.
var Codecs = []Codec{CodecH265, CodecH264}

// Valid reports whether c is a known codec. The empty string is valid and
// means "use the default".
func (c Codec) Valid() bool {
	if c == "" {
		return true
	}
	for _, v := range Codecs {
		if c == v {
			return true
		}
	}
	return false
}

// OrDefault resolves the empty string to DefaultCodec.
func (c Codec) OrDefault() Codec {
	if c == "" {
		return DefaultCodec
	}
	return c
}

// ParseCodec validates a user-supplied codec name.
func ParseCodec(s string) (Codec, error) {
	c := Codec(s)
	if !c.Valid() {
		names := make([]string, len(Codecs))
		for i, v := range Codecs {
			names[i] = string(v)
		}
		return "", fmt.Errorf("unknown codec %q (want one of %s, or empty for the default)",
			s, strings.Join(names, ", "))
	}
	return c, nil
}

// encoderName is the ffmpeg "-c:v" value for c.
func (c Codec) encoderName() string {
	if c.OrDefault() == CodecH264 {
		return "libx264"
	}
	return "libx265"
}

// CodecFromFFprobeName maps mediainfo.Tech.VideoCodec's ffprobe codec_name
// ("h264", "hevc") onto the Codec this package can re-encode with, for a
// caller that must match a *source* file's own codec rather than pick one —
// the video cutter item's smart cut (internal/smartcut), whose re-encoded
// head/tail segments must speak the same codec as the copied middle or
// ffmpeg's concat demuxer has no single elementary stream to stitch. ok is
// false for anything else (vp9, av1, mpeg4, prores, ...), which this
// package has no encoder mapping for at all.
func CodecFromFFprobeName(name string) (Codec, bool) {
	switch name {
	case "h264":
		return CodecH264, true
	case "hevc":
		return CodecH265, true
	default:
		return "", false
	}
}

// MinCRF and MaxCRF are ffmpeg's own -crf bounds, identical for both
// libx264 and libx265 — the only thing this package validates. It
// deliberately prints no "good range" guidance alongside them: good ranges
// vary by resolution (4K tolerates a higher CRF than 1080p than 720p) and
// the maintainer's own real workflow already pushes past what any single
// static suggestion would have printed, so a caller who knows what CRF
// means already knows to change it, and one who doesn't is not helped by a
// number this package would have had to guess at.
const (
	MinCRF = 0
	MaxCRF = 51
)

// ValidateCRF reports whether crf is within ffmpeg's own -crf range. It is
// the only bound this package enforces on the number — unlike the retired
// Quality enum, there is no per-codec mapping here: an x265 CRF and an
// x264 CRF are still not comparable perceptually (x265 28 measured roughly
// equivalent to x264 23), but the *valid range* happens to be identical on
// both encoders, so this needs no codec parameter.
func ValidateCRF(crf int) error {
	if crf < MinCRF || crf > MaxCRF {
		return fmt.Errorf("crf must be between %d and %d (ffmpeg's own range for both h264 and h265)", MinCRF, MaxCRF)
	}
	return nil
}

// AudioBitrate is a validated AAC bitrate, in ffmpeg -b:a form.
//
// The four rungs mirror internal/convert.Quality's own AAC bitrates
// (128k/192k/256k) with 160k added between the bottom two — the encode UI
// overhaul tracker item's own decision, since three predates real usage
// and 256k stays rather than being dropped (an earlier draft of that item
// proposed dropping it and needed a risky cross-repo synchronized fix to
// do so safely; keeping it removed that risk entirely). AudioBitrate is
// its own type, not a fourth alias for convert.Quality's own bitrates: see
// the package doc for why a profile's audio setting does not extend that
// type.
type AudioBitrate string

const (
	AudioBitrate128 AudioBitrate = "128k"
	AudioBitrate160 AudioBitrate = "160k"
	AudioBitrate192 AudioBitrate = "192k"
	AudioBitrate256 AudioBitrate = "256k"

	// DefaultAudioBitrate is used when a profile has no bitrate stored.
	DefaultAudioBitrate = AudioBitrate192
)

// AudioBitrates lists the valid bitrates in ascending order.
var AudioBitrates = []AudioBitrate{AudioBitrate128, AudioBitrate160, AudioBitrate192, AudioBitrate256}

// Valid reports whether b is a known bitrate. The empty string is valid
// and means "use the default".
func (b AudioBitrate) Valid() bool {
	if b == "" {
		return true
	}
	for _, v := range AudioBitrates {
		if b == v {
			return true
		}
	}
	return false
}

// OrDefault resolves the empty string to DefaultAudioBitrate.
func (b AudioBitrate) OrDefault() AudioBitrate {
	if b == "" {
		return DefaultAudioBitrate
	}
	return b
}

// ParseAudioBitrate validates a user-supplied bitrate.
func ParseAudioBitrate(s string) (AudioBitrate, error) {
	b := AudioBitrate(s)
	if !b.Valid() {
		names := make([]string, len(AudioBitrates))
		for i, v := range AudioBitrates {
			names[i] = string(v)
		}
		return "", fmt.Errorf("unknown audio_bitrate %q (want one of %s, or empty for the default)",
			s, strings.Join(names, ", "))
	}
	return b, nil
}

// Profile is a server-level, named recipe for re-encoding a video: a
// codec, the source's own frame rate held constant, a raw CRF, and an AAC
// audio bitrate. Dimensions and orientation are never touched — there is
// no scaling, cropping or filter field, on purpose (see the package doc).
//
// Codec, CRF and AudioBitrate are stored *defaults*: the maintainer's own
// stated workflow is adjusting quality/bitrate up or down based on a
// particular file's content, so a caller applying a profile may override
// them for one run without editing the saved profile — that override lives
// with the apply action, not here. Codec is not currently overridable at
// apply time the way the other two are: switching codec mid-run has no
// "adjust for this file" motivation the way CRF does, and a profile that
// changes codec depending on the file it happens to be applied to is a
// confusing thing to have shipped a file with.
type Profile struct {
	ID           string
	Name         string
	Codec        Codec
	CRF          int
	AudioBitrate AudioBitrate
	CreatedAt    int64 // unix seconds
	UpdatedAt    int64 // unix seconds
}

// ErrNameRequired is returned by Validate when Name is empty or whitespace.
var ErrNameRequired = errors.New("encodeprofile: name is required")

// Validate checks Name, Codec, CRF and AudioBitrate. Codec/AudioBitrate
// keep the "empty means use the default" convention; CRF does not — it is
// always an explicit number now, so 0 is a real (if extreme) request
// rather than "unset", and Validate only enforces ffmpeg's own bounds via
// ValidateCRF.
func (p Profile) Validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return ErrNameRequired
	}
	if _, err := ParseCodec(string(p.Codec)); err != nil {
		return err
	}
	if err := ValidateCRF(p.CRF); err != nil {
		return err
	}
	if _, err := ParseAudioBitrate(string(p.AudioBitrate)); err != nil {
		return err
	}
	return nil
}

// Args renders the ffmpeg video/audio encode arguments p calls for.
//
// ⚠️ This does NOT extend internal/hls.Options.EncodeArgs, though an
// earlier draft asked for exactly that if it could be done cleanly — it
// was tried and rejected; see the rationale doc this package points at.
// The two recipes share almost no surface: EncodeArgs always fits the
// picture inside a resolution ceiling and never upscales (this never
// scales at all — dimensions are preserved by construction, there is no
// filter here to add one to); EncodeArgs hardcodes a fixed x264 preset
// chosen for encode speed ahead of a live viewer, while a profile is
// applied once to a file that is being kept, so a slower, better-
// compression preset is the right default instead; and EncodeArgs forces a
// keyframe at every HLS segment boundary, which has no meaning for a
// whole-file encode. Threading all of that through one function's
// parameters would turn EncodeArgs into exactly the "ffmpeg argument box"
// the package doc rules out — the one knob (-preset) it deliberately does
// not expose today would become five.
//
// Constant frame rate at the source's own rate needs no explicit -r: ffmpeg's
// -fps_mode cfr duplicates or drops frames to hold the stream's own declared
// rate constant without being told what that rate is, which is what "same fps
// as source" asks for without this package ever having to probe one.
//
// -tag:v hvc1 is not decorative, and is only ever emitted for h265: ffmpeg's
// mp4 muxer tags HEVC as "hev1" by default, which QuickTime, Safari and
// every Apple client this product's own native app targets refuse to
// play — "hvc1" is the tag Apple's own decoders actually look for. An
// HEVC file this cutter produced would be playable everywhere the product
// already tests (a browser via direct-play) and silently refuse on the
// one platform the feature was built to reduce library size for. Found
// while writing this package, not predicted by any plan; recorded in the
// rationale doc. h264 needs no such tag — ffmpeg's own default
// ("avc1") is already what every player, including this cutter's Apple
// target, expects, which is exactly why h264 remains on offer at all: it
// is the compatibility choice.
func (p Profile) Args() []string {
	return Args(p.Codec, p.CRF, p.AudioBitrate)
}

// Args renders the same recipe as Profile.Args, for a caller that has a
// codec/CRF/audio bitrate to encode with but no stored Profile to hang
// them on — internal/smartcut's re-encoded head/tail segments, which must
// target the *source's* own codec (via CodecFromFFprobeName) rather than
// whatever codec the chosen profile itself names. See Profile.Args' own
// doc comment for the -tag:v hvc1 and -fps_mode reasoning; both apply
// identically here.
func Args(codec Codec, crf int, audio AudioBitrate) []string {
	codec = codec.OrDefault()
	args := []string{
		"-c:v", codec.encoderName(),
		// A fixed, unexposed preset — the same "one knob that works beats
		// two that argue" argument internal/hls/args.go makes for veryfast,
		// applied in the opposite direction: this runs once against a file
		// being kept, not once per second against a live viewer, so a
		// slower preset buying better compression at the same CRF is the
		// right default rather than a speed/quality tradeoff worth
		// exposing. One preset name for both codecs: x264 and x265 share
		// the same ultrafast..placebo scale and "medium" is each one's own
		// default, so there is nothing codec-specific to pick here either.
		"-preset", "medium",
		"-crf", strconv.Itoa(crf),
		"-pix_fmt", "yuv420p",
	}
	if codec == CodecH265 {
		args = append(args, "-tag:v", "hvc1")
	}
	args = append(args,
		"-fps_mode", "cfr",
		"-c:a", "aac", "-b:a", string(audio.OrDefault()),
	)
	return args
}
