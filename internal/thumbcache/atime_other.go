//go:build !linux

package thumbcache

import (
	"os"
	"time"
)

// accessTime falls back to mtime on non-Linux platforms, where reading
// atime portably is not worth the per-OS stat plumbing (the deployment
// target is Linux containers).
func accessTime(info os.FileInfo) time.Time { return info.ModTime() }
