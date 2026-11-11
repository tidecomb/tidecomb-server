// Package cli implements the tidecomb command tree.
package cli

import (
	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

var dbPathFlag string

var rootCmd = &cobra.Command{
	Use:           "tidecomb",
	Short:         "Manage media libraries: scan, tag, and search video/photo/audio files",
	SilenceUsage:  true,
	SilenceErrors: true,
	// A missed rename of an env var or of the per-user directories must fail
	// loudly rather than open an empty index (see oldnames.go).
	PersistentPreRunE: guardOldNames,
}

func init() {
	rootCmd.PersistentFlags().StringVar(&dbPathFlag, "db-path", "",
		"SQLite database file path (also $"+config.DBPathEnvVar+"; default: user config dir)")
	rootCmd.AddCommand(libraryCmd)
}

// openStore opens the SQLite store at the resolved database path
// (--db-path, then $TIDECOMB_DB_PATH, then the default location).
func openStore() (*db.Store, error) {
	path, err := config.ResolveDBPath(dbPathFlag)
	if err != nil {
		return nil, err
	}
	return db.Open(path)
}

// Execute runs the tidecomb CLI.
func Execute() error {
	return rootCmd.Execute()
}
