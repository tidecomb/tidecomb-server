package convert

import "github.com/tidecomb/tidecomb-server/internal/mediainfo"

// EncodeFates decides, per stream, what an encode does with it: the first
// real video stream and every decodable audio stream are re-encoded, covers
// are copied, text subtitles become mov_text (a copy when they already are), and whatever
// no MP4 can hold is dropped with the reason — an audio stream ffmpeg
// cannot decode, a bitmap subtitle, any further video stream, and data or
// attachment streams (timecode, Apple per-frame metadata, fonts). Pure, so
// the server's plan can run it over streams rebuilt from the index
// (internal/server's indexedStreams) and say the same thing before
// anything runs that the apply prints afterwards. internal/smartcut starts
// from the same decision, so an encode and a frame-exact cut keep and drop
// the same streams.
func EncodeFates(streams []mediainfo.Stream) []mediainfo.StreamFate {
	fates := make([]mediainfo.StreamFate, 0, len(streams))
	videoTaken := false
	for _, st := range streams {
		f := mediainfo.StreamFate{Stream: st, Fate: mediainfo.FateDropped}
		switch st.Type {
		case "video":
			switch {
			case st.Cover && !st.ChapterPictures:
				f.Fate = mediainfo.FateCopy
			case !st.Cover && !videoTaken:
				f.Fate, videoTaken = mediainfo.FateEncode, true
			}
		case "audio":
			if Undecodable(st.Codec) {
				f.Why = "ffmpeg cannot decode it, so no MP4 can carry it"
			} else {
				f.Fate = mediainfo.FateEncode
			}
		case "subtitle":
			switch {
			case mediainfo.IsBitmapSubtitleCodec(st.Codec):
				f.Why = "an MP4 cannot carry a picture-based subtitle"
			case st.Codec == "mov_text":
				f.Fate = mediainfo.FateCopy
			default:
				f.Fate = mediainfo.FateEncode
			}
		}
		fates = append(fates, f)
	}
	return fates
}
