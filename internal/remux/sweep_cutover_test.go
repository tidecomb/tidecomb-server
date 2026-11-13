package remux

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/cutover"
)

// TestSweepOrphansRemovesPreRenameTemps: a temp a pre-rename build left
// behind (TC-0181) is still swept; a fresh one is still left alone.
// Temporary, with internal/cutover.
func TestSweepOrphansRemovesPreRenameTemps(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "Movies", cutover.LegacyTempPrefixes[1]+"abc.mp4")
	fresh := filepath.Join(root, "Movies", cutover.LegacyTempPrefixes[0]+"def.mp4")
	write(t, old, 48*time.Hour)
	write(t, fresh, time.Minute)
	if _, err := SweepOrphans(root, MinOrphanAge); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old-named orphan not swept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("fresh old-named temp removed: %v", err)
	}
}
