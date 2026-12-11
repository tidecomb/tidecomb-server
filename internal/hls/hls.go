// Package hls serves a video as HLS segments produced on demand, as a
// fallback for a browser that could not play the file directly.
//
// It exists because Firefox plays a large part of a real library not at
// all: 47.2% of the maintainer's 6,939 videos need a genuine video
// re-encode, and another 1.5% fail on the container or the audio track
// alone. Direct play (internal/server.handleStream, plain
// http.ServeContent over Range) stays exactly as it is and remains the
// path every working client takes; nothing here is reached until a
// specific file has already failed on a specific client. See
// TC-0083.
//
// # Why segments, and not a whole file
//
// Two simpler designs were ruled out by product constraint before any of
// this was written, and neither is worth revisiting:
//
//   - **Transcode to a cache file, then serve it.** A remux is the same
//     size as its source, so caching an 8 GB film writes 8 GB. SSD write
//     lifespan is finite and this server's stated position is low hardware
//     requirements.
//   - **Hold the transcode in memory.** Concurrency is low, but one file
//     can be several GB, and exhausting memory on an ordinary machine is a
//     product failure.
//
// What is left is a live pipe — which cannot seek, killing the scrub bar
// for the whole viewing — or segmentation. A segment is a few seconds of
// media, single-digit MB, produced just ahead of the playhead and deleted
// behind it, so **peak cost is bounded by the window and not by the
// file**: a 200 MB clip and an 8 GB film cost the same. That property, not
// codec fashion, is why Plex and Jellyfin segment too.
//
// # How a seek works
//
// The playlist is synthetic (see playlist.go): it is computed from the
// duration already in the index, so the player is handed the whole
// timeline immediately and no ffmpeg runs to produce it. A request for a
// segment outside what the current ffmpeg is producing stops that process
// and starts a new one seeked to exactly that segment. Seeking is
// therefore not a special case bolted on — it is the same restart the
// window throttle already performs.
//
// # MPEG-TS, not fragmented MP4
//
// Segments are MPEG-TS. Safari plays TS natively with no library at all,
// and hls.js's TS demuxer is by far its best-trodden path. TS cannot carry
// VP9, AV1, Opus or FLAC — but nothing here ever needs it to, because
// anything not on the stream-copy lists below is re-encoded to H.264/AAC,
// which is what a fallback for a browser that failed should produce.
package hls

// Action is what has to happen to one elementary stream, mirroring
// internal/convert.Action. It is a separate type rather than a shared one
// because the two answer different questions — convert asks "what can this
// container carry", this asks "what will the browser that just failed
// actually decode" — and a shared vocabulary would invite reusing
// convert's policy tables, which would be wrong in both directions.
type Action string

const (
	// Copy stream-copies the track into the segment: no encoding at all.
	Copy Action = "copy"
	// Encode re-encodes the track.
	Encode Action = "encode"
	// Drop omits the track, used when a file has no stream of that kind.
	Drop Action = "drop"
)

// Plan is the decision for one file's two streams.
type Plan struct {
	Video Action
	Audio Action
}

// Lossless reports whether the plan touches no sample data at all — the
// container-only failure class, where the fallback costs a demux and a
// remux and no encoder ever runs.
func (p Plan) Lossless() bool { return p.Video != Encode && p.Audio != Encode }

// EncodesVideo reports whether this plan runs a real video encode, which is
// the only expensive thing this package does.
//
// It exists so admission can price a session instead of counting it. A
// video re-encode costs roughly a core; copying the picture and re-encoding
// only the audio costs a rounding error, and copying both costs a demux and
// a remux — about what direct play already costs. Treating those as equal
// is what made "the server is already transcoding as many videos as it can"
// the answer to someone asking for a file that needs no transcoding at all.
func (p Plan) EncodesVideo() bool { return p.Video == Encode }

// copyVideo is the video codecs that stream-copy into a segment.
//
// It has exactly one entry, and the omission that matters is HEVC. MPEG-TS
// can carry HEVC perfectly well, so a container-shaped reading of this
// table would list it — but the question here is not what TS accepts, it
// is what the browser in front of us will decode, and **this code only
// ever runs for a file that already failed on that browser**. Copying HEVC
// through would faithfully reproduce the failure that sent the client
// here. The same argument excludes every other codec: if direct play could
// not decode it, neither can a stream copy of it.
//
// H.264 is the exception because the failure it arrives with is almost
// always the container around it, not the picture: the whole container-only
// class in the real library is H.264 in .mkv, .flv or .avi. The TS muxer
// applies the h264_mp4toannexb bitstream filter itself, so no explicit
// filter is needed for the copy to be valid.
//
// "Almost always" is not "always": High 10 and 4:2:2/4:4:4 H.264 fail on the
// picture. WithPixFmt sends those to the encoder, and WithRotation does the
// same for a rotated phone video.
//
// ⚠️ That last sentence used to end "so no explicit filter is needed" and
// was read as "so the copy is always valid", which is false: copying H.264
// out of an **AVI** produced a picture-less segment until args() started
// passing -fflags +genpts. The bitstream is fine; the timestamps are not.
// See the comment there before touching either.
var copyVideo = map[string]bool{"h264": true}

// copyAudio is the audio codecs that stream-copy into a segment: the
// intersection of "MPEG-TS can carry it" and "every browser decodes it".
//
// AC-3 and E-AC-3 are deliberately absent even though TS carries both.
// They are the entire audio failure class — Firefox has never decoded
// either — so copying them through would again reproduce the failure.
// Opus and FLAC are absent for the opposite reason: browsers decode them,
// but MPEG-TS has no mapping for them at all.
var copyAudio = map[string]bool{"aac": true, "mp3": true}

// WithRotation adjusts a plan for a video that carries a display rotation
// (degrees, as ffprobe reports it; a phone held upright writes one rather than
// turning the pixels). MPEG-TS has nowhere to store a rotation, so a copied
// video would be sent sideways: it has to be re-encoded, which applies the
// rotation to the pixels. A plan that drops or already encodes the video is
// unchanged.
func (p Plan) WithRotation(degrees int) Plan {
	if degrees%360 != 0 && p.Video == Copy {
		p.Video = Encode
	}
	return p
}

// WithPixFmt adjusts a plan for a video whose pixel format is not 8-bit 4:2:0
// (ffprobe's pix_fmt, e.g. "yuv420p10le", "yuv422p", "yuv444p"). A copy keeps
// the picture exactly as the source has it, and a High 10 or 4:2:2/4:4:4 H.264
// stream is one most devices and browsers cannot show (a Roku plays it black
// while reporting "playing"). The reasoning behind copyVideo, that an H.264 file
// here failed on its container and not its picture, holds only for 8-bit 4:2:0,
// so anything else becomes an encode, which args() writes as High profile
// yuv420p. An empty or "unknown" format keeps the copy (nothing is known to be
// wrong), as does a plan that drops or already encodes the video.
func (p Plan) WithPixFmt(pixFmt string) Plan {
	if p.Video == Copy && !eightBit420(pixFmt) {
		p.Video = Encode
	}
	return p
}

// eightBit420 reports whether a pix_fmt is safe to copy: 8-bit 4:2:0 (the
// "yuvj" variant is the same samples with full-range flagged), or not known.
func eightBit420(pixFmt string) bool {
	switch pixFmt {
	case "", "unknown", "yuv420p", "yuvj420p":
		return true
	}
	return false
}

// PlanFor decides how to produce segments for a file carrying the given
// codecs, as reported by ffprobe and stored in the index
// (search.Result.VideoCodec / AudioCodec). Either may be empty, meaning
// the file has no stream of that kind — or, for the 54 zero-byte files the
// stage 1 survey turned up, that nothing could be extracted from it.
//
// Unknown codecs re-encode rather than refuse, which is the opposite of
// internal/convert.PlanFor's policy and deliberately so. convert rewrites
// the user's own file in place, so refusing an unrecognized codec protects
// something irreplaceable; here the output is a throwaway segment and the
// caller has already established that direct play does not work, so the
// worst an unnecessary re-encode costs is CPU. Refusing would leave the
// user with the silent spinner this feature exists to remove.
//
// A pure function, so the whole matrix is testable without ffmpeg.
func PlanFor(videoCodec, audioCodec string) Plan {
	p := Plan{Video: Encode, Audio: Encode}
	switch {
	case videoCodec == "":
		p.Video = Drop
	case copyVideo[videoCodec]:
		p.Video = Copy
	}
	switch {
	case audioCodec == "":
		p.Audio = Drop
	case copyAudio[audioCodec]:
		p.Audio = Copy
	}
	return p
}
