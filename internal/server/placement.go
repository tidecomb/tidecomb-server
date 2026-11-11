// Destination placement: the one decision about where a file belongs
// inside a library, shared by the upload commit and the organize action so
// the two can never disagree about it.
package server

import (
	"path"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/layout"
)

// placeRel decides a file's library-relative destination path and reports
// whether it is going to the library's inbox rather than to the place its
// structure template asked for.
//
// The order is the policy:
//
//  1. A caller-chosen destDir wins outright. A client with the user in front
//     of it and a folder tree on screen knows something the template does
//     not, and the whole point of accepting dest_dir is to believe it.
//  2. forUpload and a library set to "inbox" placement: never renders its
//     template. This is a per-upload-session choice ("Uploads land in" in
//     the library settings) — it says nothing about where a file that is
//     already indexed and fully tagged belongs, so organize (forUpload
//     false) skips this branch and falls through to the template. Without
//     that distinction, "inbox, always" would make organize a permanent
//     no-op for the library, contradicting the very inbox workflow it
//     exists to support: land here, fix the metadata, then organize out.
//  3. A library with no template has no opinion about where files go, so it
//     cannot be asked for one. Uploads land in the inbox rather than being
//     refused: this is the case §9 of the ingest design used to answer with
//     a 409, which made an ordinary library configuration a hard error on a
//     path a phone cannot recover from.
//  4. A file whose metadata cannot fill the template goes to the inbox too.
//     Rendering it anyway is what produces "Unknown Year/" — a real
//     directory, indistinguishable from a deliberate one, multiplied by
//     every unfilled token. One inbox is a place a person can open, fix the
//     metadata in, and organize out of.
//  5. Otherwise the template decides, which is the case this all exists to
//     protect.
//
// The filename always goes through layout, never through a bare path.Join
// of client input: f.Base is a client-declared string, and layout.Name is
// what applies the same scrub, segment finalization and extension check a
// {filename} token would get.
func placeRel(lib config.Library, f layout.Fields, destDir string, forUpload bool) (rel string, viaInbox bool, err error) {
	if destDir != "" {
		name, err := layout.Name(f)
		if err != nil {
			return "", false, err
		}
		return path.Join(destDir, name), false, nil
	}
	if (forUpload && lib.UploadPlacement == config.UploadPlacementInbox) ||
		lib.Structure == "" ||
		len(layout.Missing(lib.Structure, f)) > 0 {
		name, err := layout.Name(f)
		if err != nil {
			return "", false, err
		}
		return path.Join(config.InboxDir(lib), name), true, nil
	}
	rel, err = layout.Render(lib.Structure, f)
	if err != nil {
		return "", false, err
	}
	return rel, false, nil
}
