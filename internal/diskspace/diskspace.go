// Package diskspace reports free/total space on the filesystem backing a
// path, for Settings > Server's "is this server running out of room"
// question.
//
// This is a single statfs-class syscall, not a directory walk — cheap
// enough to call live on every settings page load, unlike the trash/cache/
// temp byte counts that are measured by a scheduled job and cached instead.
package diskspace

// Free reports the free and total bytes on the filesystem containing path.
//
// path need not be the filesystem root; the platform call resolves it to
// whichever mount it lives on. The implementation is platform-specific —
// see diskspace_unix.go and diskspace_windows.go — because Go's stdlib
// syscall.Statfs_t has different field types on Linux vs. Darwin (Bsize is
// int64 on one, uint32 on the other), and Windows has no Statfs at all.
func Free(path string) (free, total uint64, err error) {
	return free_(path)
}
