//go:build linux

package thumbcache

import (
	"os"
	"syscall"
	"time"
)

// accessTime returns a file's last-access time (atime) on Linux, used
// by `cache prune` for least-recently-used eviction. Containers run on
// Linux with the default relatime mount, so atime advances on reads
// (at least daily), making it a good "last served" signal. Falls back
// to mtime if the underlying stat is unavailable.
func accessTime(info os.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Atim.Sec, st.Atim.Nsec)
	}
	return info.ModTime()
}
