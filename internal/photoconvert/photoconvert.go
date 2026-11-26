// Package photoconvert converts a photo into a modern delivery format —
// HEIC or JPEG — retiring the original into the library's trash and keeping
// the record id.
//
// It exists for one population above all: camera RAW. A CR2 is ten times
// the size of the JPEG it develops into, and once the keepers have been
// exported (which is how most people actually work) the originals are dead
// storage that is still worth looking at. Phase 1 made them visible;
// this makes them cheap.
//
// Unlike the container conversion in internal/scan, this is **lossy and
// subjective**: it is a develop, not a stream copy, so nothing here happens
// without an explicit user action, the plan is previewable before it runs,
// and the original is recoverable from the trash until the trash is emptied.
//
// The encode itself is delegated to a Backend — an external tool, exec'd
// rather than linked, like every other media tool in this project. That
// keeps the licensing posture unchanged (see the licensing note in
// TC-0024) and lets the
// container and the macOS bundle use entirely different engines.
package photoconvert

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/fsattr"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// Format is a conversion target.
type Format string

const (
	HEIC Format = "heic" // HEVC-in-HEIF: roughly half of JPEG at the same look
	JPEG Format = "jpeg" // universally readable, the safe default
)

// DefaultQuality is the encoder quality used when a request names none.
// 85 is the usual "visually lossless enough" point for both encoders and
// is what the dashboard offers; it is a knob, not a policy.
const DefaultQuality = 85

// ErrDestExists means the target name is already taken on disk. It is
// never overwritten: the sibling may be an earlier export the user made
// deliberately, and this action's whole safety story is that nothing is
// destroyed in place.
var ErrDestExists = errors.New("a file with the target name already exists")

// ErrNoBackend means no conversion tool is installed. Photo conversion is
// an optional capability, exactly like czkawka for similar-media detection:
// its absence disables the action rather than breaking anything.
var ErrNoBackend = errors.New("no photo conversion backend is installed (vips or sips)")

// ParseFormat maps the wire value to a Format. "jpg" is accepted as a
// synonym because it is what people type.
func ParseFormat(s string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "heic", "heif":
		return HEIC, nil
	case "jpeg", "jpg":
		return JPEG, nil
	}
	return "", fmt.Errorf("unknown photo format %q (want heic or jpeg)", s)
}

// Ext is the file extension a converted file takes.
func (f Format) Ext() string {
	if f == HEIC {
		return ".heic"
	}
	return ".jpg"
}

// IsTarget reports whether name is already in this format, so converting it
// would be a re-encode that only loses quality. Both spellings of each
// format count: a .heif is not converted to .heic, nor a .jpeg to .jpg.
func (f Format) IsTarget(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if f == HEIC {
		return ext == ".heic" || ext == ".heif"
	}
	return ext == ".jpg" || ext == ".jpeg"
}

// Backend encodes one photo into a target format. Implementations exec an
// external tool; they never link one.
type Backend interface {
	// Name identifies the tool, for diagnostics and the UI.
	Name() string
	// Available reports whether the tool is installed at all.
	Available() bool
	// Supports reports whether this build of the tool can write f.
	// Encoders are delegate-driven — a distro libvips may be compiled
	// without libheif — so "installed" and "can write HEIC" are separate
	// questions, and the UI must be able to offer only what will work.
	Supports(f Format) bool
	// Convert reads src and writes dst, which the caller has already
	// established does not exist. quality is 1..100.
	Convert(ctx context.Context, src, dst string, f Format, quality int) error
}

// backends are tried in order. sips is macOS's built-in, so the .app
// bundle ships no dependency of its own for this; vips is the
// Linux/container engine.
//
// Order only matters where both exist, which in practice is a Mac with
// Homebrew vips. sips wins there on measurement, not taste: it is ~5x
// faster (0.6s against 3.0s for the same 18 MP CR2, because Apple encodes
// HEVC on the M-series media engine while x265 is pure software), it
// produces a slightly smaller file at the same setting, and ImageIO's
// develop applies the noise reduction and tone curve that dcraw's does
// not. sips reports unavailable off darwin, so Linux still gets vips
// without a build tag. See TC-0162.
var backends = []Backend{sipsBackend{}, vipsBackend{}}

// Selected returns the backend that will be used, or nil when none is
// installed. The probe is memoized: it execs the tool to ask what it can
// save, which is too slow to repeat per file in a 2000-file batch.
//
// It is a variable so that tests — which must pass on a machine with
// neither encoder — can substitute a fake and restore it afterwards. Every
// other entry point here resolves the backend through it, so one
// substitution covers the whole package.
var Selected = sync.OnceValue(func() Backend {
	for _, b := range backends {
		if b.Available() {
			return b
		}
	}
	return nil
})

// Available reports whether any conversion backend is installed.
func Available() bool { return Selected() != nil }

// Supports reports whether the installed backend can write f.
func Supports(f Format) bool {
	b := Selected()
	return b != nil && b.Supports(f)
}

// BackendName is the installed backend's name, or "" when there is none.
func BackendName() string {
	if b := Selected(); b != nil {
		return b.Name()
	}
	return ""
}

// Options configures one conversion.
type Options struct {
	Format  Format
	Quality int // 1..100; 0 means DefaultQuality
	// Backend overrides the auto-selected tool. Tests set it; callers
	// should leave it nil.
	Backend Backend
	// Warnf reports a problem that happened *after* the replacement was
	// safely on disk — a trash move or an index update that failed. These
	// are not conversion failures (the user's file was converted) but they
	// leave the library in a state worth knowing about.
	//
	// It is a callback rather than a package-level sink so this package stays
	// free of the server's dependencies and tests stay order-independent — the
	// same pattern as scan.MetaOptions.OnFailure. Defaults to slog.
	Warnf func(format string, args ...any)
}

func (o Options) quality() int {
	switch {
	case o.Quality <= 0:
		return DefaultQuality
	case o.Quality > 100:
		return 100
	default:
		return o.Quality
	}
}

func (o Options) warnf(format string, args ...any) {
	if o.Warnf != nil {
		o.Warnf(format, args...)
		return
	}
	slog.Warn(fmt.Sprintf(format, args...))
}

// Target is the library-relative path rel converts to: the same name with
// the format's extension. It is a pure function so the plan a summary
// shows and the path the apply writes cannot disagree.
func Target(rel string, f Format) string {
	return strings.TrimSuffix(rel, filepath.Ext(rel)) + f.Ext()
}

// Convert converts one indexed photo, returning its new library-relative
// path.
//
// The sequence is the one internal/scan's container conversion established,
// and every step of it is load-bearing:
//
//  1. Encode to a sibling. The original is untouched, so a failure here
//     costs nothing.
//  2. Retire the original into the library trash — only once the
//     replacement exists.
//  3. Move the *existing record* onto the new path and re-extract it.
//
// Step 3 is not an optimization. The path changes with the extension and
// csig cannot match across a re-encode (it folds in file size, which always
// changes), so leaving it to the next scan would purge the old row and add
// a new one under a fresh id — and because collection_items.file_id has no
// foreign key by design, the file would silently drop out of every
// collection it belonged to.
//
// A file with no record is converted anyway and simply indexed as new by
// the next scan: there is no id to preserve.
func Convert(ctx context.Context, s *db.Store, lib config.Library, rel string, opts Options) (string, error) {
	backend := opts.Backend
	if backend == nil {
		backend = Selected()
	}
	if backend == nil {
		return "", ErrNoBackend
	}
	if !backend.Supports(opts.Format) {
		return "", fmt.Errorf("%s cannot write %s", backend.Name(), opts.Format)
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: %s", trash.ErrEscapes, rel)
	}
	src := filepath.Join(lib.Path, filepath.FromSlash(rel))
	newRel := Target(rel, opts.Format)
	dst := filepath.Join(lib.Path, filepath.FromSlash(newRel))

	if _, err := os.Stat(dst); err == nil {
		return "", ErrDestExists
	}
	// Capture the original's mode before the encode, to restore onto the
	// converted file below. mtime is not captured — see the restore call
	// site for why.
	restoreAttrs, _ := fsattr.PreserveTo(src, dst)

	if err := backend.Convert(ctx, src, dst, opts.Format, opts.quality()); err != nil {
		// A tool that failed part-way leaves a truncated image behind, and
		// an unreadable sibling is worse than no sibling: the next attempt
		// would refuse it as ErrDestExists.
		os.Remove(dst)
		return "", err
	}
	// Carry the original's mode onto the replacement — the result lands
	// under a *different* name, so PreserveTo (rather than Preserve) is
	// what makes restoring onto it expressible at all. mtime is
	// deliberately NOT carried across: a converted file's mtime is its
	// conversion time, same as every other write path in this project. A
	// converted photo's date-taken lives in its date tag (extracted from
	// EXIF/XMP the backend preserves through the encode, or backfilled from
	// the pre-conversion mtime by the scan's backfill setting — see
	// internal/dateset — before conversion ever runs), not in mtime.
	//
	// Two caches key off the file's identity and must not confuse the
	// replacement with the original — the thumbnail cache and the
	// browser's copy of the stream URL, whose id does not change either.
	// mtime alone now disambiguates them (conversion always changes it, no
	// longer carrying it across), but both also key on size; see
	// server/media.go.
	restoreAttrs()

	if _, err := trash.Retire(lib.Path, src); err != nil {
		// The replacement is good; only the original could not be moved
		// aside. Say so — the library now holds both, and the next run
		// refuses this file because its target name is taken.
		opts.warnf("photoconvert: converted %s but could not retire the original: %v", rel, err)
	}
	if err := reindex(ctx, s, lib, rel, newRel, dst); err != nil {
		opts.warnf("photoconvert: converted %s but the index update failed: %v", rel, err)
	}
	return newRel, nil
}

// reindexMu serializes the database half of a conversion.
//
// Convert is called from several goroutines at once (the server converts a
// batch in parallel, which is worth most of a 10x where the encoder cannot
// thread itself). Concurrent conversions used to hit "database is locked":
// a deferred transaction that had read could not wait for the one writer.
// Write transactions are BEGIN IMMEDIATE now (db.Open, TC-0184), so that
// failure is gone store-wide — but because a failed reindex is only a
// warning (the file *was* converted), its visible result was a converted
// photo whose record still pointed at the original path: exactly the id
// loss this package exists to prevent, arriving quietly. The lock stays,
// because the lookup, move and refresh below are three separate calls
// that must not interleave with another conversion's.
//
// Serializing costs nothing worth measuring: the encode is seconds and this
// is a few small statements.
var reindexMu sync.Mutex

// reindex moves the existing record onto the converted file and re-extracts
// it, so the conversion is invisible to everything that referenced the file
// by id. RefreshFile must follow MoveFile: it resolves the path from the
// record, so refreshing first would stat a file that no longer exists — and
// it tolerates a failed stat, so that would fail silently.
func reindex(ctx context.Context, s *db.Store, lib config.Library, oldRel, newRel, dst string) error {
	if s == nil {
		return nil
	}
	reindexMu.Lock()
	defer reindexMu.Unlock()
	id, ok, err := s.FileIDByPath(ctx, lib.ID, oldRel)
	if err != nil || !ok {
		return err
	}
	info, err := os.Stat(dst)
	if err != nil {
		return err
	}
	if err := s.MoveFile(ctx, lib.ID, id, newRel, info.Size(), info.ModTime().Unix()); err != nil {
		return err
	}
	// Re-extraction also recomputes csig, which is mandatory after a
	// rewrite of a file's bytes or a later `mv` of it loses the record id.
	// This is a photo path, so the integrity check RefreshFile also returns
	// is always false/0 (integrityCheckable is MP4-only) — nothing to do
	// with it here.
	_, _, err = scan.RefreshFile(ctx, s, lib, id)
	return err
}
