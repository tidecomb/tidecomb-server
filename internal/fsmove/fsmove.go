// Package fsmove relocates a file on disk, transparently handling the two
// cases a bare os.Rename gets wrong: a destination that already exists, and
// a destination on another filesystem.
//
// It exists as its own package because both internal/server (organize) and
// internal/scan (convert, via internal/trash) need it, and scan cannot
// import server.
package fsmove

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrDestExists signals that a move's destination already exists on disk,
// so the source was left untouched rather than overwritten.
var ErrDestExists = errors.New("destination already exists")

// ErrEscapesRoot signals that a relative destination resolved outside the
// root it was supposed to be under.
var ErrEscapesRoot = errors.New("destination escapes its root")

// maxCandidates bounds the collision search, so a permissions problem or a
// pathological directory surfaces as an error instead of spinning.
const maxCandidates = 1000

// Move relocates src to dst, creating parent directories. It refuses to
// overwrite an existing destination (os.Rename would silently clobber it),
// and falls back to a copy+remove across filesystem boundaries (rename
// returns EXDEV), which the user's removable media can hit.
//
// The existence check is not race-free on its own. Callers that need a hard
// guarantee reserve the name first and use MoveOnto.
func Move(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(dst); err == nil {
		return ErrDestExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return rename(src, dst, false)
}

// MoveOnto relocates src onto dst, which is expected to already exist
// because the caller reserved it.
//
// It therefore replaces the destination rather than refusing it. The
// anti-clobber guarantee lives in whatever reserved the name — see its
// now-local partner Reserve — and NOT here: calling this with an unreserved
// destination silently destroys whatever was there.
func MoveOnto(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return rename(src, dst, true)
}

// Reserve claims a free name under root mirroring the relative path rel,
// creating parent directories, and returns the absolute path.
//
// The name is claimed by creating an empty placeholder with O_EXCL rather
// than by checking whether it is taken: a stat-then-rename probe is racy, and
// two concurrent callers of the same relative path would both see the slot
// free and the second would silently clobber the first. The placeholder is
// the lock. Callers commit with MoveOnto, which replaces it.
//
// A taken name gets a numeric suffix before the extension: x.mp4, x (2).mp4.
func Reserve(root, rel string) (string, error) {
	base := filepath.Join(root, filepath.FromSlash(rel))
	// filepath.Join cleans, so a rel carrying ".." resolves to somewhere
	// outside root and the reservation — and the move onto it — would
	// happen there. Every caller today builds rel from paths the server
	// already trusts, but this is the single choke point through which
	// organize, the move action and the trash all place files, so the check
	// belongs here rather than in each of them. Fail closed: a destination
	// that is not under its own root is never what was meant.
	if !within(root, base) {
		return "", fmt.Errorf("%w: %s", ErrEscapesRoot, rel)
	}
	if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
		return "", err
	}
	dir, name := filepath.Split(base)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	// filepath.Ext(".hidden") is the whole name, which would otherwise
	// disambiguate to " (2).hidden".
	if stem == "" {
		stem, ext = name, ""
	}
	for n := 1; n <= maxCandidates; n++ {
		cand := base
		if n > 1 {
			cand = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
		}
		// 0o600 because the placeholder is transient: the rename that
		// replaces it carries the source's mode, and a failed move removes
		// it. It is never left visible with the wrong permissions.
		f, err := os.OpenFile(cand, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			f.Close()
			return cand, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("fsmove: no free name for %s after %d attempts", rel, maxCandidates)
}

// MoveReserved reserves a free name under root mirroring rel, then moves src
// onto it, returning the final absolute path (which may carry a numeric
// suffix if the reserved name collided). On a failed move it drops the
// reservation so a retry can reuse the name rather than being pushed to
// " (2)".
//
// This is the reserve → move → cleanup sequence a caller that needs the
// anti-clobber guarantee wants: internal/trash.RetireTo and the server's
// move action's on_conflict:"rename" both use it.
func MoveReserved(src, root, rel string) (string, error) {
	dst, err := Reserve(root, rel)
	if err != nil {
		return "", err
	}
	if err := MoveOnto(src, dst); err != nil {
		os.Remove(dst)
		return "", err
	}
	return dst, nil
}

func rename(src, dst string, replace bool) error {
	if err := os.Rename(src, dst); err != nil {
		if isCrossDevice(err) {
			return copyThenRemove(src, dst, replace)
		}
		return err
	}
	return nil
}

// isCrossDevice reports whether a rename failed because src and dst are on
// different filesystems.
func isCrossDevice(err error) bool {
	var le *os.LinkError
	if errors.As(err, &le) {
		return errors.Is(le.Err, syscall.EXDEV)
	}
	return errors.Is(err, syscall.EXDEV)
}

// copyThenRemove copies src to dst with the source's permissions, fsyncs it,
// then removes the source. Used only for cross-filesystem moves.
//
// dst's mtime is deliberately left as the copy produced it (i.e. now),
// rather than restored to match src — a frozen mtime is invisible to
// backup/sync tools that key change detection off it.
//
// When replace is false it never overwrites (O_EXCL); when true it truncates
// the destination the caller reserved.
func copyThenRemove(src, dst string, replace bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if replace {
		flags = os.O_WRONLY | os.O_TRUNC
	}
	out, err := os.OpenFile(dst, flags, st.Mode().Perm())
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrDestExists
		}
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		cleanup(dst, replace)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		cleanup(dst, replace)
		return err
	}
	if err := out.Close(); err != nil {
		cleanup(dst, replace)
		return err
	}
	// A reserved destination was created with the reserver's mode, not the
	// source's, so set it explicitly.
	if replace {
		_ = os.Chmod(dst, st.Mode().Perm())
	}
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("copied to destination but could not remove source: %w", err)
	}
	return nil
}

// cleanup removes a partial copy. A reserved destination is left in place
// (emptied) rather than removed, so the reservation still holds the name
// while the caller decides what to do.
func cleanup(dst string, reserved bool) {
	if !reserved {
		os.Remove(dst)
	}
}

// within reports whether path is root itself or lies beneath it.
//
// Lexical, deliberately: both sides are already cleaned by filepath.Join,
// and resolving symlinks here would turn a cheap invariant into a syscall
// per candidate — and into a different check, since a library whose media
// directory is legitimately a symlink would start failing.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
