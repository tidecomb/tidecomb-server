//go:build !windows

package diskspace

import "golang.org/x/sys/unix"

// free_ implements Free for Linux and macOS. golang.org/x/sys/unix.Statfs_t
// normalizes the field types that differ between the two platforms in the
// raw syscall.Statfs_t (Bsize is int64 on Linux, uint32 on Darwin), so one
// implementation covers both.
func free_(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Bavail * bsize, st.Blocks * bsize, nil
}
