package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/cutover"
	"github.com/tidecomb/tidecomb-server/internal/staging"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// TestScanMovesPreRenameFolders: a library's old trash and staging folders
// (TC-0181) move to their new names when the library is scanned, contents
// intact. Temporary, with internal/cutover.
func TestScanMovesPreRenameFolders(t *testing.T) {
	_, h, media, _ := newTestServer(t)
	lib := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(media)))) // .../CC/Album/5/a.mp4
	oldTrash := filepath.Join(lib, cutover.LegacyTrashDir, "CC", "gone.mp4")
	oldStaged := filepath.Join(lib, cutover.LegacyStagingDir, "0123abcd.mp4")
	for _, p := range []string{oldTrash, oldStaged} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if w := request(t, h, "POST", "/api/libraries/clips/scan", "secret"); w.Code != 202 {
		t.Fatalf("scan: %d %s", w.Code, w.Body)
	}
	awaitScan(t, h, "clips")

	for _, p := range []string{
		filepath.Join(lib, trash.Dir, "CC", "gone.mp4"),
		filepath.Join(lib, staging.Dir, "0123abcd.mp4"),
	} {
		if b, err := os.ReadFile(p); err != nil || string(b) != "kept" {
			t.Errorf("%s: %q %v", p, b, err)
		}
	}
	for _, d := range []string{cutover.LegacyTrashDir, cutover.LegacyStagingDir} {
		if _, err := os.Stat(filepath.Join(lib, d)); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", d, err)
		}
	}
}
