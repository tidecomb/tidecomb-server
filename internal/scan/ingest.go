package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// ExtractOptions carries caller *policy* for an extraction, as opposed to
// the per-file dispatch (kind, prober availability) the extractors work out
// for themselves. It is a struct rather than another positional bool
// because extractAV already takes four, and because policy is the axis
// likely to grow.
type ExtractOptions struct {
	// NameRel is the library-relative path that path-derived metadata is
	// taken from, for a file that is not yet where it belongs. Ingest
	// passes the client's declared filename: the bytes are read out of
	// .tc-staging under a session id, and a photo's album (its parent
	// directory) or an untagged track's title (its filename) taken from
	// there would be recorded as ".tc-staging" and a hex session id.
	//
	// Empty means "wherever the file actually is", which is what a scan
	// wants.
	NameRel string

	// replaced is set by RefreshReplacedFile: the file's audio may not be
	// what the record describes.
	replaced bool

	// Normalize runs the tagnormalize keys→ilst rewrite before reading an
	// MP4-family file, so mp4tags can read what ffmpeg wrote and kid3 can
	// later edit it in place.
	//
	// A scan wants it. Ingest does not: the remux rewrites the file, which
	// is unbounded work — minutes for a 4 GB video — on a request
	// goroutine that a phone is holding a socket open for. Skipping it
	// leaves the file exactly as a file arriving by rsync would be, and
	// the next scan normalizes it then.
	Normalize bool

	// BackfillLibOverride and BackfillGlobalOn together decide, per file
	// kind, whether a file with no date tag gets one derived from mtime —
	// see dateset.ShouldBackfill, which reads them. BackfillLibOverride is
	// the scanned library's own config.Library.BackfillDate ("", "always"
	// or "never"); BackfillGlobalOn is the server-wide
	// backfill_date_from_mtime setting. Ingest leaves both zero, which
	// ShouldBackfill resolves to "off" — an uploaded file gets the same
	// treatment a scan-time backfill would only apply once a later scan
	// reaches it.
	BackfillLibOverride string
	BackfillGlobalOn    bool

	// EmbedDefaultThumbnail is the scanned library's own
	// config.Library.EmbedDefaultThumbnail — see thumbembed.ShouldEmbed,
	// which reads it. Ingest leaves it false, same reasoning as
	// BackfillLibOverride/BackfillGlobalOn: an uploaded video gets a
	// default thumbnail embedded (if the library opted in) only once a
	// later scan reaches it, not inline on upload.
	EmbedDefaultThumbnail bool

	// ThumbSeekSeconds is the scanned library's resolved default
	// video-thumbnail offset (config.Library.ThumbSeekSeconds) — the
	// frame a thumbnail embed captures. Ingest leaves it zero, which
	// resolves to the built-in default if EmbedDefaultThumbnail were ever
	// somehow true for it (it never is, per above).
	ThumbSeekSeconds float64

	// Protect is the tag-write protection a date backfill write uses —
	// tagwrite.WhenResizing normally, tagwrite.Always when the server-wide
	// always_copy_tag_writes setting is on. Zero value (tagwrite.Protection's
	// default) behaves as WhenResizing.
	Protect tagwrite.Protection

	// ProbeNiceLevel is the niceness applied to each ffprobe exec — see
	// internal/nice. Zero (the default) runs ffprobe at normal priority,
	// right for RefreshFile and ExtractInto: something is waiting on that
	// one answer. RefreshMetadata sets it to nice.BatchLevel(), because a
	// scan runs MetaOptions.Workers of these concurrently (default 8), and
	// that many un-niced ffprobes were found competing for the same
	// machine's cores as this server's own request handling — including a
	// video byte-range read it was serving at the time.
	ProbeNiceLevel int
}

// ExtractInto extracts metadata for a file that has no record yet, from its
// library-relative path, and returns the document to store. It is the
// upload path's counterpart to RefreshFile, which requires a record.
//
// It deliberately does not write anything: the caller places the file
// first and stores the document afterwards, because the destination path
// depends on the metadata this returns (a {year}/{month} template cannot be
// rendered until the file's own EXIF has been read).
//
// Path, Library, Type, Size, Mtime, Csig and the extraction witness
// (MetaMtime/MetaSize) are all set from the file as found at rel. LastSeen
// is left to the caller, which is the only party that knows whether it is
// minting a scan generation or stamping "now".
func ExtractInto(ctx context.Context, lib config.Library, rel string, opts ExtractOptions) (db.File, error) {
	kind, ok := KindForExt(rel)
	if !ok {
		return db.File{}, fmt.Errorf("unsupported file type: %s", rel)
	}
	abs := filepath.Join(lib.Path, filepath.FromSlash(rel))
	st, err := os.Stat(abs)
	if err != nil {
		return db.File{}, fmt.Errorf("stat %s: %w", rel, err)
	}

	// The id is a placeholder: the extractors carry it through so a scan can
	// address a row, and there is no row here. The caller's PutFile mints
	// the real one.
	j := pendingFile{id: "", rel: rel, nameRel: opts.NameRel,
		mtime: st.ModTime().Unix(), size: st.Size(), kind: kind}
	var u fileUpdate
	if kind == config.MediaTypePhoto {
		b := extractPhotoBatch(lib, []pendingFile{j})
		if b.err != nil {
			return db.File{}, fmt.Errorf("reading photo metadata for %s: %w", rel, b.err)
		}
		u = photoUpdate(j, b.metas[abs], b.diagFor(abs))
		// photoUpdate does not compute a signature — the scan path does it
		// in producePhotos and RefreshFile does it here. extractAV, below,
		// sets its own.
		u.csig, _ = ContentSignature(abs)
	} else {
		u = extractAV(lib, j, mediainfo.Available(), kind == config.MediaTypeAudio, opts)
	}
	if u.failed {
		return db.File{}, fmt.Errorf("metadata extraction failed for %s: %s", rel, u.reason)
	}

	// Re-stat after extraction for the same reason RefreshFile does: with
	// Normalize on, extractAV may have rewritten the file and changed its
	// size. Stamping the pre-extraction stat would leave the witness
	// disagreeing with disk, and the file re-extracting on every scan.
	if st2, err := os.Stat(abs); err == nil {
		st = st2
	}

	// Build the document through the extractors' own field names rather
	// than copying field by field: u.set is exactly what the scan writes,
	// so round-tripping it is what keeps an uploaded file and a scanned
	// file identical records.
	doc, err := json.Marshal(u.set)
	if err != nil {
		return db.File{}, fmt.Errorf("encoding metadata for %s: %w", rel, err)
	}
	var f db.File
	if err := json.Unmarshal(doc, &f); err != nil {
		return db.File{}, fmt.Errorf("decoding metadata for %s: %w", rel, err)
	}
	f.Library = lib.ID
	f.Path = rel
	f.Type = string(kind)
	f.Mtime = st.ModTime().Unix()
	f.Size = st.Size()
	f.Csig = u.csig
	return f, nil
}

// CheckIntegrity reports how many bytes abs is missing relative to what its
// container declares, and whether the check applies to this file type at
// all. A whole file, or one of a type with no cheap completeness check,
// reports 0.
//
// The checked flag matters more to ingest than it does to a scan. shortfall
// reads the leading bytes as a box length, and ingest is the one caller
// that sees genuinely arbitrary input — a text file renamed .mp4 would
// otherwise "declare" a box of about 1.8 GB and be refused as truncated.
func CheckIntegrity(abs string) (missing int64, checked bool) {
	if !integrityCheckable(abs) {
		return 0, false
	}
	return shortfall(abs), true
}
