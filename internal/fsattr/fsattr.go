// Package fsattr preserves a file's permission bits across an in-place
// rewrite.
//
// Every write path that edits a media file — kid3-cli tag writes, the
// chapter and tag-normalize remuxes — changes the file's *content*. The
// remux paths write an os.CreateTemp (mode 0600) and rename it over the
// original, so without a restore, a group- or world-readable video would
// silently become private to the server user after a chapter edit. mode is
// what this package restores.
//
// mtime is deliberately NOT preserved. It used to be, on the theory that
// mtime is user data — an exposed sort key (search.SortKeys) that other
// tools key off — so an edit shouldn't disturb it. That reasoning is
// exactly backwards for a backup or sync tool: rsync's default quick-check
// is size+mtime, so a metadata-only edit that doesn't resize the file and
// whose mtime was frozen is invisible to it — the file silently never
// reaches the backup again. Change detection deliberately does not depend
// on mtime advancing either way: every write path re-stats the file and
// updates its database record in the same request (scan.RefreshFile, and
// record() in internal/server/batch.go), and the scanner's witness for
// external changes is (mtime, size) plus the opt-in content check in
// `tidecomb scan --verify`.
//
// exiftool is not a caller: it preserves mode itself, and internal/photowrite
// no longer passes -P (mtime-preserve) for the same reason as above.
package fsattr

import "os"

// Preserve captures path's permission bits and returns a function that
// restores them onto whatever file occupies path when it runs. That
// indirection is what lets it wrap the remux paths, which replace the file
// wholesale via os.CreateTemp + os.Rename rather than writing in place.
//
// restore is always non-nil — including when Preserve fails — so callers
// can defer it unconditionally. It reports no error for the same reason
// organize.copyThenRemove ignores its own attribute-restore result: the
// write it follows has already succeeded, so failing to restore an
// attribute must not fail the edit, and every caller re-stats the file
// afterwards, so the database records whatever actually landed on disk.
func Preserve(path string) (restore func(), err error) {
	return PreserveTo(path, path)
}

// PreserveTo captures src's permission bits and returns a function that
// restores them onto dst.
//
// It exists because a container conversion writes its result under a
// *different name* (a.avi becomes a.mp4). Preserve closes over one path and
// restores onto whatever occupies it, so a converter using it would restore
// onto the source it just deleted — a silent no-op leaving every converted
// file with the temp file's default mode. Splitting the two paths makes
// that case expressible; Preserve is the src == dst special case.
//
// restore is always non-nil — including when the stat of src fails — so
// callers can defer it unconditionally. It reports no error for the same
// reason organize.copyThenRemove ignores its own attribute-restore result:
// the write it follows has already succeeded, so failing to restore an
// attribute must not fail the edit, and every caller re-stats the file
// afterwards, so the database records whatever actually landed on disk.
func PreserveTo(src, dst string) (restore func(), err error) {
	st, err := os.Stat(src)
	if err != nil {
		return func() {}, err
	}
	perm := st.Mode().Perm()

	return func() {
		cur, err := os.Stat(dst)
		if err != nil {
			return
		}
		if cur.Mode().Perm() != perm {
			_ = os.Chmod(dst, perm)
		}
	}, nil
}
