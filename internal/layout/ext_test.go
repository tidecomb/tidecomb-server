package layout

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// Ext is the one field Render appends without scrubbing, and the result is
// joined to a library root — so a separator or a ".." in it would place the
// file outside the library.
func TestRenderRejectsAnExtensionThatCouldEscape(t *testing.T) {
	for _, ext := range []string{
		"/../../etc/cron.d/evil",
		".mp4/../../../evil",
		`.mp4\..\..\evil`,
		"..",
		".mp4/x",
		".mp4\x00.sh",
		".mp4\n",
	} {
		_, err := Render("{year}/{filename}", Fields{Base: "clip", Ext: ext, Date: "2024-06-01"})
		if !errors.Is(err, ErrBadExt) {
			t.Errorf("Ext %q: got %v, want ErrBadExt", ext, err)
		}
	}
}

// Rejecting rather than rewriting matters because a real file's extension
// must survive byte for byte — these must pass through untouched.
func TestRenderKeepsLegitimateExtensions(t *testing.T) {
	for _, ext := range []string{".mp4", ".HEIC", ".CR2", ".m4a", ".jpeg", ".jpg_large", ""} {
		got, err := Render("{year}/{filename}", Fields{Base: "clip", Ext: ext, Date: "2024-06-01"})
		if err != nil {
			t.Errorf("Ext %q: unexpected error %v", ext, err)
			continue
		}
		if !strings.HasSuffix(got, "clip"+ext) {
			t.Errorf("Ext %q: got %q, want it to end in %q", ext, got, "clip"+ext)
		}
	}
}

// filepath.Ext returns the suffix of the final slash-separated element, so
// it can never produce a separator. This is the invariant every caller
// relies on today, asserted here so the guard above is understood as
// defence in depth rather than the only thing standing in the way.
func TestCheckExtAcceptsAnythingFilepathExtCanReturn(t *testing.T) {
	for _, name := range []string{
		"a/b/c.mp4", "../../etc/passwd", "x.tar/../../y.sh", ".hidden", "no-dot",
	} {
		if err := checkExt(filepathExt(name)); err != nil {
			t.Errorf("filepath.Ext(%q) produced a rejected extension: %v", name, err)
		}
	}
}

func filepathExt(name string) string { return filepath.Ext(name) }
