package cutover

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// LegacyHandlerName is the transcript track name written into media files
// before the rename. A track carrying it is still this server's own work:
// re-saving it in the subtitle editor rewrites it under the new name.
const LegacyHandlerName = "media-manager transcript"

// LegacyTempPrefixes are the in-library temp names used before the rename.
// The orphan sweep still removes them, since a crash before the upgrade can
// have left one behind.
var LegacyTempPrefixes = []string{".mmtag-", ".mmcut-", ".mmencode-", ".mmsmartcut-", ".mmrepair-"}

// The per-library folders' old names. The new ones are trash.Dir and
// staging.Dir; the caller pairs them, so this package imports nothing of
// the server's and cannot form an import cycle.
const (
	LegacyTrashDir   = ".mm-trash"
	LegacyStagingDir = ".mm-staging"
)

// MigrateDir moves libRoot/oldName to libRoot/newName.
//
// The usual case is a single rename. If both exist (the new folder was
// created before the old one was migrated), every file in the old tree is
// moved to the same relative path in the new one; a name already taken
// there gets " (migrated)" before its extension, then a number, so nothing
// is overwritten. Emptied old folders are removed. A missing old folder is
// not an error. On failure part of the tree may have moved and the rest
// stays where it was; nothing is deleted that was not moved, and a later
// call picks up from there.
func MigrateDir(libRoot, oldName, newName string) (moved bool, err error) {
	oldDir := filepath.Join(libRoot, oldName)
	newDir := filepath.Join(libRoot, newName)
	info, err := os.Lstat(oldDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s is not a directory", oldDir)
	}
	if _, err := os.Lstat(newDir); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(oldDir, newDir); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := mergeTree(oldDir, newDir); err != nil {
		return true, err
	}
	return true, removeEmptyDirs(oldDir)
}

func mergeTree(oldDir, newDir string) error {
	return filepath.WalkDir(oldDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(oldDir, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(newDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		dst, err = freeName(dst)
		if err != nil {
			return err
		}
		return os.Rename(p, dst)
	})
}

// freeName returns dst, or dst with " (migrated)" and then a number before
// its extension, whichever does not exist yet.
func freeName(dst string) (string, error) {
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		return dst, nil
	}
	ext := filepath.Ext(dst)
	base := strings.TrimSuffix(dst, ext)
	for i := 1; i < 1000; i++ {
		suffix := " (migrated)"
		if i > 1 {
			suffix = fmt.Sprintf(" (migrated %d)", i)
		}
		c := base + suffix + ext
		if _, err := os.Lstat(c); errors.Is(err, fs.ErrNotExist) {
			return c, nil
		}
	}
	return "", fmt.Errorf("no free name for %s", dst)
}

// removeEmptyDirs removes dir and its subfolders bottom-up, but only those
// left empty; a folder still holding anything stays.
func removeEmptyDirs(dir string) error {
	var dirs []string
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			if err := os.Remove(dirs[i]); err != nil {
				return err
			}
		}
	}
	return nil
}
