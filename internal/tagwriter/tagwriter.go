// Package tagwriter orchestrates a tag write together with the self-heal
// that makes it succeed on files the server's TagLib/kid3 cannot author in
// place.
//
// It exists as its own package, rather than living on *Server, because both
// internal/server (edits, bulk edits, "set date from file time") and
// internal/scan (the scan-time date backfill in internal/dateset) need it,
// and internal/scan cannot import internal/server.
package tagwriter

import (
	"github.com/tidecomb/tidecomb-server/internal/tagnormalize"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// WriteNormalizing writes the tag edits in place, self-healing files the
// server's TagLib/kid3 cannot author in place. If the write does not take
// effect it applies successively broader remedies via ffmpeg, retrying the
// write after each:
//
//   - Normalize — a QuickTime 'mdta'-handler file (keys or hybrid) a
//     normalizing scan has not yet reached, rewritten to standard iTunes tags.
//   - Canonicalize — a file that already reads as standard iTunes but whose
//     container an older TagLib rejects (e.g. old "Lavf53…" ffmpeg output),
//     re-laid into a form every TagLib accepts.
//   - Recreate — a file with no metadata box at all (common for a
//     camera-native .MOV — observed on Canon footage carrying no tags
//     whatsoever), given one via the same remux mechanism.
//
// So a working edit does not depend on the operator running a refresh scan
// first, nor on the local kid3/TagLib version. Each remedy is a no-op for
// files it does not apply to, so a genuine write failure (bad permissions,
// unsupported container) surfaces the original error unchanged. The caller
// has already established that the mount is writable.
//
// Every write goes through tagwrite.WriteSafe, which applies the edit to a
// copy and renames it into place whenever it would otherwise rewrite the
// file whole — so an interrupted write costs a temp file rather than the
// video, and an edit that cannot move any media is still written directly.
// protect raises that to tagwrite.Always (copy every time), the
// db.SettingAlwaysCopyTagWrites troubleshooting setting; it is off by
// default because it buys only the tag region and costs a full copy per
// edit.
func WriteNormalizing(abs string, fields tagwrite.Fields, protect tagwrite.Protection) (tagwrite.Route, error) {
	var route tagwrite.Route
	write := func(p string) error {
		var err error
		route, err = tagwrite.WriteSafe(p, fields, protect)
		return err
	}
	err := write(abs)
	if err == nil {
		return route, nil
	}
	for _, heal := range []func(string) (bool, error){tagnormalize.Normalize, tagnormalize.Canonicalize, tagnormalize.Recreate} {
		if changed, herr := heal(abs); herr == nil && changed {
			if err = write(abs); err == nil {
				return route, nil
			}
		}
	}
	return route, err
}
