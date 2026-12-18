// Package thumbcache maintains the on-demand thumbnail/preview cache the
// server renders into ({data-dir}/thumbs).
//
// The server caches a render forever, keyed by the source file's id and
// mtime, and nothing invalidates an entry: a re-tagged file changes its
// mtime and orphans every thumbnail it had. This is the eviction pass,
// shared by the `tidecomb cache prune` CLI command and the background
// scheduler's thumb_evict job so the two cannot drift.
package thumbcache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
)

// DefaultMaxAge is how long an unused render is kept before it is evicted
// as cold. Re-rendering costs one ffmpeg/libheif invocation on the next
// request, so this can be aggressive.
const DefaultMaxAge = 720 * time.Hour // 30 days

// HoverMaxAge is DefaultMaxAge's counterpart for the hover-preview
// slideshow's frame cache ("hover" kind, internal/server/hoverpreview.go):
// shorter than a thumbnail's 30 days because a hover frame is worth about
// 9 KB and 0.1 s to rebuild (the video hover preview item's finding 2), so
// there is little reason to hold one that has not been used in two weeks.
// A constant, not a setting — see that item's stage 3 decision list for why
// this one stays fixed while frame count/width/interval do not.
const HoverMaxAge = 336 * time.Hour // 14 days

// KeyframesMaxAge is DefaultMaxAge's counterpart for the video cutter's
// keyframe index cache ("keyframes" kind, internal/server/keyframes.go).
// Longer than DefaultMaxAge, not shorter like HoverMaxAge: the reasoning is
// the mirror image of hover's. A hover frame is cheap to rebuild (~9KB,
// ~0.1s) so an aggressive 14-day age costs little; a keyframe index is a
// whole-file read that can run into minutes over the maintainer's SMB
// shares (the video cutter item's finding 3), while the cached JSON itself
// is a few KB at most — so here it is cheap to keep and expensive to
// rebuild, and the age should favor keeping it.
const KeyframesMaxAge = 2160 * time.Hour // 90 days

// WaveMaxAge is DefaultMaxAge's counterpart for the waveform cache ("wave"
// kind, internal/server/waveform.go). Copies KeyframesMaxAge's value and
// reasoning wholesale rather than deriving a third number: a waveform
// render is the same shape of cost as a keyframe index — a whole-file
// audio decode that can run into minutes over the maintainer's SMB shares
// (the enhance-subtitles item's finding 7) — while the cached JSON is a
// few KB at most, so here too it is cheap to keep and expensive to
// rebuild, and the age should favor keeping it.
const WaveMaxAge = 2160 * time.Hour // 90 days

// TempPrefixes are the in-flight render temps the server writes into the
// cache directory before renaming them into place (internal/server/media.go,
// internal/server/keyframes.go, internal/server/waveform.go). A crash
// between create and rename leaves one behind, and because they are
// dot-prefixed nothing ever surfaces them.
var TempPrefixes = []string{".img-", ".heic-", ".jpegfull-", ".keyframes-", ".wave-"}

// MinTempAge is the age below which a render temp is assumed live. A HEIC
// full-size decode takes seconds, not hours, so this is generous.
const MinTempAge = time.Hour

// Result tallies one prune pass.
type Result struct {
	Removed      int
	RemovedBytes int64
	Kept         int
	KeptBytes    int64
	Orphan       int
	Stale        int
	Cold         int
	Temps        int // abandoned in-flight render temps
}

// entry is one parsed cache file.
type entry struct {
	path  string
	id    string // source file id (24-hex)
	kind  string // "thumb640", "hover320", "jpegfull", ... — see ParseName
	mtime int64  // source mtime baked into the render
	size  int64
	atime time.Time
}

// Prune scans thumbDir, cross-references the database, and removes
// orphaned, stale and cold renders plus abandoned temps. maxAge <= 0
// disables age-based eviction. dryRun tallies without removing anything.
//
// Files that do not match the cache naming scheme are left strictly alone:
// the directory is the user's data dir, and deleting something we do not
// recognize is not ours to do.
func Prune(ctx context.Context, store *db.Store, thumbDir string, maxAge time.Duration, dryRun bool) (*Result, error) {
	dirents, err := os.ReadDir(thumbDir)
	if err != nil {
		if os.IsNotExist(err) {
			return &Result{}, nil // nothing rendered yet
		}
		return nil, fmt.Errorf("reading cache dir %s: %w", thumbDir, err)
	}

	res := &Result{}
	var entries []entry
	idSet := make(map[string]struct{})
	tempCutoff := time.Now().Add(-MinTempAge)

	for _, de := range dirents {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		info, err := de.Info()
		if err != nil {
			continue // vanished mid-scan
		}
		if isTempName(name) {
			if info.ModTime().After(tempCutoff) {
				continue // a render may still be writing it
			}
			path := filepath.Join(thumbDir, name)
			if !dryRun {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					continue
				}
			}
			res.Temps++
			res.Removed++
			res.RemovedBytes += info.Size()
			continue
		}
		id, kind, mtime, ok := ParseName(name)
		if !ok {
			continue // not one of ours — leave it alone
		}
		entries = append(entries, entry{
			path:  filepath.Join(thumbDir, name),
			id:    id,
			kind:  kind,
			mtime: mtime,
			size:  info.Size(),
			atime: accessTime(info),
		})
		idSet[id] = struct{}{}
	}

	current, err := currentMtimes(ctx, store, idSet)
	if err != nil {
		return nil, err
	}

	cutoff := time.Now().Add(-maxAge)
	// hoverCutoff and keyframesCutoff use their own constants
	// unconditionally rather than scaling with the passed-in maxAge: both
	// ages are constants (see HoverMaxAge, KeyframesMaxAge), not something
	// --max-age is meant to narrow or widen. They still respect maxAge<=0
	// as the single "disable age-based eviction entirely" escape hatch, so
	// that flag keeps one meaning for every kind.
	hoverCutoff := time.Now().Add(-HoverMaxAge)
	keyframesCutoff := time.Now().Add(-KeyframesMaxAge)
	waveCutoff := time.Now().Add(-WaveMaxAge)
	for _, e := range entries {
		reason := "" // "", orphan, stale, cold
		if curMtime, ok := current[e.id]; !ok {
			reason = "orphan"
		} else if curMtime != e.mtime {
			reason = "stale"
		} else if maxAge > 0 {
			ageCutoff := cutoff
			switch {
			case strings.HasPrefix(e.kind, "hover"):
				ageCutoff = hoverCutoff
			case e.kind == "keyframes":
				ageCutoff = keyframesCutoff
			case strings.HasPrefix(e.kind, "wave"):
				ageCutoff = waveCutoff
			}
			if e.atime.Before(ageCutoff) {
				reason = "cold"
			}
		}
		if reason == "" {
			res.Kept++
			res.KeptBytes += e.size
			continue
		}
		if !dryRun {
			if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("removing %s: %w", e.path, err)
			}
		}
		res.Removed++
		res.RemovedBytes += e.size
		switch reason {
		case "orphan":
			res.Orphan++
		case "stale":
			res.Stale++
		case "cold":
			res.Cold++
		}
	}
	return res, nil
}

// currentMtimes returns id -> current source mtime for the ids that still
// exist in the database, queried in chunks to bound the number of bound
// parameters per statement.
func currentMtimes(ctx context.Context, store *db.Store, idSet map[string]struct{}) (map[string]int64, error) {
	out := make(map[string]int64, len(idSet))
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	const chunk = 900
	for start := 0; start < len(ids); start += chunk {
		batch := ids[start:min(start+chunk, len(ids))]
		m, err := store.FileMtimes(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("querying files: %w", err)
		}
		for id, mt := range m {
			out[id] = mt
		}
	}
	return out, nil
}

// ParseName parses a cache file name and returns the source file id, the
// render kind ("thumb640", "hover320", "jpegfull", ...), and the source
// mtime baked into the render. ok is false for any name that does not fit
// the scheme. kind is what lets a caller tell hover-preview frames apart
// from every other render without re-deriving the naming scheme itself —
// added for the video hover-preview item's stage 3, which needs a shorter
// cold age and a separate byte cap for the "hover" kind alone.
//
// Four shapes exist, written by internal/server/media.go,
// internal/server/hoverpreview.go, internal/server/keyframes.go and
// internal/server/waveform.go:
//
//	{kind}{maxEdge}-{id}-{mtime}-{size}-{t}.jpg   thumb640-…, view3840-…, full6000-…, hover320-…
//	{kind}{maxEdge}-{id}-{mtime}-{t}.jpg          the same, before size joined the key
//	jpegfull-{id}-{mtime}.jpg                     the HEIC full-size download
//	keyframes-{id}-{mtime}-{size}.json            the video cutter's keyframe index
//	wave{buckets}-{id}-{mtime}-{size}.json        the waveform's peak array
//
// A name this function cannot parse is skipped by Prune as "not one of
// ours", so every shape the server writes must be listed here — and this
// is the second time that has been got wrong. The first was requiring the
// first segment to be exactly "thumb" or "view", which matched nothing,
// since the server has always appended the max edge; the kind is matched
// as letters plus optional digits because of it. The second was adding
// size to serveImage's cache key without adding the resulting five-segment
// form here, which silently stopped the cache evicting anything at all.
// The four-segment form is kept so entries written before that change are
// still prunable — they are exactly the ones most worth collecting.
//
// keyframes-{id}-{mtime}-{size}.json and wave{buckets}-{id}-{mtime}-{size}.json
// are fourth-segment shapes that look structurally identical to the
// pre-size {kind}{maxEdge}-{id}-{mtime}-{t} shape above (four
// dash-separated parts, last one numeric) — the .json extension is what
// tells them apart from every image kind, since both have a size
// (finding 19/finding 7: mtime+size is what makes the cache correct
// across a rewrite) but no per-request seek timestamp.
//
// The rule, for whoever changes the key next: a new cache name is not done
// until it round-trips through ParseName in a test.
func ParseName(name string) (id string, kind string, mtime int64, ok bool) {
	if base, found := strings.CutSuffix(name, ".json"); found {
		parts := strings.Split(base, "-")
		if len(parts) != 4 || !isJSONKind(parts[0]) || !isDigits(parts[3]) {
			return "", "", 0, false
		}
		return parseIDAndMtime(parts)
	}
	base, found := strings.CutSuffix(name, ".jpg")
	if !found {
		return "", "", 0, false
	}
	parts := strings.Split(base, "-")
	switch len(parts) {
	case 3:
		// jpegfull-{id}-{mtime}: no seek timestamp, since a photo has none.
		if parts[0] != "jpegfull" {
			return "", "", 0, false
		}
	case 4:
		// {kind}{maxEdge}-{id}-{mtime}-{t}
		if !isKind(parts[0]) {
			return "", "", 0, false
		}
		if _, err := strconv.ParseFloat(parts[3], 64); err != nil {
			return "", "", 0, false // t must be numeric
		}
	case 5:
		// {kind}{maxEdge}-{id}-{mtime}-{size}-{t}
		if !isKind(parts[0]) {
			return "", "", 0, false
		}
		if !isDigits(parts[3]) {
			return "", "", 0, false // size is a byte count
		}
		if _, err := strconv.ParseFloat(parts[4], 64); err != nil {
			return "", "", 0, false // t must be numeric
		}
	case 6:
		// {kind}{maxEdge}-{id}-{mtime}-{size}-{t}-r{rev}
		if !isKind(parts[0]) || !isDigits(parts[3]) {
			return "", "", 0, false
		}
		if _, err := strconv.ParseFloat(parts[4], 64); err != nil {
			return "", "", 0, false // t must be numeric
		}
		if rev, found := strings.CutPrefix(parts[5], "r"); !found || !isDigits(rev) {
			return "", "", 0, false
		}
	default:
		return "", "", 0, false
	}
	return parseIDAndMtime(parts)
}

// nanoThreshold separates the two units a name's mtime can be in: images are
// keyed by nanoseconds, the other kinds (and renders made before that) by
// seconds. As seconds it is some 30,000 years away.
const nanoThreshold = 1_000_000_000_000

// parseIDAndMtime validates and extracts the {id}/{mtime} pair every shape
// shares at parts[1]/parts[2], and returns kind (parts[0]). mtime is returned
// in seconds, which is what a record holds.
func parseIDAndMtime(parts []string) (id string, kind string, mtime int64, ok bool) {
	if !isHexID(parts[1]) {
		return "", "", 0, false
	}
	mt, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return "", "", 0, false
	}
	if mt >= nanoThreshold {
		mt /= int64(time.Second)
	}
	return parts[1], parts[0], mt, true
}

// isKind reports whether s is a render kind with its optional max-edge
// suffix: "thumb", "thumb640", "view3840", "full6000", "hover320". Matching
// the shape rather than an allow-list of sizes means a new entry in the
// server's ?w= allow-list does not silently become unprunable — only a new
// *kind* has to be added here.
//
// "hover" (internal/server/hoverpreview.go) is the video hover-preview
// slideshow's frame cache — a distinct kind from "thumb" specifically so it
// can carry its own, shorter cold age (HoverMaxAge) and its own byte cap
// (EnforceHoverCap) rather than sharing thumb's 30-day DefaultMaxAge.
func isKind(s string) bool {
	for _, kind := range []string{"thumb", "view", "full", "hover"} {
		if size, ok := strings.CutPrefix(s, kind); ok {
			return size == "" || isDigits(size)
		}
	}
	return false
}

// isJSONKind is isKind's counterpart for the two .json cache shapes:
// "keyframes" (no parameter — a probe is always whole-file) and
// "wave{buckets}" (the requested bucket count baked into the name, the
// same way an image kind carries its max edge).
func isJSONKind(s string) bool {
	if s == "keyframes" {
		return true
	}
	if size, ok := strings.CutPrefix(s, "wave"); ok {
		return size == "" || isDigits(size)
	}
	return false
}

// isDigits reports whether s is a non-empty run of ASCII digits.
func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// isHexID reports whether s is a 24-character hex file id.
func isHexID(s string) bool {
	if len(s) != 24 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// isTempName reports whether name is an in-flight render temp.
func isTempName(name string) bool {
	for _, p := range TempPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// --- hover-preview cache governance (video hover preview item, stage 3) ---
//
// Age-based eviction above (Prune, HoverMaxAge) bounds a hover frame by how
// long it sits unused. It does not bound the cache by size: a library that
// is only ever browsed, never left alone long enough for anything to go
// cold, would otherwise grow without limit. The functions below are the
// other half — a byte ceiling enforced by removing the coldest (lowest
// atime) entries first, independent of whether the database still
// considers them valid.

// hoverEntry is one parsed hover-kind cache file, with the fields the
// governance functions below need: HoverCacheBytes only sums size,
// EnforceHoverCap additionally orders by atime, and ClearHoverCache
// filters by id — kept as one shared struct/scan rather than three so a
// change to what counts as "hover" (isKind) only has one place to go wrong.
type hoverEntry struct {
	path  string
	id    string
	size  int64
	atime time.Time
}

// hoverEntries lists every hover-kind cache file in thumbDir. A missing
// directory is not an error, mirroring Prune's own "nothing rendered yet".
func hoverEntries(thumbDir string) ([]hoverEntry, error) {
	dirents, err := os.ReadDir(thumbDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading cache dir %s: %w", thumbDir, err)
	}
	var out []hoverEntry
	for _, de := range dirents {
		if de.IsDir() {
			continue
		}
		id, kind, _, ok := ParseName(de.Name())
		if !ok || !strings.HasPrefix(kind, "hover") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue // vanished mid-scan
		}
		out = append(out, hoverEntry{
			path:  filepath.Join(thumbDir, de.Name()),
			id:    id,
			size:  info.Size(),
			atime: accessTime(info),
		})
	}
	return out, nil
}

// HoverCacheBytes reports the hover-preview frame cache's current size —
// used to seed the server's in-memory byte counter at startup, from the
// same kind of directory walk Prune already does for the combined
// thumb_cache_bytes figure, so the continuous cap check (EnforceHoverCap)
// has a correct starting point before the first frame of a session renders.
func HoverCacheBytes(thumbDir string) (bytes int64, files int, err error) {
	entries, err := hoverEntries(thumbDir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		bytes += e.size
	}
	return bytes, len(entries), nil
}

// EnforceHoverCap removes hover-preview frames, coldest atime first, until
// the kind's total size is at or under maxBytes. Unlike Prune this does not
// consult the database at all: a cap sweep is not asking whether an entry
// is still wanted, only whether there is room for it, so an entry can be
// evicted here long before it would ever go cold or orphan under Prune's
// own rules. Called both continuously (on the write path, once the
// in-memory counter suggests the cap has been crossed) and from the
// weekly thumb_evict job, so a server that never crosses the cap between
// hovers still converges.
func EnforceHoverCap(thumbDir string, maxBytes int64) (removedBytes int64, removedFiles int, keptBytes int64, keptFiles int, err error) {
	entries, err := hoverEntries(thumbDir)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var total int64
	for _, e := range entries {
		total += e.size
	}
	if total <= maxBytes {
		return 0, 0, total, len(entries), nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].atime.Before(entries[j].atime) })
	kept := len(entries)
	for _, e := range entries {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
			return removedBytes, removedFiles, total, kept, fmt.Errorf("removing %s: %w", e.path, err)
		}
		total -= e.size
		removedBytes += e.size
		removedFiles++
		kept--
	}
	return removedBytes, removedFiles, total, kept, nil
}

// ClearHoverCache removes hover-preview cache entries outright — the
// "Clear hover preview cache" settings actions, both global and
// per-library. ids == nil clears every hover entry server-wide; a non-nil
// set clears only entries whose source file id is a member. thumbcache
// does not resolve library membership itself (it has no notion of a
// library), so the caller hands over the id set already built — for the
// per-library action, every file id in that library.
func ClearHoverCache(thumbDir string, ids map[string]struct{}) (removed int, removedBytes int64, err error) {
	entries, err := hoverEntries(thumbDir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		if ids != nil {
			if _, member := ids[e.id]; !member {
				continue
			}
		}
		if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
			return removed, removedBytes, fmt.Errorf("removing %s: %w", e.path, err)
		}
		removed++
		removedBytes += e.size
	}
	return removed, removedBytes, nil
}
