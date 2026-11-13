//go:build linux || darwin

package server

import "syscall"

// wOK is access(2)'s W_OK: test for write permission.
const wOK = 0x2

// pathWritable reports whether the server process can actually write in
// the directory at path — the real requirement for editing, since an
// in-place tag write must create a temp file there. access(2) with W_OK
// captures every blocker in one call: a read-only mount returns EROFS
// and a uid/permission mismatch (e.g. bind-mounted host media owned by a
// different user than the container runs as) returns EACCES. Both mean
// "not editable", so the UI disables the Edit action. Mode bits alone
// would be insufficient — a :ro bind mount still reports mode-writable.
//
// macOS gets the same probe as Linux: it is a shipping target via the
// Tidecomb Server.app DMG, where the equivalent case is a read-only or
// externally-owned volume rather than a bind mount.
func pathWritable(path string) bool {
	return syscall.Access(path, wOK) == nil
}
