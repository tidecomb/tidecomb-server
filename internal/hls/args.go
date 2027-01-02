package hls

import (
	"fmt"
	"path/filepath"
	"strconv"
)

// The ceiling a re-encoded picture is fitted inside.
//
// This is not a quality preference, it is what makes the encode path work
// at all.
//
// ⚠️ **Every figure below is from an M4 Mac Mini, which is fast. Read them
// as an upper bound on what this feature achieves, never as a floor.** The
// maintainer's own Linux server is slower, and this ships to machines
// slower again — a Raspberry Pi will not manage the re-encode path at all.
//
// Measured there against a real 3840x2160@60 file from the library: at
// full resolution, x264 veryfast produced 20 seconds of media in 20.97s —
// **0.95x realtime, slower than playback, on the fastest hardware
// available to test**. The window ahead of the playhead is 16 seconds, so
// the viewer drains it and then stalls, over and over, on precisely the
// files this feature exists to rescue. Fitted to 1080p the same 20 seconds
// took 7.80s (2.6x), and the segments came to 18.7 MB instead of 54.1 MB —
// which matters again on the deliberately bad link the fallback is
// verified against. The 1080p HEVC that dominates the real library runs at
// 7.8x untouched.
//
// So the ceiling buys roughly 2.7x of headroom, and slow hardware needs
// every bit of it. It does not make the re-encode path universally
// viable: on a machine some multiple slower than that Mac, 1080p is
// sub-realtime too, and the honest outcome is that such a machine cannot
// offer this fallback for the video class. **Stage 4 owns that** — the
// ceiling and the preset are the two knobs an operator would need, and
// both are constants here precisely so stage 4 decides how they are
// exposed rather than this file guessing.
//
// Note what stays cheap everywhere regardless: the **stream-copy path**
// costs a demux and a remux, so the container-only and audio-only failure
// classes work on hardware that could never re-encode anything. A slow
// machine losing the video class does not lose the whole feature.
//
// It is a ceiling and never an upscale, so anything already at or below
// 1080p is untouched. It applies **only to the re-encode path**: a 4K
// H.264 in a container Firefox cannot demux is still stream-copied at full
// resolution, because that costs nothing to produce and nothing to send.
//
// This is deliberately not the start of an adaptive bitrate ladder, which
// the tracker item rules out: there is one rendition, chosen so the
// encoder can keep ahead of the viewer, not a set of them chosen by
// measuring the network.
// ⚠️ Defaults, not the values in force: Options.ceiling() is what a run
// actually uses, because stage 4 made this an operator knob
// (--transcode-max-height). Lowering it only ever removes work, so it is a
// narrowing in the same sense the settings page uses that word.
const (
	defaultMaxWidth  = 1920
	defaultMaxHeight = 1080
)

// audioBitrate is what a re-encoded audio track is given. The tracks that
// reach the encoder are AC-3 and E-AC-3 film soundtracks downmixed to
// stereo, where 160k AAC is transparent enough that nobody watching a
// fallback rendition will hear it.
const audioBitrate = "160k"

// args builds the ffmpeg command line for a producer run that starts at
// segment index n and carries on to the end of the file (or until the
// window throttle stops it).
//
// The recipe was verified against ffmpeg 8.1 rather than assumed; the
// three parts worth knowing about:
//
//   - **-ss before -i.** Input-side seek, so ffmpeg jumps straight to the
//     requested point instead of decoding the file up to it. That is what
//     makes a seek into the middle of an 8 GB film cost the same as a seek
//     into the middle of a 200 MB one. Omitted entirely for n == 0 so the
//     ordinary "press play" case runs the plainest possible command.
//   - **-output_ts_offset with the mux delay zeroed.** A run seeked to
//     12s would otherwise emit timestamps starting near zero, and the
//     player would stack every restart on top of the file's opening.
//     The offset puts the run back where it belongs on the timeline;
//     -muxdelay/-muxpreload 0 remove the 1.4s initial offset MPEG-TS
//     otherwise applies, which measured as an exact 12.000s start.
//   - **-hls_flags temp_file.** ffmpeg writes each segment as N.ts.tmp and
//     renames it only once complete, which is the entire basis for the
//     session's "the file exists, therefore the segment is finished"
//     rule. Without it a request landing mid-write would serve a truncated
//     segment.
//
// Exactly one video and one audio track are mapped. Choosing among a
// file's several audio tracks is a player feature this fallback does not
// have, and muxing all of them would multiply the encode cost for tracks
// nobody selected. The "?" makes the audio optional so a silent video
// still produces segments rather than failing the whole run.
func (o Options) args(n int) []string {
	start := float64(n) * SegmentDuration
	// -fflags +genpts regenerates presentation timestamps the container
	// failed to provide, and it is not defensive: without it the copy path
	// silently produces a picture-less segment for **10 of the 14 real
	// avi/h264 files in the maintainer's library**.
	//
	// AVI has no PTS/DTS distinction, so H.264 carrying B-frames comes out
	// of it with no usable timestamps and the MPEG-TS muxer refuses the
	// stream outright ("first pts and dts value must be set"). What lands
	// is audio over a 0x0 video track — no error, no missing file, just no
	// picture, which is the hardest kind of failure to notice. Reproducible
	// with plain ffmpeg and no server involved, and reproduced hermetically
	// by TestStreamCopyOutOfAVIKeepsThePicture below.
	//
	// ⚠️ Not a bitstream-filter problem, though it looks like one:
	// h264_mp4toannexb, dump_extra and extract_extradata were each tried
	// against the real files and none of them helped.
	//
	// Applied to every input rather than only to AVI. It generates *missing*
	// timestamps only, so it is inert for the mp4/mkv/flv sources that
	// already carry them — and the alternative, making the plan
	// container-aware, would have cost these files a full re-encode to fix
	// a muxing problem.
	a := []string{"-v", "error", "-fflags", "+genpts"}
	if n > 0 {
		a = append(a, "-ss", strconv.FormatFloat(start, 'f', -1, 64))
	}
	a = append(a, "-i", o.Src, "-map", "0:v:0", "-map", o.AudioMap(), "-sn", "-dn")
	a = append(a, o.EncodeArgs()...)

	a = append(a,
		"-output_ts_offset", strconv.FormatFloat(start, 'f', -1, 64),
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "hls",
		"-hls_time", strconv.FormatFloat(SegmentDuration, 'f', -1, 64),
		"-hls_segment_type", "mpegts",
		// ffmpeg insists on writing a playlist of its own. Nothing reads
		// it — the one the player gets is synthetic (playlist.go) — so it
		// is held to a single entry rather than left to accumulate one
		// line per segment for the length of a film.
		"-hls_list_size", "1",
		"-hls_flags", "temp_file+independent_segments",
		"-start_number", strconv.Itoa(n),
		"-hls_segment_filename", filepath.Join(o.Dir, "%d.ts"),
		filepath.Join(o.Dir, "producer.m3u8"),
	)
	return a
}

// AudioMap selects o.AudioTrack. The "?" lets a silent file through.
func (o Options) AudioMap() string { return fmt.Sprintf("0:a:%d?", o.AudioTrack) }

// EncodeArgs returns the video/audio codec and filter arguments o.Plan
// calls for, fitted inside o.Ceiling() when a real re-encode is needed —
// the recipe shared by args above (the HLS producer's segmented output)
// and internal/server's download-transcode endpoint (a single whole-file
// remux). The two callers differ only in the container and muxer options
// wrapped around this, never in the codec choices themselves: both exist
// to hand a client something it can actually decode, so there is exactly
// one recipe for that, not two that could quietly drift apart.
func (o Options) EncodeArgs() []string {
	ceilW, ceilH := o.Ceiling()
	var a []string

	switch o.Plan.Video {
	case Copy:
		a = append(a, "-c:v", "copy")
	case Drop:
		a = append(a, "-vn")
	default:
		a = append(a,
			"-c:v", "libx264",
			// The window ahead of the playhead is only ~16 seconds of
			// media, so an encoder slower than playback does not merely
			// waste CPU — it drains the buffer and stalls the viewer,
			// which is the failure this whole feature exists to remove.
			// veryfast plus the resolution ceiling below is what keeps
			// this above realtime on real library content on a fast
			// machine; on a slow one it may not be enough at all. See the
			// measurements and the caveat on defaultMaxWidth.
			// ⚠️ Deliberately NOT an operator knob, though stage 2 offered
			// it as one alongside the resolution ceiling. The ceiling is the
			// measured lever — 2.7x — and it costs pixels nobody asked for
			// on a fallback rendition; dropping to ultrafast buys perhaps
			// half that and spends it on artefacts, over legacy source
			// material that is already the worst-looking thing in the
			// library. One knob that works beats two that argue.
			"-preset", "veryfast",
			"-crf", "23",
			// High profile 8-bit 4:2:0 is the format every browser
			// decodes. pix_fmt is not belt-and-braces: the dominant real
			// input is HEVC, and 10-bit HEVC would otherwise encode to
			// H.264 High 10, which no browser plays — reproducing the
			// failure with a re-encode's price tag attached.
			"-profile:v", "high",
			"-pix_fmt", "yuv420p",
			// Fitted inside the ceiling without ever upscaling, the same
			// idiom internal/server's thumbnail render uses: min() on
			// both axes keeps a smaller source at its own size, and
			// force_original_aspect_ratio=decrease is what makes the
			// ceiling bound the long edge rather than the width alone.
			// force_divisible_by keeps the even dimensions H.264 needs.
			//
			// The box is turned for a portrait picture: 1080x1920 is the
			// same work as 1920x1080, and fitting it inside the landscape
			// box would leave 608x1080. iw and ih are the picture as shown:
			// ffmpeg applies a phone's rotation before this filter.
			"-vf", fmt.Sprintf(
				"scale='min(if(gt(ih,iw),%[2]d,%[1]d),iw)':'min(if(gt(ih,iw),%[1]d,%[2]d),ih)'"+
					":force_original_aspect_ratio=decrease:force_divisible_by=2",
				ceilW, ceilH),
			// A keyframe at least every segment length, which is what makes
			// the synthetic playlist's durations exact on the HLS path and
			// lets each segment decode independently; a harmless, ordinary
			// keyframe interval for the download path's single whole file.
			"-force_key_frames", "expr:gte(t,n_forced*"+strconv.FormatFloat(SegmentDuration, 'f', -1, 64)+")",
		)
	}

	switch o.Plan.Audio {
	case Copy:
		a = append(a, "-c:a", "copy")
	case Drop:
		a = append(a, "-an")
	default:
		// Downmixed to stereo rather than carried at the source's channel
		// count: multichannel AAC in MPEG-TS is where browser and hls.js
		// support gets patchy, and a fallback is the wrong place to find
		// that out. Sample rate is left alone, matching internal/convert's
		// own audio encode.
		a = append(a, "-c:a", "aac", "-b:a", audioBitrate, "-ac", "2")
	}

	return a
}
