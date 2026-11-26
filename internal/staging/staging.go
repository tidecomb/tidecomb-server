// Package staging owns <library>/.tc-staging, where uploaded bytes live
// while they are still incomplete.
//
// It is the on-disk half of an upload; the authoritative record of what
// those bytes are meant to be — declared size, declared signature, how far
// the client has got — is the control-plane upload_sessions table. Neither
// half is useful alone: the file is the bytes, the row is the promise
// about the bytes.
package staging

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Dir is the per-library staging directory.
//
// Three properties, each load-bearing:
//
//   - **Inside the library.** Commit is then os.Rename on one filesystem:
//     atomic and instant. Staging under --data-dir would make fsmove fall
//     back to copyThenRemove on EXDEV, turning "atomic commit" into a
//     multi-minute copy of a 4 GB video that can tear halfway.
//   - **Dot-prefixed.** The scan walk skips dot directories, which is the
//     only thing keeping a half-uploaded file out of the index. This is
//     not tidiness: a partial file has a perfectly VALID csig over its
//     partial bytes, so indexing one lets a later scan's move detection
//     rewrite a live record onto it — the same hazard .tc-trash documents.
//   - **The file keeps a real extension.** scan.KindForExt works and
//     exiftool/ffprobe get what they expect. A ".part" suffix would force
//     content sniffing, and the CR2 lesson — a CR2 *is* a TIFF, so
//     sniffing picks the wrong loader — is why that is the wrong trade.
const Dir = ".tc-staging"

var (
	// ErrEscapes means the path is not inside the library root.
	ErrEscapes = errors.New("path escapes the library root")
	// ErrInStaging means the path is already inside staging.
	ErrInStaging = errors.New("path is in the upload staging directory")
)

// maxExtLen bounds a client-declared extension. Nothing legitimate is
// close: ".jpeg" is 5, ".heic" is 5.
const maxExtLen = 16

// Root is the library's staging directory.
func Root(libRoot string) string { return filepath.Join(libRoot, Dir) }

// SafeExt extracts a filesystem-safe extension from a client-declared
// filename, including the leading dot, or "" if there is none worth using.
//
// **This is a security boundary, not a convenience.** The filename comes
// from the client, and the result is concatenated into a path on the
// server's disk. Anything but a short run of alphanumerics is dropped
// rather than escaped: an extension is the one part of a client-supplied
// name this package needs, so it takes that and invents the rest.
//
// A related hazard lives in internal/layout, which appends Fields.Ext raw
// after scrubbing everything else. It is not exploitable today because
// every caller sets Ext from filepath.Ext, which cannot return a path
// separator — but Render neither states nor enforces that invariant. See
// TC-0040.
func SafeExt(filename string) string {
	ext := filepath.Ext(filepath.Base(filename))
	if ext == "" || ext == "." || len(ext) > maxExtLen {
		return ""
	}
	for _, r := range ext[1:] {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		default:
			return ""
		}
	}
	return ext
}

// Path is where a session's bytes live.
//
// The session id is the filename, which is what makes concurrent uploads
// from one device free: two files both named IMG_0001.HEIC never contend,
// because neither one's name reaches the disk.
// LibRel returns the staged file's library-relative, slash-separated path.
//
// It is deliberately not Rel: Rel is a guard that *refuses* a path inside
// the staging directory, because nothing that walks a library may descend
// into it. This is for the one caller that legitimately addresses a staged
// file by its library-relative name — the commit step, whose metadata
// extractors join a library root to a relative path themselves.
func LibRel(sessionID, ext string) string {
	return path.Join(Dir, sessionID+ext)
}

func Path(libRoot, sessionID, ext string) string {
	return filepath.Join(Root(libRoot), sessionID+ext)
}

// Rel reports absPath's library-relative slash path, refusing anything
// that escapes the root or sits inside staging.
func Rel(libRoot, absPath string) (string, error) {
	rel, err := filepath.Rel(libRoot, absPath)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", ErrEscapes, absPath)
	}
	slash := filepath.ToSlash(rel)
	if slash == Dir || strings.HasPrefix(slash, Dir+"/") {
		return "", fmt.Errorf("%w: %s", ErrInStaging, slash)
	}
	return slash, nil
}

// Ensure creates the staging directory.
func Ensure(libRoot string) error {
	return os.MkdirAll(Root(libRoot), 0o755)
}

// Usage totals the staging directory's contents, for reporting beside the
// trash sizes on Settings > Server. An unmanaged directory quietly growing
// inside a user's library is exactly what the trash plan warns about.
//
// A missing directory is not an error — it means nothing has been
// uploaded, which is the common case.
func Usage(libRoot string) (bytes int64, files int64, err error) {
	root := Root(libRoot)
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		bytes += info.Size()
		files++
		return nil
	})
	if err != nil && os.IsNotExist(err) {
		return 0, 0, nil
	}
	return bytes, files, err
}

// Remove deletes one session's staged bytes. A missing file is not an
// error: abandoning a session that never received a byte is normal.
func Remove(libRoot, sessionID, ext string) error {
	err := os.Remove(Path(libRoot, sessionID, ext))
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}
