package server

import (
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/layout"
)

// The placement policy in one table. Each case is a branch of placeRel, in
// the order it is decided.
func TestPlaceRel(t *testing.T) {
	const photoTree = `{year}/{month"/"}{filename}`
	dated := layout.Fields{Date: "2026-08-14", Base: "IMG_4312", Ext: ".heic"}
	yearOnly := layout.Fields{Date: "2026", Base: "IMG_4312", Ext: ".heic"}
	undated := layout.Fields{Base: "Screenshot", Ext: ".png"}

	cases := []struct {
		name      string
		lib       config.Library
		f         layout.Fields
		destDir   string
		forUpload bool
		wantRel   string
		wantInbox bool
	}{
		{
			"template places a fully dated file",
			config.Library{Structure: photoTree}, dated, "", true,
			"2026/08/IMG_4312.heic", false,
		},
		{
			// The optional month level truncates rather than diverting.
			"year-only file keeps the template",
			config.Library{Structure: photoTree}, yearOnly, "", true,
			"2026/IMG_4312.heic", false,
		},
		{
			"undated file goes to the inbox instead of Unknown Year",
			config.Library{Structure: photoTree}, undated, "", true,
			"Inbox/Screenshot.png", true,
		},
		{
			"a library with no template has no opinion, so the inbox",
			config.Library{}, dated, "", true,
			"Inbox/IMG_4312.heic", true,
		},
		{
			"upload placement inbox ignores a template that would have worked",
			config.Library{Structure: photoTree, UploadPlacement: config.UploadPlacementInbox}, dated, "", true,
			"Inbox/IMG_4312.heic", true,
		},
		{
			// "Uploads land in: the inbox, always" is a per-session upload
			// choice, not an opinion about where an already-tagged, already
			// -indexed file belongs — organize (forUpload false) renders
			// the template regardless, or the inbox setting would make
			// organize a permanent no-op for the library.
			"organize renders the template even when upload placement is inbox",
			config.Library{Structure: photoTree, UploadPlacement: config.UploadPlacementInbox}, dated, "", false,
			"2026/08/IMG_4312.heic", false,
		},
		{
			// Organize still respects the fallbacks that are about the
			// file itself, not the upload session: no template, and
			// metadata that cannot fill the one it has.
			"organize still falls back to the inbox for undated metadata",
			config.Library{Structure: photoTree, UploadPlacement: config.UploadPlacementInbox}, undated, "", false,
			"Inbox/Screenshot.png", true,
		},
		{
			"a custom inbox path is honoured",
			config.Library{Structure: photoTree, InboxPath: "0-sort/me"}, undated, "", true,
			"0-sort/me/Screenshot.png", true,
		},
		{
			// A caller that named a destination outranks every policy
			// above, including one that would have diverted.
			"dest_dir beats the inbox fallback",
			config.Library{Structure: photoTree}, undated, "Trips/Iceland", true,
			"Trips/Iceland/Screenshot.png", false,
		},
		{
			"dest_dir beats a template that would have placed the file",
			config.Library{Structure: photoTree}, dated, "Trips/Iceland", true,
			"Trips/Iceland/IMG_4312.heic", false,
		},
		{
			// The filename is client-declared, so it must be scrubbed
			// wherever it lands — not only where a template renders it.
			"an inbox filename is still scrubbed",
			config.Library{}, layout.Fields{Base: "a/b:c*d", Ext: ".jpg"}, "", true,
			"Inbox/a b c d.jpg", true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rel, viaInbox, err := placeRel(c.lib, c.f, c.destDir, c.forUpload)
			if err != nil {
				t.Fatalf("placeRel: %v", err)
			}
			if rel != c.wantRel {
				t.Errorf("rel = %q, want %q", rel, c.wantRel)
			}
			if viaInbox != c.wantInbox {
				t.Errorf("viaInbox = %v, want %v", viaInbox, c.wantInbox)
			}
		})
	}
}

// An extension that would escape the library is refused rather than
// rewritten, on every branch — the inbox and dest_dir paths bypass the
// template, so they must not bypass this.
func TestPlaceRelRefusesEscapingExt(t *testing.T) {
	bad := layout.Fields{Base: "x", Ext: "/../../etc/passwd"}
	for _, c := range []struct {
		name    string
		lib     config.Library
		destDir string
	}{
		{"template", config.Library{Structure: "{filename}"}, ""},
		{"inbox", config.Library{}, ""},
		{"dest_dir", config.Library{}, "somewhere"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := placeRel(c.lib, bad, c.destDir, true); err == nil {
				t.Fatal("accepted an extension containing a separator")
			}
		})
	}
}
