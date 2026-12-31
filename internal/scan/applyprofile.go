package scan

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/fsmove"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/trash"
	"github.com/tidecomb/tidecomb-server/internal/x265"
)

// EncodeTarget reports the extension an encode of path writes and whether
// that is a container change. An MP4-family source keeps its own
// extension — except .mov, always left for .mp4 (see ApplyProfileFile's
// doc comment) — and every other container (.avi, .wmv, .flv, .mkv, …)
// becomes .mp4, since remux.MuxFormat can only produce mov/mp4-flavoured
// output and muxing one under its old extension would mislabel the file.
// The server's plan (To/Converting) and ApplyProfileFile both call this,
// so the preview cannot disagree with what the encode does.
func EncodeTarget(path string) (ext string, converting bool) {
	ext = filepath.Ext(path)
	lower := strings.ToLower(ext)
	if mp4Exts[lower] && lower != ".mov" {
		return ext, false
	}
	return ".mp4", true
}

// pictureArgs maps the one real video stream and, unless the source is an MP4,
// whose covers remux.Run carries over itself, its covers. The options in covers
// go after the profile's own. A reason means the file must be refused.
func pictureArgs(fates []mediainfo.StreamFate, mp4 bool) (maps, covers []string, reason string) {
	video, pics := "", []string(nil)
	for _, f := range fates {
		st := f.Stream
		spec := fmt.Sprintf("0:v:%d", st.Ordinal)
		switch {
		case st.Type != "video":
		case st.ChapterPictures:
			return nil, nil, "this file has chapter pictures that applying a profile would discard"
		case f.Fate == mediainfo.FateEncode:
			video = spec
		case st.Cover && !mp4:
			// The types ffmpeg's MP4 muxer writes as a cover.
			if st.Codec != "mjpeg" && st.Codec != "png" && st.Codec != "bmp" {
				return nil, nil, "this file has a cover of a type an MP4 cannot hold (" + st.Codec + ")"
			}
			pics = append(pics, "-map", spec)
			n := len(pics) / 2
			covers = append(covers, fmt.Sprintf("-c:v:%d", n), "copy", fmt.Sprintf("-tag:v:%d", n), "0",
				fmt.Sprintf("-disposition:v:%d", n), "attached_pic")
		}
	}
	if video == "" {
		return nil, nil, "file has no video stream"
	}
	return append([]string{"-map", video}, pics...), covers, ""
}

// encodeStreamArgs maps every audio and subtitle stream convert.EncodeFates keeps,
// excluding the rest by their own input ordinals. Video is mapped by
// pictureArgs and data streams by "-dn". Audio needs no codec flag of
// its own: the profile's "-c:a aac" applies to every mapped audio stream.
func encodeStreamArgs(fates []mediainfo.StreamFate) []string {
	var args []string
	audio, subs, textSubs := false, false, false
	var drops []string
	for _, f := range fates {
		switch f.Stream.Type {
		case "audio":
			audio = true
			if f.Fate == mediainfo.FateDropped {
				drops = append(drops, "-map", fmt.Sprintf("-0:a:%d?", f.Stream.Ordinal))
			}
		case "subtitle":
			subs = true
			if f.Fate == mediainfo.FateDropped {
				drops = append(drops, "-map", fmt.Sprintf("-0:s:%d?", f.Stream.Ordinal))
			} else {
				textSubs = true
			}
		}
	}
	if audio {
		args = append(args, "-map", "0:a?")
	}
	if subs {
		args = append(args, "-map", "0:s?")
	}
	args = append(args, drops...)
	if textSubs {
		args = append(args, "-c:s", "mov_text")
	}
	return args
}

// sameMP4Muxer are the extensions remux.MuxFormat muxes identically, so a
// caller typing one for another is no mislabel.
var sameMP4Muxer = map[string]bool{".mp4": true, ".m4v": true}

// withExt forces name to carry ext, replacing whatever extension a caller
// typed. A save-as-new filename is client-supplied, and the bytes are
// always muxed for finalExt: an ".avi" kept on an MP4 would mislabel the
// container the same way the extension check above exists to prevent.
func withExt(name, ext string) string {
	typed := strings.ToLower(filepath.Ext(name))
	if typed == strings.ToLower(ext) || (sameMP4Muxer[typed] && sameMP4Muxer[strings.ToLower(ext)]) {
		return name
	}
	return strings.TrimSuffix(name, filepath.Ext(name)) + ext
}

// ApplyProfileOptions carries the job-queue item's live-output hooks
// (TC-0132,
// stage 5) through to the one remux.Run call ApplyProfileFile makes. The
// zero value wires neither, costing nothing on a caller with no job to
// report into — every existing test, and any future direct caller.
type ApplyProfileOptions struct {
	// OnOutput, when set, receives each line ffmpeg writes to stderr live,
	// straight from remux.Spec.OnOutput — see that field's own doc comment
	// for why this is diagnostic output, not progress.
	OnOutput func(line string)
	// OnProgress, when set, is called as the remux advances, with the
	// elapsed seconds encoded so far and the file's total duration (both
	// in hand here from the mediainfo.Probe below, so the caller is not
	// left to track duration separately the way a bare remux.Spec.OnProgress
	// caller with no probe of its own would have to). duration is 0 when
	// unknown, matching remux.Spec.Duration's own convention — a caller
	// gets elapsed seconds either way and decides for itself whether a
	// percentage is meaningful.
	OnProgress func(sec, duration float64)
}

// ApplyProfileOutcome is one file's result from ApplyProfileFile.
type ApplyProfileOutcome struct {
	ID   string
	Path string // the file's path once the apply finished — see Converted
	// Converted reports whether this apply also converted the container
	// to .mp4 — from .mov, or any non-MP4-family container (EncodeTarget;
	// see ApplyProfileFile's own doc comment for why that happens
	// automatically rather than needing a separate step). When true, Path
	// is the new .mp4 path, not the path the file
	// had when ApplyProfileFile was called. Only ever set for the default
	// in-place verb — a save-as-new encode mints an entirely new record
	// (NewID/NewPath below) rather than repointing this one, so there is
	// no "converted" record to report here.
	Converted bool
	// NewID is set only for a "save as new" encode: the id of the second
	// record minted for the encoded file. Empty for the default in-place
	// verb, which keeps ID's own record — mirrors scan.CutOutcome's
	// identical field for the video cutter's own two save verbs.
	NewID string
	// NewPath is NewID's library-relative path, set alongside it.
	NewPath string
	// Status is "applied", "refused" (not a video file, no video stream,
	// chapter pictures a re-encode would discard, or a conversion to
	// .mp4 whose target name already exists — see
	// ApplyProfileFile's own doc comment), or "failed" (the remux itself
	// errored). Never returned as a Go error for one of these — see
	// ApplyProfileFile's doc comment for why, the same contract
	// ConvertMovFile already keeps for a bulk pass.
	Status string
	Reason string // populated for every status except "applied"
	// Notes names the audio/subtitle streams the encode drops because an
	// MP4 cannot hold them, and the audio it keeps (mediainfo.DropNote);
	// empty when no audio or subtitle stream is dropped. Set as
	// soon as the file is probed, whatever the final status.
	Notes string
	// RemuxElapsed is how long the ffmpeg pass itself took — the encode,
	// without the probe before it or the commit and reindex after. Set
	// whenever the remux ran, whether or not it succeeded; the batch job
	// sums it over applied files for its history summary (encode_seconds).
	RemuxElapsed time.Duration
	// OriginalAbs and OutputAbs are the two files an encode-quality check
	// compares, as absolute paths, set only when Status is "applied" — i.e.
	// after the commit, the one point both exist and nothing a check does
	// can put the encode at risk (vidqc quality-check item, "The hook
	// point"). In place, OriginalAbs is where trash.Retire moved the
	// original and OutputAbs the file now at the record's path (the .mp4
	// for a converted .mov); save-as-new, OriginalAbs is the untouched
	// source and OutputAbs the placed new file.
	OriginalAbs string
	OutputAbs   string
}

// Rationale of record for the stream-selection and cover-art tradeoffs
// below: TC-0129. The
// save-as-new verb added by the encode UI overhaul is recorded in
// TC-0146.
//
// ApplyProfileFile re-encodes one video file's picture with profile,
// following one of the encode UI overhaul's two save verbs (mirroring the
// video cutter's own, but as real new code here — see that item's own
// finding for why this does not call CutFile/commitCutResult):
//
//   - saveAsNew == false (the default "Encode…" verb): the same write
//     shape this function always had (hidden-temp write, then retire the
//     original to trash and rename the result into place). The record
//     keeps its id in every case, and — for every container except .mov —
//     its path too: a profile never changes the *container* on its own,
//     so there is nothing for MoveFile to repoint.
//   - saveAsNew == true ("Save as new"): the encoded result is written to
//     a new sibling file (filename, if non-empty, or else a generated
//     "<name> (encoded)" default — see siblingRel in videocut.go, shared
//     with the cutter's own " (cut)" naming), which is left completely
//     untouched and keeps its own record unchanged. A second record is
//     minted for the new bytes, exactly as CutFile's own "Save as new"
//     branch does (ExtractInto + PutFile) — the two are independent
//     implementations of the identical shape, not a shared helper, per
//     the tracker item's own decision.
//
// Chapters are not dropped the way a trim must (see CutFile's own doc
// comment for the first half of that reasoning, and internal/videocut's
// package doc for why a *trim* drops them — a whole-file re-encode does
// not shift anything a chapter timestamp points at, so chapters are
// carried through by ffmpeg's own default chapter mapping rather than the
// explicit "-map_chapters -1" a cut needs).
//
// ⚠️ A .mov source is always converted to .mp4 as part of applying a
// profile, and the caller-visible path changes with it (ApplyProfileOutcome.
// Converted / Path). This is not a second action bolted on: every other
// write action in this product already treats .mov as the container to
// leave behind at the first opportunity ("Convert to MP4…" exists solely to
// get off it) — the difference here is that a profile apply is *already*
// a full re-encode, so there is no additional cost to also switching
// container, and no reason to leave the file on .mov once every byte of
// its picture has been rewritten anyway. It must not be a silent side
// effect, though — a maintainer applying a profile to a .mov asked
// directly why the confirm text said nothing about it — so the plan
// surfaces it per file (internal/server/encodeapply.go's
// encodeApplyItem.To) and the apply dialog's own copy names it before
// anyone clicks Encode.
//
// The same holds, for a stronger reason, for every container outside the
// MP4 family (.avi, .wmv, .flv, .mkv, .webm, .ts, .mpeg): the output
// muxer can only write mov/mp4, so those always land as .mp4 too
// (EncodeTarget), surfaced the same way. Subtitle streams are dropped by
// "-sn" below for every source alike — an .mkv's are no exception.
//
// Stream selection is explicit and type-relative (video cutter item
// finding 5): the first video stream, every audio stream (each re-encoded
// by the profile's "-c:a aac"), and every text subtitle stream (as
// mov_text, keeping its language and handler — so a transcript this
// server wrote is still recognised as ours afterwards). Only what an MP4
// genuinely cannot hold is dropped, and always named (EncodeFates):
// an audio stream ffmpeg cannot decode (a device .mov's spatial-audio
// companion, codec "none") and a bitmap subtitle (no encoder turns a
// picture into text). It used to be "-map 0:a:0? -sn", which silently
// lost an .mkv's second-language track and every subtitle, this server's
// own transcripts included. Data streams stay dropped ("-dn"). EncodeFates
// is the one decision; the job log lists every stream with its fate and
// the result's Notes names the drops.
//
// Covers are kept. ffprobe reports one as a further video stream, which the
// profile's encoder must never touch. An MP4-family source's covers come over
// with the rest of its metadata (remux.Run); another container's are copied by
// ffmpeg (pictureArgs), and one of a type an MP4 cannot hold refuses the file.
// Chapter pictures look like a cover to ffprobe but are a track of their own
// that nothing here would keep, so they refuse the file as well.
//
// An MP4-family source's metadata is carried over whole by remux.Run. Another
// container's rating and location go through restoreRating and locationArgs, as
// in ConvertMovFile.
func ApplyProfileFile(ctx context.Context, s *db.Store, lib config.Library, id string, profile encodeprofile.Profile, saveAsNew bool, filename string, opts ApplyProfileOptions) (ApplyProfileOutcome, error) {
	overallStart := time.Now()
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		return ApplyProfileOutcome{}, fmt.Errorf("loading file %s: %w", id, err)
	}
	out := ApplyProfileOutcome{ID: id, Path: rel}
	src := filepath.Join(lib.Path, filepath.FromSlash(rel))

	// Any file this index knows as video is accepted, not only the MP4
	// family the cutter is limited to: a profile is a full re-encode of
	// both picture and audio, never a stream copy, so the only constraint
	// is on the *output* muxer (remux.MuxFormat knows mov/mp4 only) — and
	// EncodeTarget sends every non-MP4-family source to .mp4. ffmpeg's
	// demuxers read avi/asf/flv/mkv/webm/ts/mpeg natively; a file whose
	// codec it cannot decode fails the remux with ffmpeg's own error, the
	// same "failed" every other encode failure reports.
	// (encode-support-for-other-types tracker item, 2026-09-24.)
	if kind, ok := KindForExt(src); !ok || kind != config.MediaTypeVideo {
		out.Status, out.Reason = "refused", "not a video file"
		return out, nil
	}

	// finalExt is the extension the encoded bytes will actually carry once
	// finished (EncodeTarget). Shared by both save verbs: the in-place
	// verb's dst below, and the temp file's own name, and (for
	// save-as-new) the name placed at the commit step further down.
	finalExt, converting := EncodeTarget(src)

	// dst is where the finished file lands for the default in-place verb —
	// the same path, or the .mov->.mp4 sibling. Save-as-new never uses
	// this: it places its result at the commit step below instead, via
	// fsmove.MoveReserved, so a colliding name there is never a plan-time
	// refusal — it is a numeric suffix, exactly like the cutter's own
	// "Save as new".
	dst := src
	if !saveAsNew && converting {
		dst = strings.TrimSuffix(src, filepath.Ext(src)) + finalExt
		// Mirrors ConvertMovFile's identical plan-time check, done here
		// instead because this path has no separate plan step of its own
		// that could catch it first (finding it only after the re-encode
		// has already run would waste the expensive part of this action).
		// Save-as-new has no equivalent check: its destination is never a
		// fixed name a caller could collide with ahead of time.
		if _, err := os.Stat(dst); err == nil {
			out.Status, out.Reason = "refused",
				filepath.Base(dst)+" already exists — remove or rename it first"
			return out, nil
		}
	}

	tech, err := mediainfo.Probe(src)
	if err != nil {
		out.Status, out.Reason = "failed", "probe: "+err.Error()
		return out, nil
	}
	// A fresh probe's duration can come back unusable (mediainfo.Probe's
	// own "0 means unknown" convention) even though the very same file
	// already carries a good one from its last scan — the denominator
	// finding 3 says is "in hand twice over", and until now only the
	// fresh half of that was ever used. Falling back to the indexed value
	// costs one lookup only on the file where the fresh probe came up
	// empty, and is what actually lets OnProgress compute a percentage
	// for a file whose own metadata otherwise leaves the whole encode
	// showing 0% — a real report from a maintainer's own single-file
	// encode (job-queue tracker item, stage 5's addendum).
	if tech.Duration <= 0 {
		if f, ok, ferr := s.FileByLibraryPath(ctx, lib.ID, rel); ferr == nil && ok && f.Video != nil && f.Video.Duration > 0 {
			tech.Duration = f.Video.Duration
		}
	}
	if tech.VideoCodec == "" {
		out.Status, out.Reason = "refused", "file has no video stream"
		return out, nil
	}
	fates := convert.EncodeFates(tech.Streams)
	video, covers, reason := pictureArgs(fates, mp4tags.HasMovie(src))
	if reason != "" {
		out.Status, out.Reason = "refused", reason
		return out, nil
	}
	out.Notes = mediainfo.DropNote(fates)
	// One line per stream, before ffmpeg's own output, so the job log opens
	// with what this encode keeps and what it drops.
	if opts.OnOutput != nil {
		opts.OnOutput("Streams:")
		for _, l := range mediainfo.Lines(fates) {
			opts.OnOutput("  " + l)
		}
	}
	args := append(video, encodeStreamArgs(fates)...)
	args = append(args, "-dn", "-map_metadata", "0")
	args = append(args, profile.Args()...)
	if profile.Codec.OrDefault() == encodeprofile.CodecH265 {
		args = append(args, x265.Args(x265.PoolParam(ctx))...)
	}
	args = append(args, covers...) // after the profile, whose "-c:v" they override
	args = append(args, locationArgs(tech)...)

	// ".tcencode-" is registered in remux.TempPrefixes (internal/remux/
	// sweep.go), the same dual use internal/scan.CutFile's ".tccut-" temp
	// gets: once as Run's own ffmpeg-output temp (Prefix "tcencode"
	// below), and again as this hidden scratch name if the process dies
	// between a successful Write and the commit steps. Its extension
	// follows finalExt, not src, so a .mov->.mp4 apply writes the temp
	// itself as "mp4" (remux.MuxFormat derives the muxer from the
	// extension when Format is unset) rather than muxing the new HEVC/AVC
	// stream as "mov" only to rename it a moment later — true for both
	// save verbs, since finalExt is computed before either branches.
	tmp := filepath.Join(filepath.Dir(src), ".tcencode-"+db.NewID()+finalExt)
	remuxStart := time.Now()
	// onProgress adapts opts.OnProgress (elapsed+duration) onto
	// remux.Spec.OnProgress's plain elapsed-seconds shape — tech.Duration
	// is already in hand from the probe above (job-queue item finding 3),
	// so the caller never has to track it separately. nil when the caller
	// wired nothing, so remux.Run costs nothing extra either way.
	var onProgress func(float64)
	if opts.OnProgress != nil {
		onProgress = func(sec float64) { opts.OnProgress(sec, tech.Duration) }
	}
	err = remux.Run(ctx, remux.Spec{
		Src: src, Dst: tmp, Label: "encode", Prefix: "tcencode",
		Args: args, Fixup: restoreRating(src),
		OnOutput: opts.OnOutput, OnProgress: onProgress,
		Duration: tech.Duration,
	})
	remuxElapsed := time.Since(remuxStart)
	out.RemuxElapsed = remuxElapsed
	if err != nil {
		out.Status, out.Reason = "failed", err.Error()
		slog.Error("apply encoding profile", "path", rel, "profile", profile.Name,
			"remux_elapsed", remuxElapsed, "err", err)
		return out, nil
	}

	// Everything after a successful remux runs under
	// context.WithoutCancel: the encoded bytes already exist in full, so a
	// dropped connection (or, here, a caller moving on to the next file in
	// a bulk pass) must not abort the commit and leave the library
	// half-migrated — the same reasoning CutFile's identical comment gives.
	ctx = context.WithoutCancel(ctx)
	reindexStart := time.Now()

	if saveAsNew {
		name := filepath.Base(strings.TrimSpace(filename))
		if filename == "" || name == "." || name == string(filepath.Separator) {
			name = filepath.Base(siblingRel(rel, " (encoded)", finalExt))
		}
		name = withExt(name, finalExt)
		dir := filepath.Dir(rel)
		desiredRel := name
		if dir != "." {
			desiredRel = filepath.ToSlash(filepath.Join(dir, name))
		}
		placed, err := fsmove.MoveReserved(tmp, lib.Path, desiredRel)
		if err != nil {
			out.Status, out.Reason = "failed", "encoded, but could not place the new file (left at "+tmp+"): "+err.Error()
			return out, nil
		}
		finalRel := relPath(lib.Path, placed)
		doc, err := ExtractInto(ctx, lib, finalRel, ExtractOptions{Normalize: false})
		if err != nil {
			out.Status, out.Reason = "failed", "encoded, but metadata extraction failed for "+finalRel+": "+err.Error()
			return out, nil
		}
		st, err := os.Stat(placed)
		if err != nil {
			out.Status, out.Reason = "failed", err.Error()
			return out, nil
		}
		doc.ID = db.NewID()
		doc.Path = finalRel
		doc.Mtime = st.ModTime().Unix()
		doc.Size = st.Size()
		csig, _ := ContentSignature(placed)
		doc.Csig = csig
		mtime, size := doc.Mtime, doc.Size
		doc.MetaMtime, doc.MetaSize = &mtime, &size
		doc.LastSeen = time.Now().UnixNano()
		if err := s.PutFile(ctx, doc); err != nil {
			out.Status, out.Reason = "failed", "encoded, but could not index "+finalRel+": "+err.Error()
			return out, nil
		}
		out.Status = "applied"
		out.NewID, out.NewPath = doc.ID, finalRel
		out.OriginalAbs, out.OutputAbs = src, placed
		slog.Info("apply encoding profile", "path", rel, "profile", profile.Name, "verb", "save_as_new",
			"remux_elapsed", remuxElapsed, "reindex_elapsed", time.Since(reindexStart),
			"total_elapsed", time.Since(overallStart))
		return out, nil
	}

	retired, err := trash.Retire(lib.Path, src)
	if err != nil {
		out.Status, out.Reason = "failed", "encoded, but could not retire the original: "+err.Error()
		return out, nil
	}
	if err := os.Rename(tmp, dst); err != nil {
		out.Status, out.Reason = "failed", fmt.Sprintf(
			"original retired to trash but could not place the encoded result (left at %s): %v", tmp, err)
		return out, nil
	}

	out.Status = "applied"
	// Retire's path is library-relative when the trash is inside the
	// library (always, via trash.Retire) and absolute otherwise.
	out.OriginalAbs, out.OutputAbs = retired, dst
	if !filepath.IsAbs(retired) {
		out.OriginalAbs = filepath.Join(lib.Path, filepath.FromSlash(retired))
	}
	logFields := []any{"path", rel, "profile", profile.Name, "verb", "encode",
		"remux_elapsed", remuxElapsed, "reindex_elapsed", time.Since(reindexStart),
		"total_elapsed", time.Since(overallStart)}

	if converting {
		// The path changed (e.g. .mov/.avi -> .mp4), unlike an MP4-family
		// source — MoveFile must run before RefreshFile, which
		// resolves the file to re-read from the *record's* path (the
		// same ordering CutFile's own doc comment insists on, for the
		// same reason: reversing the two fails silently).
		out.Converted = true
		info, statErr := os.Stat(dst)
		if statErr != nil {
			out.Reason = "index update failed: " + statErr.Error()
			slog.Error("apply encoding profile", append(logFields, "err", statErr)...)
			return out, nil
		}
		newRel := relPath(lib.Path, dst)
		if err := s.MoveFile(ctx, lib.ID, id, newRel, info.Size(), info.ModTime().Unix()); err != nil {
			out.Reason = "index update failed: " + err.Error()
			slog.Error("apply encoding profile", append(logFields, "err", err)...)
			return out, nil
		}
		out.Path = newRel
		logFields = append(logFields, "converted_to", newRel)
	}

	_, _, err = RefreshFile(ctx, s, lib, id)
	if err != nil {
		out.Reason = "index update failed: " + err.Error()
		slog.Error("apply encoding profile", append(logFields, "err", err)...)
	} else {
		slog.Info("apply encoding profile", logFields...)
	}
	return out, nil
}
