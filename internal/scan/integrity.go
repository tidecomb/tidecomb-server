package scan

// Detection of files that are quietly incomplete — truncated media whose
// headers are intact, so every layer above reports success.
//
// Nothing else in the pipeline notices these. ffprobe reads the headers and
// confidently reports a duration the file cannot deliver, so extraction
// succeeds and no failure is recorded; a player streams happily until it runs
// out of bytes. The damage is only visible by comparing what the container
// declares against how big the file actually is.
//
// The two scan tiers catch different damage, which is why the check runs in
// both (see TC-0027):
//
//   - Truncation changes a file's size, and size is half the extraction
//     witness, so a file damaged *after* it was indexed is already pending on
//     the next ordinary scan. Checking it in extractAV costs nothing extra —
//     the file is being read anyway.
//   - A file that was *already* truncated when it was first indexed has a
//     witness that has never drifted, and a stored csig computed from the
//     truncated bytes, so neither the stat ladder nor the verify comparison
//     will ever look at it again. That class is invisible without a pass over
//     every file, which is what SelectVerify is.

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/editlist"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

// Incomplete is the completeness check's verdict on one file. Missing is the
// shortfall — how far the declared top-level box chain overruns the end of
// the file — and zero means the file was checked and is whole.
//
// Reporting the whole ones matters as much as the damaged ones. A finding
// about a file's *condition* has to be retractable once the file is
// restored, and the only evidence that justifies retracting it is a later
// check of that same file coming back clean.
type Incomplete struct {
	ID      string // file record id, for click-through
	Path    string // library-relative
	Missing int64  // bytes declared beyond the end of the file; 0 = whole

	// MissingSeconds is the playing time lost to truncation, from the
	// sample tables (0 when they could not be read; Missing still says the
	// file is short). Only meaningful when Missing > 0.
	MissingSeconds float64

	// DeepChecked says the rest of the check ran too — the edit list and
	// trailing data — and the two fields below are its verdicts: the edit
	// list plays the same media more than once (internal/editlist), and
	// TrailingJunk bytes of stray data follow complete media
	// (mp4tags.Integrity). Separate from Missing, and with their own
	// "checked" flag, because not every producer of an Incomplete looks —
	// Refresh and restore-metadata only have RefreshFile's truncation
	// verdict — and a zero value must never read as "checked and clean", or
	// it would retract a real finding.
	DeepChecked     bool
	EditListReplays bool
	TrailingJunk    int64
}

// maxTrackedIncomplete caps the in-memory sample, for the same reason
// maxTrackedFailures does: a library restored from a bad copy could put every
// file in here. MetaResult.Incomplete is the true count.
const maxTrackedIncomplete = 500

// integrityCheckable reports whether a cheap completeness check exists for
// this file's container. Only MP4 has one: "does the declared box chain fit
// inside the file" needs no decoding. Matroska, MP3 and friends have no
// equally cheap equivalent, so they are not checked rather than checked badly.
func integrityCheckable(rel string) bool {
	return mp4Exts[strings.ToLower(filepath.Ext(rel))]
}

// mp4FirstBoxes are the box types a real MP4 or QuickTime file can begin
// with. ftyp is the modern answer and is what anything ffmpeg, a phone or a
// camera writes; the rest are legacy .mov openings that predate it.
var mp4FirstBoxes = map[string]bool{
	"ftyp": true, "moov": true, "mdat": true,
	"wide": true, "free": true, "skip": true, "pnot": true,
}

// shortfall returns how many bytes abs is missing relative to what its
// container declares, or 0 if it is whole (or not measurable).
//
// It reads box headers only — a handful of ReadAt calls at box boundaries, no
// content — so it is affordable on every file. An unreadable file reports 0
// rather than a shortfall: extraction will fail on it and say so properly,
// and inventing damage from a failed read would be worse than staying quiet.
//
// The looksLikeMP4 gate is not belt-and-braces, it is required.
// mp4tags.MissingBytes reads the first four bytes as a box length, and any
// file whose leading bytes happen to exceed 8 therefore "declares" a box —
// plain ASCII text reads as a box 1.8 GB long and reports a shortfall of
// almost exactly that. That is harmless for the tag writer, which only ever
// asks about files it is writing MP4 tags to, and unacceptable here, where
// the question is asked of every file carrying an MP4 extension and a false
// answer accuses a healthy file of being damaged.
//
// It counts real truncation only. Stray bytes appended after complete media
// read as a huge box header to MissingBytes, and used to be reported here as
// gigabytes of missing media; they are TrailingJunk in inspect's verdict
// instead, so shortfall (and every caller refusing an incomplete file, such
// as upload commit) no longer mistakes them for damage.
func shortfall(abs string) int64 {
	return inspect(abs).Missing
}

// inspect is the full completeness verdict (mp4tags.Inspect) behind the same
// looksLikeMP4 gate; an unreadable file reads as whole, as in shortfall.
func inspect(abs string) mp4tags.Integrity {
	if !looksLikeMP4(abs) {
		return mp4tags.Integrity{}
	}
	i, err := mp4tags.Inspect(abs)
	if err != nil {
		return mp4tags.Integrity{}
	}
	return i
}

// replaysMedia is the edit-list half of the integrity check: whether abs's
// edit list plays the same media more than once. Box headers and the few
// small moov boxes only, like shortfall, so it is affordable wherever
// shortfall runs; an unreadable file reports false for the same reason.
// Such a file reads (and would encode, or remux) longer than it is — see
// internal/editlist and docs/user/repair.md.
func replaysMedia(abs string) bool {
	if !looksLikeMP4(abs) {
		return false
	}
	ok, _ := editlist.Replays(abs)
	return ok
}

// looksLikeMP4 reports whether the file opens with a plausible top-level box.
// One 8-byte read: the box length, which must at least span its own header,
// and the four-character type, which must be one a container actually starts
// with.
func looksLikeMP4(abs string) bool {
	f, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [8]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	if binary.BigEndian.Uint32(hdr[0:4]) < 8 {
		// 0 ("to end of file") and 1 ("64-bit length follows") are legal box
		// lengths, but not for the *first* box of any real file, and
		// accepting them here would readmit the text files this guards out.
		return false
	}
	return mp4FirstBoxes[string(hdr[4:8])]
}
