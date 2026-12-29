// Package tagnormalize puts an MP4's descriptive tags into the one form that
// kid3 (internal/tagwrite) can edit and internal/mp4tags reads: iTunes-style
// named atoms (©nam …) in moov/udta/meta.
//
// Some files made with ffmpeg keep them there under a QuickTime 'mdta' handler,
// in an ilst indexed through a 'keys' table. Such a file appears to have no
// tags, and an edit of it is a silent no-op (TC-0001).
//
// A scan does this without being asked, so nothing may be lost by it (TC-0255).
// Normalize therefore only rewrites the movie header of a copy
// (mp4tags.StandardizeTags) and runs neither ffmpeg nor kid3: an ffmpeg remux
// drops every key it has no atom for, and for a .mov it writes no tag box at
// all, which leaves the file as uneditable as before. The other two do need a
// new container, for files whose own one TagLib cannot write to, and carry the
// original's metadata into it (mp4tags.CarryMetadata). They run only after a
// tag write has failed.
//
// All of them copy the whole file, so they are heavier than an in-place edit.
package tagnormalize

import (
	"context"
	"os/exec"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// Available reports whether ffmpeg, which Canonicalize and Recreate need, can
// be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// NeedsNormalize reports whether path uses a QuickTime 'mdta'-handler meta
// box — either the pure keys form (FormatKeys) or a hybrid that also carries
// named atoms (FormatHybrid). Older TagLib silently refuses to write either.
// Files already in the iTunes form (or with no metadata) return false.
func NeedsNormalize(path string) (bool, error) {
	format, err := mp4tags.MetaFormat(path)
	if err != nil {
		return false, err
	}
	return format == mp4tags.FormatKeys || format == mp4tags.FormatHybrid, nil
}

// Normalize rewrites the tags of an 'mdta'-handler MP4 as standard iTunes ones
// (handler 'mdir'). It is a no-op (changed=false, nil) when the file is already
// standard or has no metadata. The original is replaced atomically, and left
// untouched on any failure.
func Normalize(path string) (changed bool, err error) {
	if need, err := NeedsNormalize(path); err != nil || !need {
		return false, err
	}
	if err := tagwrite.OnCopy(path, mp4tags.StandardizeTags); err != nil {
		return false, err
	}
	return true, nil
}

// Canonicalize rewrites a file that already reads as standard iTunes ('mdir')
// but that the local TagLib/kid3 nonetheless cannot edit in place — some old
// ffmpeg containers (e.g. encoder "Lavf53…") are read by this project's parser
// and by newer TagLib yet rejected by older TagLib, so a kid3 write is a silent
// no-op. An ffmpeg remux re-lays the container into a form every TagLib accepts,
// and the tag box is built anew around the original's tags.
//
// It only acts on files that read as FormatITunes; anything else returns
// changed=false.
func Canonicalize(path string) (changed bool, err error) {
	return relay(path, mp4tags.FormatITunes, "", mp4tags.StandardizeTags)
}

// Recreate handles a file with no metadata box at all (FormatNone) — common
// for a camera-native .MOV with no moov/udta/meta box. TagLib cannot create
// that box structure from scratch on some containers (observed on Canon .MOV
// footage carrying no metadata at all), so a write silently no-ops. The remux
// gives the file an empty standard box.
//
// Only ffmpeg's mp4 muxer writes that box; its mov one does not. A .mov keeps
// its name, and every mov-capable reader (including ffprobe) opens the result,
// since MP4 and MOV share the same ISO base media box format.
//
// It only acts on files that read as FormatNone; anything else returns
// changed=false.
func Recreate(path string) (changed bool, err error) {
	return relay(path, mp4tags.FormatNone, "mp4", nil)
}

// relay stream-copies a file of the given tag format into a new container,
// carries its metadata over, runs then on the copy and replaces the original
// atomically. On any failure the original is left untouched. An empty muxer
// means the one for the file's extension.
func relay(path string, only mp4tags.Format, muxer string, then func(tmp string) error) (changed bool, err error) {
	format, err := mp4tags.MetaFormat(path)
	if err != nil || format != only {
		return false, err
	}
	maps, err := mp4tags.MapAll(path)
	if err != nil {
		return false, err
	}
	err = remux.Run(context.Background(), remux.Spec{
		Src:    path,
		Label:  "metadata",
		Prefix: "tagnorm",
		Format: muxer,
		// No +faststart: CarryMetadata puts moov first.
		Args: append(maps, "-map_metadata", "0", "-c", "copy"),
		Fixup: func(tmp string) error {
			if err := mp4tags.CarryMetadata(path, tmp); err != nil || then == nil {
				return err
			}
			return then(tmp)
		},
	})
	return err == nil, err
}
