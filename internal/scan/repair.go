package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// ErrTrimUnverified is TrimTruncated refusing its own result: the rebuilt
// copy was not whole, or its length was not what the sample tables
// predicted. The original is left as it was.
var ErrTrimUnverified = errors.New("the repaired copy did not verify")

// TrimResult reports what TrimTruncated did.
type TrimResult struct {
	Before float64 // the length the file claimed (seconds)
	After  float64 // the length it now actually has
	// Trashed is where the original went, relative to the library root
	// (e.g. ".tc-trash/videos/a.mp4").
	Trashed string
}

// TrimTruncated ends a truncated MP4 cleanly at the media that is present —
// the Repair file action for media_incomplete. The part past the end of the
// file is gone and nothing here brings it back; what this fixes is that the
// file claims a length it cannot deliver, so players stall at the end and
// any later remux or encode runs into the gap.
//
// It is a lossless stream copy, and because it rewrites the whole file the
// original is kept: the copy is written to a hidden ".tcrepair-" file beside
// it, and only once that is complete and verified is the original retired
// into the library's trash (trash.Retire) and the copy renamed into its
// place — the order the cutter's "Save cut" uses, so a failure at any point
// before the retire leaves the original exactly where it was.
//
// "-fflags +discardcorrupt" drops the one sample cut in half by the
// truncation; without it ffmpeg copies the partial packet and the result
// ends in a decode error. Data streams (RTP hint tracks, timecode) go,
// since the mp4 muxer cannot write them. The star rating, which ffmpeg's
// muxer drops, is put back as Convert to MP4 does (restoreRating).
//
// Before the copy replaces the original it must be whole (mp4tags.Inspect),
// and its length must fall where the sample tables said the present media
// ends; anything else is ErrTrimUnverified and the original stays.
func TrimTruncated(ctx context.Context, libRoot, abs string) (TrimResult, error) {
	in, err := mp4tags.Inspect(abs)
	if err != nil {
		return TrimResult{}, err
	}
	if in.Missing == 0 {
		return TrimResult{}, errors.New("the file is not truncated")
	}
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		return TrimResult{}, fmt.Errorf("probe: %w", err)
	}
	res := TrimResult{Before: tech.Duration}

	rating := restoreRating(abs)
	verify := func(tmp string) error {
		out, err := mp4tags.Inspect(tmp)
		if err != nil || !out.Whole() {
			return fmt.Errorf("%w: the copy is still not whole", ErrTrimUnverified)
		}
		t, err := mediainfo.Probe(tmp)
		if err != nil || t.Duration <= 0 {
			return fmt.Errorf("%w: the copy has no readable length", ErrTrimUnverified)
		}
		// The copy can only be shorter, and — when the tables said how much
		// was missing — not by much more than that.
		if t.Duration > res.Before+0.5 ||
			(in.MissingSeconds > 0 && t.Duration < res.Before-in.MissingSeconds-2) {
			return fmt.Errorf("%w: expected about %.1fs, got %.1fs",
				ErrTrimUnverified, res.Before-in.MissingSeconds, t.Duration)
		}
		res.After = t.Duration
		if rating != nil {
			return rating(tmp)
		}
		return nil
	}
	// ".tcrepair-" is registered in remux.TempPrefixes, so a crash between
	// the remux and the rename leaves nothing the sweeper will not collect.
	tmp := filepath.Join(filepath.Dir(abs), ".tcrepair-"+db.NewID()+filepath.Ext(abs))
	err = remux.Run(ctx, remux.Spec{
		Src: abs, Dst: tmp, Label: "repair", Prefix: "tcrepair",
		SrcArgs: []string{"-fflags", "+discardcorrupt"},
		Args:    []string{"-map", "0", "-dn", "-c", "copy", "-map_metadata", "0", "-movflags", "+faststart"},
		Fixup:   verify,
	})
	if err != nil {
		os.Remove(tmp)
		return TrimResult{}, err
	}
	trashed, err := trash.Retire(libRoot, abs)
	if err != nil {
		os.Remove(tmp)
		return TrimResult{}, fmt.Errorf("could not keep the original in the trash, so it was left as it was: %w", err)
	}
	if err := os.Rename(tmp, abs); err != nil {
		return TrimResult{}, fmt.Errorf(
			"original moved to the trash (%s) but the repaired file could not be put in its place (left at %s): %w",
			trashed, tmp, err)
	}
	res.Trashed = trashed
	return res, nil
}
