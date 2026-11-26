// Package trash owns a library's trash directory: where a file we are about
// to destroy goes, and the guarantee that putting one there can never
// overwrite another.
//
// The directory lives inside the library it came from, so retiring a file is
// a rename on one filesystem — atomic and instant, which is what multi-GB
// media needs. See TC-0020 for the contract.
package trash

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/staging"

	"github.com/tidecomb/tidecomb-server/internal/fsmove"
)

// Dir is the trash directory's name, relative to a library's base path.
//
// The leading dot is load-bearing: the scan walk skips dot-prefixed
// directories (internal/scan/scan.go), and that is the only thing keeping
// trashed files out of the index. A trashed file keeps its old csig, so if
// it were ever walked, move detection would match it against its own
// replacement and rewrite that record onto the trash path.
const Dir = ".tc-trash"

var (
	// ErrEscapes means the source is not inside the library root.
	ErrEscapes = errors.New("path escapes the library root")
	// ErrAlreadyTrashed means the source already lives in the trash.
	ErrAlreadyTrashed = errors.New("path is already in the trash")
	// ErrInStaging means the source is an in-flight upload.
	ErrInStaging = errors.New("path is in the upload staging directory")
)

// Rel reports absSrc's library-relative slash path.
//
// It refuses anything that escapes libRoot, and anything already under the
// trash — trashing a trashed file would nest .tc-trash/.tc-trash/… one level
// deeper on every attempt.
func Rel(libRoot, absSrc string) (string, error) {
	rel, err := filepath.Rel(libRoot, absSrc)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", ErrEscapes, absSrc)
	}
	slash := filepath.ToSlash(rel)
	if slash == Dir || strings.HasPrefix(slash, Dir+"/") {
		return "", fmt.Errorf("%w: %s", ErrAlreadyTrashed, slash)
	}
	// An in-flight upload is not a file anyone may act on: its bytes are
	// incomplete by definition, and the upload session — not the
	// filesystem — decides what happens to them. Trashing one would also
	// strand the session, which would then re-create the file.
	if slash == staging.Dir || strings.HasPrefix(slash, staging.Dir+"/") {
		return "", fmt.Errorf("%w: %s", ErrInStaging, slash)
	}
	return slash, nil
}

// Retire moves absSrc into libRoot's trash, mirroring its library-relative
// path, and returns the trashed file's path relative to libRoot — e.g.
// ".tc-trash/videos/2024/beach (2).mp4".
func Retire(libRoot, absSrc string) (string, error) {
	return RetireTo(filepath.Join(libRoot, Dir), libRoot, absSrc)
}

// RetireTo is Retire with an explicit trash root, for `tidecomb convert`'s
// --trash-dir, which may be absolute and on another filesystem.
//
// The returned path is relative to libRoot when the trash is inside it, and
// absolute otherwise.
func RetireTo(trashRoot, libRoot, absSrc string) (string, error) {
	rel, err := Rel(libRoot, absSrc)
	if err != nil {
		return "", err
	}
	dst, err := fsmove.MoveReserved(absSrc, trashRoot, rel)
	if err != nil {
		return "", err
	}
	if out, err := filepath.Rel(libRoot, dst); err == nil && !strings.HasPrefix(out, "..") {
		return filepath.ToSlash(out), nil
	}
	return dst, nil
}
