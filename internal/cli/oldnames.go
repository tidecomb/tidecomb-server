package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
)

// The server used to be called media-manager. Nothing under the old names is
// honoured any more, but a missed rename must not pass silently: an ignored
// MM_DB_PATH or an unmoved config directory would make the server open a
// fresh, empty index, and the next scan would mint new record ids that
// existing collections do not reference. checkOldNames turns each of those
// into a startup error that names the replacement.

// oldAppDir is the per-user config and cache directory name before the rename.
const oldAppDir = "media-manager"

// oldEnvSuffixes lists the variables that existed under both the MM_ and (for
// the first two) MEDIA_MANAGER_ prefixes, by their shared suffix.
var oldEnvSuffixes = []struct {
	suffix string
	// fatal marks variables whose silent loss changes what the server opens
	// or who may use it: data location and credentials.
	fatal bool
}{
	{"DB_PATH", true}, {"DATA_DIR", true},
	{"TOKEN", true}, {"ADMIN_USER", true}, {"ADMIN_PASSWORD", true}, {"METRICS_TOKEN", true},
	{"WHISPER_MODEL", false}, {"TRANSCODE_FALLBACK", false}, {"TRANSCODE_SESSIONS", false},
	{"TRANSCODE_MAX_HEIGHT", false}, {"MAINTENANCE_HOUR", false}, {"CONVERT_WORKERS", false},
	{"NICE", false}, {"LOG_LEVEL", false}, {"LOG_FILE", false},
}

// checkOldNames reports leftovers of the pre-rename names. environ is
// os.Environ()-shaped; dbOverride and dataDirOverride are the --db-path and
// --data-dir flag values; exists reports whether a path exists. It returns
// warnings (the server can run) and an error (it must not).
func checkOldNames(environ []string, configDir, cacheDir, dbOverride, dataDirOverride string, exists func(string) bool) (warnings []string, err error) {
	set := make(map[string]bool, len(environ))
	for _, kv := range environ {
		if name, val, ok := strings.Cut(kv, "="); ok && val != "" {
			set[name] = true
		}
	}
	var fatal []string
	for _, v := range oldEnvSuffixes {
		for _, old := range []string{"MM_" + v.suffix, "MEDIA_MANAGER_" + v.suffix} {
			if !set[old] {
				continue
			}
			msg := fmt.Sprintf("%s is no longer read; set TIDECOMB_%s instead", old, v.suffix)
			if v.fatal {
				fatal = append(fatal, msg)
			} else {
				warnings = append(warnings, msg)
			}
		}
	}

	moveHint := func(kind, base string) {
		oldPath, newPath := filepath.Join(base, oldAppDir), filepath.Join(base, "tidecomb")
		if exists(oldPath) && !exists(newPath) {
			fatal = append(fatal, fmt.Sprintf(
				"found the old %s directory %s and no %s; run: mv %q %q",
				kind, oldPath, newPath, oldPath, newPath))
		}
	}
	// Only the default locations move with the rename; an explicit path is
	// the operator's own choice.
	if dbOverride == "" && !set[config.DBPathEnvVar] && configDir != "" {
		moveHint("config", configDir)
	}
	if dataDirOverride == "" && !set["TIDECOMB_DATA_DIR"] && cacheDir != "" {
		moveHint("cache", cacheDir)
	}
	if len(fatal) > 0 {
		return warnings, fmt.Errorf("the server was renamed from media-manager to tidecomb:\n  %s",
			strings.Join(fatal, "\n  "))
	}
	return warnings, nil
}

// guardOldNames runs checkOldNames against the real environment. It is the
// root command's PersistentPreRunE, so every subcommand that opens the
// database is covered; help and completion are not.
func guardOldNames(cmd *cobra.Command, _ []string) error {
	switch cmd.Name() {
	case "help", "completion", "__complete":
		return nil
	}
	configDir, _ := os.UserConfigDir()
	cacheDir, _ := os.UserCacheDir()
	dataDir := ""
	if f := cmd.Flags().Lookup("data-dir"); f != nil {
		dataDir = f.Value.String()
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	warnings, err := checkOldNames(os.Environ(), configDir, cacheDir, dbPathFlag, dataDir, exists)
	for _, w := range warnings {
		fmt.Fprintln(cmd.ErrOrStderr(), "tidecomb: warning:", w)
	}
	return err
}
