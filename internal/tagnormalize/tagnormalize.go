// Package tagnormalize converts an MP4's metadata from the QuickTime
// 'keys' representation to standard iTunes-style named ilst atoms.
//
// ffmpeg (encoder "Lavf…") writes descriptive metadata under
// moov/udta/meta with a 'mdta' handler and an integer-indexed ilst resolved
// through a 'keys' table. TagLib/kid3 (internal/tagwrite) and this project's
// own reader (internal/mp4tags) only understand the iTunes named-ilst form
// (©nam …), so such files appear to have no tags and edits against them are
// silent no-ops. Normalizing rewrites the metadata into the iTunes form,
// after which the normal read (mp4tags) and in-place edit (kid3) paths work.
//
// The rewrite is an ffmpeg stream-copy remux to a temp file, then an atomic
// rename over the original — the same mechanism internal/chapterwrite uses.
// ffmpeg's default mov muxer (without -movflags use_metadata_tags) emits the
// iTunes ilst form and owns the key-name mapping, so every field (including
// date and track) carries over. An exiftool per-field copy was rejected: it
// silently dropped the date atom because the Keys source tag name varies by
// ffmpeg version. Like any remux this copies the whole file (I/O-bound, no
// re-encode), so it is heavier than an in-place tag edit — but it only runs
// for keys-format files, which are the ones that cannot be edited otherwise.
//
// keys-format files carry no 'rate' (star-rating) atom — their ratings are
// path-derived — so ffmpeg dropping 'rate' on remux loses nothing here.
// See TC-0001.
package tagnormalize

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// Available reports whether ffmpeg can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// NeedsNormalize reports whether path uses a QuickTime 'mdta'-handler meta
// box — either the pure keys form (FormatKeys) or a hybrid that also carries
// named atoms (FormatHybrid) — and would therefore benefit from
// normalization. Both are written to a standard 'mdir' handler so that any
// TagLib/kid3 version can edit them in place; older TagLib silently refuses
// to write an 'mdta'-handler file even when it holds named atoms. Files
// already in the iTunes form (or with no metadata) return false.
func NeedsNormalize(path string) (bool, error) {
	format, err := mp4tags.MetaFormat(path)
	if err != nil {
		return false, err
	}
	return format == mp4tags.FormatKeys || format == mp4tags.FormatHybrid, nil
}

// Normalize rewrites an 'mdta'-handler MP4 into standard iTunes-style tags
// (handler 'mdir'). It is a no-op (changed=false, nil) when the file is
// already standard or has no metadata. On success the original is replaced
// atomically; on any failure the original is left untouched.
//
// A pure keys file has no named atoms, so ffmpeg's remux (which re-derives
// the tags from the keys table) is the only available source and is trusted.
// A hybrid file already carries authoritative named atoms that mp4tags reads;
// those are captured first and re-applied to the remuxed file, so ffmpeg
// cannot bake in wrong values re-derived from a confused keys table, and the
// star rating the mov muxer drops is preserved. Restoring them needs kid3-cli;
// if it is unavailable, the hybrid is left untouched (still readable).
func Normalize(path string) (changed bool, err error) {
	format, err := mp4tags.MetaFormat(path)
	if err != nil {
		return false, err
	}
	if format != mp4tags.FormatKeys && format != mp4tags.FormatHybrid {
		return false, nil
	}

	var before *mp4tags.Tags
	if format == mp4tags.FormatHybrid {
		if !tagwrite.Available() {
			return false, nil // cannot safely restore the named atoms; leave as-is
		}
		if before, err = mp4tags.ParseFile(path); err != nil {
			return false, err
		}
	}
	if err := rewriteContainer(path, before, false); err != nil {
		return false, err
	}
	return true, nil
}

// Canonicalize rewrites a file that already reads as standard iTunes ('mdir')
// but that the local TagLib/kid3 nonetheless cannot edit in place — some old
// ffmpeg containers (e.g. encoder "Lavf53…") are read by this project's parser
// and by newer TagLib yet rejected by older TagLib, so a kid3 write is a silent
// no-op. An ffmpeg remux re-lays the container into a form every TagLib accepts.
// The named tag values mp4tags reads are captured and re-applied afterward.
//
// It is intended as an edit-time fallback after a write did not take effect and
// Normalize was a no-op (Normalize already handles keys/hybrid files). It
// requires kid3-cli (to restore the values) and only acts on files that read as
// FormatITunes; anything else returns changed=false.
func Canonicalize(path string) (changed bool, err error) {
	if !tagwrite.Available() {
		return false, nil
	}
	format, err := mp4tags.MetaFormat(path)
	if err != nil {
		return false, err
	}
	if format != mp4tags.FormatITunes {
		return false, nil
	}
	before, err := mp4tags.ParseFile(path)
	if err != nil {
		return false, err
	}
	if err := rewriteContainer(path, before, false); err != nil {
		return false, err
	}
	return true, nil
}

// rewriteContainer stream-copies path into a standard 'mdir' iTunes container
// via ffmpeg and atomically replaces the original. When preserve is non-nil, those
// authoritative named values are re-applied to the remux before the swap, so
// ffmpeg cannot bake in wrong values re-derived from a keys table and the star
// rating the mov muxer drops is restored. On any failure the original is left
// untouched.
//
// forceMP4 makes ffmpeg write the temp output as an MP4-muxed file even
// though remux.Run names it with the source's own extension (so a .MOV
// source gets a temp file that still ends .mov, keeping the atomic
// same-name swap simple) — Normalize and Canonicalize both leave this
// false, since their sources already carry a metadata box for
// -map_metadata to copy, and ffmpeg's mov muxer copies an *existing* box
// into its own meta representation just fine. Recreate is the one caller
// that needs true: a source with no metadata box at all has nothing for
// -map_metadata to copy, and empirically ffmpeg's mov muxer does not
// synthesize one from nothing the way its mp4 muxer does — confirmed
// against a real camera-native .MOV that reads FormatNone. Forcing the mp4
// muxer via -f while keeping the .mov name still produces a container
// every mov-capable reader (including ffprobe) opens fine, since MP4 and
// MOV share the same ISO base media box format.
func rewriteContainer(path string, preserve *mp4tags.Tags, forceMP4 bool) error {
	// remux.Run appends "-f "+(Spec.Format, or MuxFormat(dst) when empty)
	// itself, after Args — so forcing the muxer has to go through Format,
	// not a "-f mp4" smuggled into Args, which MuxFormat(dst)'s own -f
	// would silently win over (ffmpeg takes the last -f on the line).
	format := ""
	if forceMP4 {
		format = "mp4"
	}
	// Normalization is a format fix the user never asked for, so it must be
	// invisible in the file's attributes; remux.Run restores mode and mtime
	// after the swap. It does change the file's *size*, which the scanner
	// resyncs explicitly — see the normalized branch in scan/metadata.go.
	return remux.Run(context.Background(), remux.Spec{
		Src:    path,
		Label:  "metadata",
		Prefix: "tagnorm",
		Format: format,
		// -map 0 keeps every stream (cover art, chapters); -map_metadata 0
		// copies the global metadata, which the default mov muxer re-emits
		// as iTunes ilst (no -movflags use_metadata_tags); -c copy avoids
		// re-encoding; -movflags +faststart keeps moov at the front for HTTP
		// range playback.
		Args: []string{
			"-map", "0",
			"-map_metadata", "0",
			"-c", "copy",
			"-movflags", "+faststart",
		},
		// The remux is now a standard 'mdir' file (kid3-writable); restore
		// the authoritative named values before committing so the result
		// matches what mp4tags read regardless of what ffmpeg derived.
		Fixup: func(tmp string) error {
			if preserve == nil {
				return nil
			}
			if err := restoreNamedTags(tmp, preserve); err != nil {
				return fmt.Errorf("restoring named tags: %w", err)
			}
			return nil
		},
	})
}

// Recreate handles a file with no metadata box at all (FormatNone) —
// common for a camera-native .MOV with no moov/udta/meta box whatsoever,
// as opposed to Normalize's keys/hybrid case or Canonicalize's
// already-standard-but-rejected case. TagLib cannot create that box
// structure from scratch on some containers (observed on Canon .MOV
// footage carrying no metadata at all), so a write silently no-ops. An
// ffmpeg stream-copy remux gives the file a standard 'mdir' box even
// though there is nothing yet to preserve into it — rewriteContainer's
// preserve is nil, since a FormatNone file has no named tags to carry
// over.
//
// It is intended as the last edit-time fallback, after Normalize and
// Canonicalize have both been no-ops (neither targets FormatNone). It
// requires ffmpeg (rewriteContainer's own requirement; no kid3 dependency,
// since there is nothing to restore) and only acts on files that read as
// FormatNone; anything else returns changed=false.
func Recreate(path string) (changed bool, err error) {
	format, err := mp4tags.MetaFormat(path)
	if err != nil {
		return false, err
	}
	if format != mp4tags.FormatNone {
		return false, nil
	}
	if err := rewriteContainer(path, nil, true); err != nil {
		return false, err
	}
	return true, nil
}

// restoreNamedTags rewrites the authoritative descriptive tags (and star
// rating) read from a hybrid file's named ilst atoms into the freshly remuxed
// 'mdir' file via kid3-cli. The rating value is the raw 'rate' atom percent
// (mp4tags.Tags.Rating), passed through unchanged. Freeform '----' atoms
// (e.g. catalog_number) are out of scope here, as in the editor.
func restoreNamedTags(path string, t *mp4tags.Tags) error {
	return tagwrite.ApplyRaw(path, [][2]string{
		{"title", t.Title},
		{"artist", t.Artist},
		{"album", t.Album},
		{"album artist", t.AlbumArtist},
		{"genre", t.Genre},
		{"comment", t.Comment},
		{"date", t.Date},
		{"rating", t.Rating},
	})
}
