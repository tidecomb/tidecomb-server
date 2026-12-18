package scan

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/audiocut"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// CutAudioFile trims an audio file losslessly (internal/audiocut, TC-0249) and
// commits the result exactly as CutFile does: in place with the original retired
// to the trash, or as a new "(cut)" sibling record with the original untouched.
// The temp file keeps CutFile's ".tccut-" prefix so the remux sweep cleans up
// after a crash.
func CutAudioFile(ctx context.Context, s *db.Store, lib config.Library, id string, rng audiocut.Range, saveAsNew bool, restoreRating *int) (CutOutcome, error) {
	overallStart := time.Now()
	rel, _, _, err := s.FileIdentity(ctx, id)
	if err != nil {
		return CutOutcome{}, fmt.Errorf("loading file %s: %w", id, err)
	}
	out := CutOutcome{ID: id, Path: rel}
	src := filepath.Join(lib.Path, filepath.FromSlash(rel))

	tmp := filepath.Join(filepath.Dir(src), ".tccut-"+db.NewID()+filepath.Ext(src))
	remuxStart := time.Now()
	if err := audiocut.Write(ctx, src, tmp, rng, restoreRating); err != nil {
		return out, err
	}
	remuxElapsed := time.Since(remuxStart)

	res, err := commitCutResult(ctx, s, lib, id, rel, src, tmp, saveAsNew, overallStart, remuxElapsed, "audio cut")
	res.Notes = audiocut.Note(src)
	return res, err
}
