//go:build !linux && !darwin

package server

// pathWritable assumes a writable mount on platforms without the
// access(2) probe; the deployment targets are Linux containers and the
// macOS app bundle, both covered by writable_unix.go.
func pathWritable(path string) bool { return true }
