package server

import (
	"context"
	"log/slog"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/cutover"
	"github.com/tidecomb/tidecomb-server/internal/staging"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// Temporary, with internal/cutover (TC-0181): moves each library's
// pre-rename trash and staging folders to their new names. Delete this file
// with that package.

// migrateLegacyDirs moves lib's old folders, holding the library's ingest
// gate so an upload commit cannot take a staged file while it moves (a chunk
// being written keeps its open file, which moves with the folder; the next
// chunk opens the new path). A missing
// old folder costs one stat; an offline library is skipped by the same
// stat. Failures are logged, never fatal: the old folder stays where it
// is and the next scan tries again.
func (s *Server) migrateLegacyDirs(lib config.Library) {
	release := s.ingest.exclusive(lib.ID)
	defer release()
	for _, d := range []struct{ old, new string }{
		{cutover.LegacyTrashDir, trash.Dir},
		{cutover.LegacyStagingDir, staging.Dir},
	} {
		moved, err := cutover.MigrateDir(lib.Path, d.old, d.new)
		switch {
		case err != nil:
			slog.Warn("could not move a library's pre-rename folder", "library", lib.ID, "from", d.old, "to", d.new, "err", err)
		case moved:
			slog.Info("moved a library's pre-rename folder", "library", lib.ID, "from", d.old, "to", d.new)
		}
	}
}

// migrateAllLegacyDirs runs migrateLegacyDirs over every library, in the
// background: a stat of a sick USB disk can hang, and startup must not.
func (s *Server) migrateAllLegacyDirs() {
	go func() {
		libs, err := s.store.ListLibraries(context.Background())
		if err != nil {
			slog.Warn("listing libraries for the pre-rename folder move", "err", err)
			return
		}
		for _, lib := range libs {
			s.migrateLegacyDirs(lib)
		}
	}()
}
