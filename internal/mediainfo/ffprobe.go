// Package mediainfo extracts technical metadata (resolution, duration,
// codecs, bitrate) by shelling out to ffprobe.
package mediainfo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// maxToolMessage bounds how much of a tool's stderr is kept. These strings
// are persisted per file and shown in the dashboard, and a tool having a bad
// day can produce a great deal of them.
const maxToolMessage = 300

// toolMessage renders a failed exec as a one-line explanation: the tool's own
// stderr when it said something, else the exec error. Same shape as
// tagwrite's kid3-cli handling.
func toolMessage(stderr string, err error) string {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return err.Error()
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > maxToolMessage {
		msg = msg[:maxToolMessage] + "…"
	}
	return msg
}

// Tech is the technical metadata for one media file. Zero values mean
// the property could not be determined.
type Tech struct {
	Duration   float64 // seconds
	Width      int
	Height     int
	VideoCodec string
	// VideoFormat is the first real video stream's pixel format and colour
	// signalling, as ffprobe names them. Something that re-encodes part of
	// a stream it then joins to the original (internal/smartcut) must
	// match them: a stream can't change bit depth mid-track, and mismatched
	// colour tags render the re-encoded part in different colours.
	VideoFormat VideoFormat
	// VideoProfile and VideoLevel are the first real video stream's codec
	// profile ("High 10", "Main") and level as ffprobe reports them (120 is
	// HEVC 4.0, 41 is H.264 4.1); "" and 0 when the stream has none or ffprobe
	// says "unknown" / -99. FrameRate is its average rate in frames/second, 0
	// when unknown. All three are for display and explanation (the index keeps
	// them in the video subdocument); nothing here decides playback.
	VideoProfile string
	VideoLevel   int
	FrameRate    float64
	AudioCodec   string
	Bitrate      int64 // bits/second, whole file
	SampleRate   int   // Hz, first audio stream
	Channels     int   // first audio stream
	// Tags are the file's descriptive tags with lower-cased keys (ID3 for
	// mp3, Vorbis comments for flac/ogg, ilst for mp4). Container-level
	// tags, plus the first audio stream's tags for the keys the container
	// does not carry — Ogg and Opus keep their Vorbis comments on the
	// stream. See parseProbe for why the container wins ties.
	Tags map[string]string
	// Chapters are the file's chapter marks in file order (empty when
	// none). ffprobe normalizes Nero (chpl) and QuickTime text-track
	// chapters into the same list.
	Chapters []Chapter
	// Subtitles are the file's subtitle streams in file order (empty when
	// none). Reported because writing a transcript into a file has to be
	// able to tell a track this server wrote from one the user supplied —
	// their subtitles are their data and must never be replaced. See
	// internal/subwrite.
	Subtitles []SubtitleStream
	// CoverStreamIndex is the ffprobe stream index of a video-type stream
	// flagged disposition.attached_pic — a still-image "cover" a
	// camera/app/tagger embedded in the container, as opposed to the
	// file's real video track. nil means no such stream. Only meaningful
	// for a genuine video file; for an audio file with embedded artwork,
	// the artwork *is* the only video-type stream ffprobe reports, so
	// there is nothing to disambiguate — see AudioMeta.HasCover
	// (internal/scan/metadata.go) rather than this field.
	CoverStreamIndex *int
	// VideoStreamCount is how many video-type streams ffprobe reports in
	// total, in-band tracks and any attached_pic cover alike. It exists
	// for a caller that maps every input stream through unchanged
	// (`-map 0`) and appends a new video-type stream after them
	// (internal/thumbembed): the appended stream's own position within
	// ffmpeg's output *video*-stream group ("v:N") is this count, less one
	// for each pre-existing video stream the caller also drops via a
	// negative map. Naming that position as a bare "v:1" is only ever
	// correct for a file with exactly one pre-existing video stream and no
	// dropped cover — this field is what makes it correct in general.
	VideoStreamCount int
	// AudioCodecs is the codec of every audio stream in file order;
	// AudioCodec above is always its first entry. Exists so a remux that
	// maps only the first audio stream can say what it drops
	// (convert.Plan.WithAudioStreams) — an .mkv's second-language track,
	// or a device .mov's spatial-audio companion.
	AudioCodecs []string
	// Streams is every stream in file order, with just enough identity to
	// name it in one line (Stream.Line) — what a writer prints to say which
	// streams it keeps and which it drops.
	Streams []Stream
	// Rotation is the real video track's own display rotation in degrees,
	// exactly as ffprobe reports it (a signed multiple of 90: 0, ±90,
	// ±180, ±270) — the "Display Matrix" side data a phone camera writes
	// when it does not physically rotate the encoded pixels, or the older
	// `rotate` stream tag on files that predate side data. Width/Height
	// above are always the *coded* (sensor) dimensions and are never
	// adjusted for this: a consumer that needs the frame as it is
	// actually displayed — e.g. cropping against what ffmpeg's own
	// autorotate decodes before any `-vf` filter runs — must swap them
	// itself when Rotation%180 != 0. 0 for a file that carries none.
	Rotation int
}

// SubtitleStream is one subtitle track as ffprobe reports it.
//
// Handler is the mov 'hdlr' name, which is how a track's origin is
// identified: ffmpeg writes "SubtitleHandler" by default, and
// internal/subwrite writes its own marker instead. Language is the mov
// language tag ("eng", "und"), empty when the container carries none.
type SubtitleStream struct {
	Index    int
	Codec    string
	Language string
	Handler  string
}

// Chapter is one chapter mark: a start (and optional end) offset in
// seconds and an optional human title.
type Chapter struct {
	Start float64 // seconds
	End   float64 // seconds (0 when unknown)
	Title string
}

// Available reports whether ffprobe can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffprobe")
	return err == nil
}

type probeOutput struct {
	Format struct {
		Duration string            `json:"duration"`
		BitRate  string            `json:"bit_rate"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
	Streams  []probeStream `json:"streams"`
	Chapters []struct {
		StartTime string            `json:"start_time"`
		EndTime   string            `json:"end_time"`
		Tags      map[string]string `json:"tags"`
	} `json:"chapters"`
}

// probeStream is named (rather than anonymous, like probeOutput's other
// nested shapes) so streamRotation below can take one as a parameter.
type probeStream struct {
	Index      int               `json:"index"`
	CodecType  string            `json:"codec_type"`
	CodecName  string            `json:"codec_name"`
	CodecTag   string            `json:"codec_tag_string"`
	Layout     string            `json:"channel_layout"`
	Width      int               `json:"width"`
	Height     int               `json:"height"`
	SampleRate string            `json:"sample_rate"`
	Channels   int               `json:"channels"`
	Tags       map[string]string `json:"tags"`

	Profile        string `json:"profile"`
	Level          int    `json:"level"`
	AvgFrameRate   string `json:"avg_frame_rate"`
	PixFmt         string `json:"pix_fmt"`
	ColorRange     string `json:"color_range"`
	ColorSpace     string `json:"color_space"`
	ColorTransfer  string `json:"color_transfer"`
	ColorPrimaries string `json:"color_primaries"`
	// Disposition.AttachedPic flags a still-image "cover" stream —
	// ffprobe returns it for free under -show_streams, so capturing it
	// costs nothing extra.
	Disposition struct {
		AttachedPic int `json:"attached_pic"`
		// Set beside it on an MP4's chapter pictures.
		TimedThumbnails int `json:"timed_thumbnails"`
	} `json:"disposition"`
	// SideDataList carries "Display Matrix" among other things ffprobe
	// reports per stream; only its decoded `rotation` field is of
	// interest here; see streamRotation.
	SideDataList []struct {
		Rotation *int `json:"rotation"`
	} `json:"side_data_list"`
}

// VideoFormat is a video stream's pixel format and colour signalling, in
// ffprobe's (and ffmpeg's option) vocabulary; "" or "unknown" means unset.
type VideoFormat struct {
	PixFmt    string // e.g. "yuv420p10le"
	Range     string // "tv" / "pc"
	Space     string // matrix coefficients, e.g. "bt2020nc"
	Transfer  string // e.g. "arib-std-b67" (HLG), "smpte2084" (PQ)
	Primaries string // e.g. "bt2020"
}

// streamRotation reads a video stream's display rotation: the modern
// "Display Matrix" side data ffprobe decodes into a friendly `rotation`
// field (present only on the side-data entry that carries a matrix — most
// don't), or, for older files, the `rotate` stream tag. Side data wins
// when both happen to be present. 0 (no rotation) when neither is.
func streamRotation(s probeStream) int {
	for _, sd := range s.SideDataList {
		if sd.Rotation != nil {
			return *sd.Rotation
		}
	}
	if v, err := strconv.Atoi(s.Tags["rotate"]); err == nil {
		return v
	}
	return 0
}

// Probe runs ffprobe on path at normal priority — the right choice for a
// one-off, interactive lookup (an upload, a refresh of one file) where
// something is waiting on the answer. A bulk pass over many files should use
// ProbeNice instead; see its doc comment for why.
//
// The log level is "error", not "quiet": when ffprobe rejects a file its one
// line of stderr ("Invalid data found when processing input") is the only
// explanation anyone gets, and silencing it leaves callers holding a bare
// "exit status 1". The scan pipeline records that text against the file so a
// user can tell a corrupt download from a missing codec.
func Probe(path string) (*Tech, error) {
	return probe(context.Background(), path, 0)
}

// ProbeNice is Probe with the exec niced to niceLevel (e.g. nice.BatchLevel()
// from a scan pass), the same courtesy every other heavy subprocess in this
// codebase already gets via nice.CommandContext — see internal/nice's doc
// comment. ffprobe itself is quick, but a library scan calls this from
// several workers at once (internal/scan's MetaOptions.Workers, default 8),
// and that many concurrent un-niced processes can still take enough of a
// machine's cores to slow this server's own request handling, including a
// video byte-range read it is serving at the same time.
func ProbeNice(ctx context.Context, path string, niceLevel int) (*Tech, error) {
	return probe(ctx, path, niceLevel)
}

func probe(ctx context.Context, path string, niceLevel int) (*Tech, error) {
	cmd := nice.CommandContextAt(ctx, niceLevel, "ffprobe",
		"-v", "error",
		"-print_format", "json",
		"-show_format", "-show_streams", "-show_chapters",
		path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %s", path, toolMessage(stderr.String(), err))
	}
	t, err := parseProbe(out)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// parseProbe decodes ffprobe's JSON into Tech. Split from Probe so the
// mapping is unit-testable without invoking ffprobe.
func parseProbe(out []byte) (*Tech, error) {
	var p probeOutput
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("parsing ffprobe output: %w", err)
	}
	t := &Tech{Tags: make(map[string]string, len(p.Format.Tags))}
	t.Duration, _ = strconv.ParseFloat(p.Format.Duration, 64)
	t.Bitrate, _ = strconv.ParseInt(p.Format.BitRate, 10, 64)
	for k, v := range p.Format.Tags {
		t.Tags[strings.ToLower(k)] = v
	}
	// ⚠️ A video-type stream flagged attached_pic is a still-image cover,
	// not the file's real video — mixing the two up would report a video's
	// resolution/codec as whatever the cover happens to be, which can
	// differ from the real track and (muxer-dependent) is not guaranteed
	// to sort after it. So a cover stream is tracked separately here and
	// only used to fill VideoCodec/Width/Height if the file turns out to
	// have no *other* video stream at all — which is exactly the shape of
	// an audio file with embedded artwork: ffprobe reports that artwork as
	// a "video" stream because there is nothing else it could be, so this
	// fallback is what makes today's audio-cover-art handling work at all.
	var haveRealVideo bool
	var coverCodec string
	var coverWidth, coverHeight int
	var audioTags map[string]string
	ordinals := map[string]int{}
	for _, s := range p.Streams {
		// An MP4/MOV track's title is its udta "name" atom, which ffprobe
		// reports as "name" — "title" is what Matroska and the rest use.
		title := s.Tags["title"]
		if title == "" {
			title = s.Tags["name"]
		}
		t.Streams = append(t.Streams, Stream{
			Type: s.CodecType, Ordinal: ordinals[s.CodecType],
			Codec: s.CodecName, Tag: s.CodecTag, Channels: s.Channels, Layout: s.Layout,
			Width: s.Width, Height: s.Height,
			Language: s.Tags["language"], Title: title, Handler: s.Tags["handler_name"],
			Cover:           s.Disposition.AttachedPic == 1,
			ChapterPictures: s.Disposition.TimedThumbnails == 1,
		})
		ordinals[s.CodecType]++
		switch s.CodecType {
		case "video":
			t.VideoStreamCount++
			if s.Disposition.AttachedPic == 1 {
				if t.CoverStreamIndex == nil {
					coverCodec, coverWidth, coverHeight = s.CodecName, s.Width, s.Height
					idx := s.Index
					t.CoverStreamIndex = &idx
				}
				continue
			}
			if !haveRealVideo {
				t.VideoCodec = s.CodecName
				t.VideoFormat = VideoFormat{PixFmt: s.PixFmt, Range: s.ColorRange,
					Space: s.ColorSpace, Transfer: s.ColorTransfer, Primaries: s.ColorPrimaries}
				if s.Profile != "unknown" {
					t.VideoProfile = s.Profile
				}
				if s.Level > 0 {
					t.VideoLevel = s.Level
				}
				t.FrameRate = parseFrameRate(s.AvgFrameRate)
				t.Width, t.Height = s.Width, s.Height
				t.Rotation = streamRotation(s)
				haveRealVideo = true
			}
		case "audio":
			t.AudioCodecs = append(t.AudioCodecs, s.CodecName)
			if t.AudioCodec == "" {
				t.AudioCodec = s.CodecName
				t.SampleRate, _ = strconv.Atoi(s.SampleRate)
				t.Channels = s.Channels
				audioTags = s.Tags
			}
		case "subtitle":
			t.Subtitles = append(t.Subtitles, SubtitleStream{
				Index:    s.Index,
				Codec:    s.CodecName,
				Language: s.Tags["language"],
				Handler:  s.Tags["handler_name"],
			})
		}
	}
	if !haveRealVideo && t.CoverStreamIndex != nil {
		t.VideoCodec = coverCodec
		t.Width, t.Height = coverWidth, coverHeight
	}
	// Ogg and Opus carry their Vorbis comments on the audio stream, not the
	// container, so ffprobe reports nothing under "format" for them and an
	// .ogg would otherwise look permanently untagged. Fold the first audio
	// stream's tags in as a fallback.
	//
	// Format tags deliberately win, because for Matroska the two levels mean
	// different things: a stream tag there is a *track* title ("English 5.1"),
	// while the file's own title is at the container level. Only filling gaps
	// keeps that case correct, since Matroska always writes the descriptive
	// tags at container level.
	for k, v := range audioTags {
		if k = strings.ToLower(k); t.Tags[k] == "" {
			t.Tags[k] = v
		}
	}
	for _, c := range p.Chapters {
		start, _ := strconv.ParseFloat(c.StartTime, 64)
		end, _ := strconv.ParseFloat(c.EndTime, 64)
		t.Chapters = append(t.Chapters, Chapter{
			Start: start, End: end, Title: c.Tags["title"],
		})
	}
	return t, nil
}

// parseFrameRate reads ffprobe's rational frame rate ("30000/1001"); 0 for a
// missing, zero-denominator or non-positive value.
func parseFrameRate(r string) float64 {
	num, den, ok := strings.Cut(r, "/")
	if !ok {
		return 0
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return 0
	}
	return n / d
}

var bitDepthSuffix = regexp.MustCompile(`(\d+)(le|be)$`)

// BitDepth is the per-component bit depth an ffprobe pix_fmt names: 10 for
// "yuv420p10le" and "p010le", 8 for "yuv420p", "nv12" or "rgb24". 0 for an empty
// or "unknown" format. Derived rather than asked of ffprobe because
// bits_per_raw_sample is absent for many streams, and the pixel format always
// names the depth the decoder outputs.
func BitDepth(pixFmt string) int {
	if pixFmt == "" || pixFmt == "unknown" {
		return 0
	}
	if m := bitDepthSuffix.FindStringSubmatch(pixFmt); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch n {
		case 9, 10, 12, 14, 16:
			return n
		case 48, 64: // rgb48le, rgba64le: three or four 16-bit components
			return 16
		}
	}
	switch pixFmt {
	case "p010le", "p010be", "p210le", "p410le":
		return 10
	case "p012le", "p012be":
		return 12
	case "p016le", "p016be", "p216le", "p416le":
		return 16
	}
	return 8
}
