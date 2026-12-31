package scan

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/tidecomb/tidecomb-server/internal/catalogid"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/dateset"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/geo"
	"github.com/tidecomb/tidecomb-server/internal/id3"
	"github.com/tidecomb/tidecomb-server/internal/keywords"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/photometa"
	"github.com/tidecomb/tidecomb-server/internal/subwrite"
	"github.com/tidecomb/tidecomb-server/internal/tagnormalize"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/thumbembed"
)

// MetaResult summarizes a metadata refresh pass.
type MetaResult struct {
	Pending    int
	Updated    int
	Failed     int
	Normalized int // files rewritten from QuickTime keys tags to iTunes tags
	Backfilled int // files that got a date tag derived from mtime because none existed
	Embedded   int // videos that got a default thumbnail embedded because they had no cover at all

	// BackfillFailed counts files where a date backfill was attempted (date
	// missing, settings said to try) and the write itself failed — distinct
	// from Failed, which means the file could not be read at all.
	BackfillFailed int

	// EmbedFailed counts videos where a thumbnail embed was attempted (no
	// cover, library opted in) and the write itself failed — distinct from
	// Failed, which means the file could not be read at all.
	EmbedFailed int

	// Incomplete counts files whose media is truncated — see integrity.go.
	// Deliberately not folded into Failed: these files extract successfully
	// and stay indexed and searchable, so reporting them as extraction
	// failures would be a lie in both directions.
	Incomplete int

	// EditListReplays counts files whose edit list plays the same media
	// more than once — see integrity.go's replaysMedia. Like Incomplete,
	// these extract fine and are not failures.
	EditListReplays int

	// TrailingData counts files with stray bytes after complete media —
	// nothing missing, but not a clean file either (integrity.go).
	TrailingData int

	// Failures names the files that could not be read, and why. Bounded by
	// maxTrackedFailures: a library whose mount went read-error-happy would
	// otherwise put every file in here. Failed is the true count; this is a
	// sample of it whenever the two differ.
	Failures []Failure

	// IncompleteFiles is the same bounded sample for Incomplete.
	IncompleteFiles []Incomplete

	// BackfillFailures is the same bounded sample for BackfillFailed.
	BackfillFailures []BackfillOutcome

	// EmbedFailures is the same bounded sample for EmbedFailed.
	EmbedFailures []EmbedOutcome
}

// Failure is one file the metadata pass could not read.
type Failure struct {
	ID     string // file record id, for click-through
	Path   string // library-relative
	Reason string // the tool's own words where there are any
}

// maxTrackedFailures caps the in-memory Failures sample. Callers that want
// every failure install MetaOptions.OnFailure, which is not capped.
const maxTrackedFailures = 500

// BackfillOutcome is the date-backfill verdict for one file this pass
// attempted to backfill — every file whose date tag was missing and whose
// settings said to try (dateset.ShouldBackfill), whether the write
// succeeded or not. Reason is empty on success, which is what lets a
// caller retract an earlier failure once the file is fixed (e.g. by a
// tagnormalize self-heal added since the last attempt) — the same
// whole-files-too reasoning Incomplete uses.
type BackfillOutcome struct {
	ID     string
	Path   string
	Reason string // the write's own error; empty means it succeeded
}

// maxTrackedBackfillFailures caps the in-memory sample, same reasoning as
// maxTrackedFailures.
const maxTrackedBackfillFailures = 500

// EmbedOutcome is the thumbnail-embed verdict for one video this pass
// attempted to embed a default cover into — every video with no cover at
// all whose library opted in (thumbembed.ShouldEmbed), whether the write
// succeeded or not. Same shape and reasoning as BackfillOutcome.
type EmbedOutcome struct {
	ID     string
	Path   string
	Reason string // the write's own error; empty means it succeeded
}

// maxTrackedEmbedFailures caps the in-memory sample, same reasoning as
// maxTrackedFailures.
const maxTrackedEmbedFailures = 500

// photoBatchSize is how many files each exiftool invocation covers;
// batching amortizes exiftool's ~150ms startup.
const photoBatchSize = 48

// mp4Exts are the MP4-container extensions whose ilst tags the native
// parser reads (m4a/m4b are audio in the same container format).
var mp4Exts = map[string]bool{
	".m4a": true, ".m4b": true, ".m4v": true, ".mov": true, ".mp4": true,
}

// id3Exts are the extensions whose star rating lives in an ID3v2 POPM
// frame, read by internal/id3 because ffprobe does not report POPM.
//
// .aac (raw ADTS) and .wav were added once measured: kid3 writes a POPM to
// both, and internal/id3 reads both back — .aac from offset 0 like an mp3,
// .wav from the "ID3 " RIFF chunk that id3.tagOffset locates. Reading them
// is what lets a legacy file keep its rating in place, so converting the
// container stays the user's choice rather than the only way to be rated.
//
// .wma is still absent: its rating is an ASF WM/SharedUserRating attribute,
// not ID3 at all, so it needs a different parser and is not claimed here.
var id3Exts = map[string]bool{".aac": true, ".mp3": true, ".wav": true}

// pendingFile is one file due for metadata extraction. kind is the file's
// own media kind (from its extension), which selects the extractor — a
// library may hold more than one.
// mtime and size are the stat this extraction is being performed against;
// they are recorded as the witness (meta_mtime/meta_size) so a later scan
// can tell whether the file has changed since.
type pendingFile struct {
	id    string
	rel   string
	mtime int64
	size  int64
	kind  config.MediaType
	csig  string // the signature stored for the file, "" when it has none
	// nameRel is the library-relative path that *path-derived* metadata is
	// taken from, when that differs from where the bytes currently are.
	// Empty means "same as rel", which is every case but one.
	//
	// The exception is ingest. Several fields have no in-file source and
	// fall back to the path — a photo's album is its parent directory
	// (there is no in-file album standard for photos), and an untagged
	// audio file takes its title from its filename. An uploaded file is
	// read while it still sits in .tc-staging under its session id, so
	// those fallbacks would record "album: .tc-staging" and a title that
	// is a 24-hex session id. Worse, they would stick: photos are not
	// re-extracted unless their stat witness drifts.
	nameRel string
}

// nameOf is the path pendingFile derives path-based metadata from.
func (j pendingFile) nameOf() string {
	if j.nameRel != "" {
		return j.nameRel
	}
	return j.rel
}

// fileUpdate is a computed metadata update for one file.
type fileUpdate struct {
	id        string
	rel       string // library-relative path, for --verbose reporting
	set       map[string]any
	unset     map[string]any
	csig      string            // content signature (persisted even when extraction fails)
	checked   bool              // the completeness check ran on this file
	missing   int64             // bytes the container declares past the end of the file
	replays   bool              // the edit list replays media (only meaningful when checked)
	integrity mp4tags.Integrity // the full completeness verdict (only meaningful when checked)
	failed    bool
	reason    string // why extraction failed; only meaningful when failed
	// audioChanged: an audio file's bytes, as this pass found them and before
	// it wrote anything itself, are not the ones its record describes. Its
	// measured loudness no longer applies.
	audioChanged bool
	normalized   bool // tags were rewritten from QuickTime keys to iTunes form
	backfilled   bool // a date tag was written, derived from mtime, because none existed
	embedded     bool // a default thumbnail was embedded, because the video had no cover at all

	// backfillAttempted and backfillFailReason report a date-backfill
	// verdict up to writeUpdates so it can call noteBackfillOutcome — set
	// only when this file was actually a candidate this pass (date
	// missing, settings said to try). backfillFailReason is empty when the
	// attempt succeeded (backfilled is then also true) and non-empty when
	// it failed (backfilled stays false, and the date stays unset).
	backfillAttempted  bool
	backfillFailReason string

	// embedAttempted and embedFailReason are the same reporting shape for
	// a thumbnail-embed verdict — see noteEmbedOutcome.
	embedAttempted  bool
	embedFailReason string
}

// SelectMode chooses the evidence the metadata phase uses to decide which
// files to re-extract. The three modes are progressively more thorough and
// progressively more expensive:
//
//   - SelectPending compares the stat witness recorded at the last
//     extraction (meta_mtime, meta_size) against the file's current stat.
//     Free — the scan already stats every file — so it is the default and
//     runs on every scan.
//   - SelectVerify additionally re-reads each file's bounded head+tail
//     content signature and re-extracts on a mismatch. ~128 KiB per file.
//     It exists for the one case the stat witness cannot see: an external
//     tool that rewrote tags in place while preserving *both* mtime and
//     size (a padded in-place tag rewrite by a tool run in mtime-preserving
//     mode). Because ContentSignature samples only the first and last
//     64 KiB, this is a strong check rather than a proof — a change landing
//     purely in the middle of a large file is still missed.
//   - SelectAll extracts everything, evidence be damned.
type SelectMode int

const (
	SelectPending SelectMode = iota // stat witness drift (default)
	SelectVerify                    // + content-signature mismatch (--verify)
	SelectAll                       // every file (--refresh-all)
)

// String is the mode's stable wire name, used by the dashboard API and
// reported back in scan status. Not the CLI flag spelling, which stays
// --verify/--refresh-all.
func (m SelectMode) String() string {
	switch m {
	case SelectVerify:
		return "verify"
	case SelectAll:
		return "all"
	default:
		return "pending"
	}
}

// ParseSelectMode maps a wire name back to a SelectMode. The empty string
// is the default tier, so a caller can omit the field entirely.
func ParseSelectMode(s string) (SelectMode, error) {
	switch s {
	case "", "pending":
		return SelectPending, nil
	case "verify":
		return SelectVerify, nil
	case "all":
		return SelectAll, nil
	}
	return SelectPending, fmt.Errorf("unknown scan mode %q (want pending, verify, or all)", s)
}

// Progress phases reported through MetaOptions.OnProgress. They name the
// two passes that walk the whole library and can therefore take long enough
// to be worth reporting.
const (
	PhaseVerify   = "verify"   // re-hashing content signatures (SelectVerify)
	PhaseMetadata = "metadata" // running the extractors
)

// MetaOptions configures a metadata pass. The zero value is valid: the
// default SelectPending tier, single-worker, silent.
type MetaOptions struct {
	Mode      SelectMode
	Workers   int       // clamped to >= 1
	ProgressW io.Writer // human-readable progress lines; nil means silent
	Verbose   bool      // log every file's extracted metadata

	// OnProgress, when set, receives structured progress for long passes:
	// a phase constant plus how many of how many files are done. It is
	// called from the goroutine driving that phase, so implementations must
	// be safe to call concurrently with the caller's own reads (the
	// dashboard's scan job takes a mutex). It is what lets a background
	// scan report live progress; the CLI leaves it nil and reads ProgressW.
	OnProgress func(phase string, done, total int)

	// OnFailure, when set, receives every file the pass could not read.
	// Same concurrency contract as OnProgress. It exists so callers can
	// persist or print failures without this package deciding whether they
	// should be recorded — the dashboard checks the library's diagnostics
	// setting and writes library_events, the CLI prints.
	OnFailure func(Failure)

	// OnIntegrity, when set, receives the completeness verdict for every
	// file this pass checked — the whole ones (Missing == 0) as well as the
	// truncated ones, so a caller can retract an earlier finding about a
	// file that has since been restored.
	//
	// Separate from OnFailure because the two mean opposite things: a
	// failure is "this could not be read, it stays pending", while an
	// incomplete file read fine and is damaged on disk.
	OnIntegrity func(Incomplete)

	// OnBackfillOutcome, when set, receives the date-backfill verdict for
	// every file this pass attempted to backfill (date missing, settings
	// said to try) — the successes as well as the failures, mirroring
	// OnIntegrity: a caller needs the successes too, to retract an earlier
	// failure once the file is fixed. Unlike OnFailure/OnIntegrity, a file
	// this pass never attempted (already dated, or not eligible) reports
	// nothing at all — there is no verdict to retract or record.
	OnBackfillOutcome func(BackfillOutcome)

	// OnEmbedOutcome, when set, receives the thumbnail-embed verdict for
	// every video this pass attempted to embed a default cover into (no
	// cover already, library opted in) — same shape and same reasoning as
	// OnBackfillOutcome.
	OnEmbedOutcome func(EmbedOutcome)
}

func (o MetaOptions) workers() int {
	if o.Workers < 1 {
		return 1
	}
	return o.Workers
}

func (o MetaOptions) progressW() io.Writer {
	if o.ProgressW == nil {
		return io.Discard
	}
	return o.ProgressW
}

// report forwards structured progress when a callback is installed.
func (o MetaOptions) report(phase string, done, total int) {
	if o.OnProgress != nil {
		o.OnProgress(phase, done, total)
	}
}

// reportFailure forwards one unreadable file when a callback is installed.
func (o MetaOptions) reportFailure(f Failure) {
	if o.OnFailure != nil {
		o.OnFailure(f)
	}
}

// noteIntegrity records one completeness verdict into the pass result and
// forwards it. Shared by the two places that produce one — the verify sweep
// and the extraction path — so the cap and the callback stay in one place.
// Only the damaged files are counted; every checked file is forwarded.
func noteIntegrity(res *MetaResult, opts MetaOptions, i Incomplete) {
	if i.EditListReplays {
		res.EditListReplays++
	}
	if i.TrailingJunk > 0 {
		res.TrailingData++
	}
	if i.Missing > 0 {
		res.Incomplete++
		if len(res.IncompleteFiles) < maxTrackedIncomplete {
			res.IncompleteFiles = append(res.IncompleteFiles, i)
		}
	}
	if opts.OnIntegrity != nil {
		opts.OnIntegrity(i)
	}
}

// noteBackfillOutcome records one date-backfill verdict into the pass
// result and forwards it. Only called for a file this pass actually
// attempted to backfill; see fileUpdate.backfillAttempted.
func noteBackfillOutcome(res *MetaResult, opts MetaOptions, b BackfillOutcome) {
	if b.Reason != "" {
		res.BackfillFailed++
		if len(res.BackfillFailures) < maxTrackedBackfillFailures {
			res.BackfillFailures = append(res.BackfillFailures, b)
		}
	}
	if opts.OnBackfillOutcome != nil {
		opts.OnBackfillOutcome(b)
	}
}

// noteEmbedOutcome records one thumbnail-embed verdict into the pass
// result and forwards it. Only called for a video this pass actually
// attempted to embed a cover into; see fileUpdate.embedAttempted.
func noteEmbedOutcome(res *MetaResult, opts MetaOptions, e EmbedOutcome) {
	if e.Reason != "" {
		res.EmbedFailed++
		if len(res.EmbedFailures) < maxTrackedEmbedFailures {
			res.EmbedFailures = append(res.EmbedFailures, e)
		}
	}
	if opts.OnEmbedOutcome != nil {
		opts.OnEmbedOutcome(e)
	}
}

// RefreshMetadata extracts metadata for the files in lib that opts.Mode
// selects and writes it to the database.
func RefreshMetadata(ctx context.Context, s *db.Store, lib config.Library, opts MetaOptions) (*MetaResult, error) {
	workers := opts.workers()
	progressW := opts.progressW()
	// res is built before selection because the verify sweep reads every
	// file in the library and reports the truncated ones it finds — a
	// finding that must survive even when nothing needs re-extracting.
	res := &MetaResult{}
	jobs, err := selectFiles(ctx, s, lib, opts, res)
	if err != nil {
		return nil, err
	}
	res.Pending = len(jobs)
	if len(jobs) == 0 {
		return res, nil
	}

	// Split by file kind, not library type: photos go to batched exiftool,
	// everything else to the mp4tags/ffprobe flow. A mixed library runs
	// both, one after the other, into the same update stream.
	var photoJobs, avJobs []pendingFile
	for _, j := range jobs {
		if j.kind == config.MediaTypePhoto {
			photoJobs = append(photoJobs, j)
		} else {
			avJobs = append(avJobs, j)
		}
	}

	extractOpts := extractOptionsFor(ctx, s, lib)
	// Batch, not the configured default: RefreshMetadata is the many-workers
	// scan pass extractOptionsFor's own doc comment calls out, and
	// nice.BatchLevel() is what keeps its concurrent ffprobes from taking
	// enough of the machine to slow this server's other work — see
	// ExtractOptions.ProbeNiceLevel.
	extractOpts.ProbeNiceLevel = nice.BatchLevel()

	updates := make(chan fileUpdate)
	go func() {
		if len(photoJobs) > 0 {
			producePhotos(lib, photoJobs, workers, updates, progressW, extractOpts)
		}
		if len(avJobs) > 0 {
			produceAV(lib, avJobs, workers, updates, extractOpts)
		}
		close(updates)
	}()

	return res, writeUpdates(ctx, s, jobs, updates, res, opts)
}

// extractOptionsFor resolves the settings that govern an extraction —
// tag-write protection, date backfill and thumbnail embed — once per
// call, from the database and the library's own config. Shared by
// RefreshMetadata and RefreshFile,
// so a scan and an edit-triggered refresh apply the same policy; both want
// Normalize (see ExtractOptions.Normalize) — only ingest's ExtractInto
// does not, and it builds its own ExtractOptions rather than calling this.
func extractOptionsFor(ctx context.Context, s *db.Store, lib config.Library) ExtractOptions {
	protect := tagwrite.WhenResizing
	if s.AlwaysCopyTagWrites(ctx) {
		protect = tagwrite.Always
	}
	return ExtractOptions{
		Normalize:             true,
		BackfillLibOverride:   lib.BackfillDate,
		BackfillGlobalOn:      s.BackfillDateFromMtime(ctx),
		EmbedDefaultThumbnail: lib.EmbedDefaultThumbnail,
		ThumbSeekSeconds:      lib.ThumbSeekSeconds(),
		Protect:               protect,
	}
}

// RefreshFile re-extracts metadata for a single file (by id) and writes
// it to the database, re-reading the file as the source of truth. It is
// used after an in-place tag edit so the database record reflects exactly
// what was written; it re-stats the file so the stored mtime/size and the
// extraction witness stay consistent (a later full scan then sees it
// unchanged). This is what makes it safe for the write paths to let mtime
// advance (internal/fsattr) rather than preserve it: the record is
// rewritten here before any later scan would ever see a mismatch.
// checked and missing are the completeness-check verdict extractAV already
// computes internally for any MP4-family file (see integrity.go) — RefreshFile
// surfaces them rather than discarding them, so a caller with a diagnostics
// recorder (the manual "refresh metadata from file" action) can retract a
// stale media_incomplete finding once a file is repaired, the same way a
// scan's own verify sweep would. checked is always false for a photo or a
// non-MP4 file, matching integrityCheckable.
func RefreshFile(ctx context.Context, s *db.Store, lib config.Library, id string) (checked bool, missing int64, err error) {
	return refreshFile(ctx, s, lib, id, extractOptionsFor(ctx, s, lib))
}

// RefreshReplacedFile is RefreshFile for a file whose audio may not be what its
// record describes: a cut, a repair, a conversion, tags restored into a replaced
// file, or a re-read the user asked for. It drops the measured loudness when the
// file's signature has moved, and the job after the next scan measures it again.
//
// RefreshFile itself keeps the loudness, because it follows the server's own tag
// writes: those move the signature too, and leave the audio alone.
func RefreshReplacedFile(ctx context.Context, s *db.Store, lib config.Library, id string) (checked bool, missing int64, err error) {
	opts := extractOptionsFor(ctx, s, lib)
	opts.replaced = true
	return refreshFile(ctx, s, lib, id, opts)
}

// RefreshFileKeepDate is RefreshFile without the date backfill, for the
// re-read after a write that must not date the file: the write has moved
// mtime, so a backfill now would record the time of the edit as the time of
// capture (TC-0242, rotation). A caller that owes the file a backfill runs
// RefreshFile before its write.
func RefreshFileKeepDate(ctx context.Context, s *db.Store, lib config.Library, id string) error {
	opts := extractOptionsFor(ctx, s, lib)
	opts.BackfillLibOverride = config.BackfillDateNever
	_, _, err := refreshFile(ctx, s, lib, id, opts)
	return err
}

func refreshFile(ctx context.Context, s *db.Store, lib config.Library, id string, opts ExtractOptions) (checked bool, missing int64, err error) {
	rel, mtime, size, err := s.FileIdentity(ctx, id)
	if err != nil {
		return false, 0, fmt.Errorf("loading file %s: %w", id, err)
	}

	abs := filepath.Join(lib.Path, filepath.FromSlash(rel))
	if st, err := os.Stat(abs); err == nil {
		mtime = st.ModTime().Unix()
		size = st.Size()
	}

	kind, _ := KindForExt(rel)
	j := pendingFile{id: id, rel: rel, mtime: mtime, size: size, kind: kind}
	if opts.replaced {
		if j.csig, err = s.StoredCsig(ctx, id); err != nil {
			return false, 0, fmt.Errorf("loading file %s: %w", id, err)
		}
	}
	var u fileUpdate
	if kind == config.MediaTypePhoto {
		b := extractPhotoBatch(lib, []pendingFile{j})
		if b.err != nil {
			return false, 0, fmt.Errorf("reading photo metadata for %s: %w", rel, b.err)
		}
		m := b.metas[abs]
		// RefreshFile runs synchronously within an edit request, with no
		// diagnostics recorder to report a backfill failure to (unlike the
		// scan path's writeUpdates/OnBackfillOutcome) — a failed attempt
		// here just leaves the date unset, same as it did before this had
		// a name.
		backfillPhotoDate(abs, &j, m, opts)
		u = photoUpdate(j, m, b.diagFor(abs))
		// The scan path stores the signature in producePhotos rather than
		// photoUpdate, so it has to be recomputed here too. It must be
		// refreshed, not merely populated: an in-place photo edit rewrites
		// the file, so a signature left over from before the edit would no
		// longer describe the bytes on disk and a later move of this file
		// would go unrecognized (purge + re-add, losing the record id).
		// extractAV already does this for video/audio.
		u.csig, _ = ContentSignature(abs)
	} else {
		u = extractAV(lib, j, mediainfo.Available(), kind == config.MediaTypeAudio, opts)
	}
	if u.failed {
		return u.checked, u.missing, fmt.Errorf("metadata extraction failed for %s: %s", rel, u.reason)
	}
	// Keep the record fully consistent with the file on disk. This re-stats
	// *after* extraction rather than reusing the stat above, because
	// extractAV may itself rewrite the file (the tag-normalize remux, which
	// changes its size). Stamping the pre-extraction stat here would leave
	// the record disagreeing with both disk and the witness extraction
	// recorded, making the file re-extract on every subsequent scan.
	if st, err := os.Stat(abs); err == nil {
		mtime, size = st.ModTime().Unix(), st.Size()
	}
	u.set["mtime"] = mtime
	u.set["size"] = size
	if opts.replaced && u.audioChanged {
		u.unset["loudness"] = ""
	}

	if err := s.ApplyPatches(ctx, []db.Patch{patchFor(u)}); err != nil {
		return u.checked, u.missing, fmt.Errorf("updating file %s: %w", id, err)
	}
	return u.checked, u.missing, nil
}

// RefreshPhotos re-extracts a set of photos and writes them to the database
// in one transaction. It is RefreshFile for a bulk edit: same source of truth
// (the file), same resulting record, but one exiftool invocation per
// photoBatchSize files instead of one per file.
//
// The bulk tag path (server.handleBatchUpdate) normally skips re-extraction
// and projects the patch straight into the stored document, which is much
// cheaper and correct for scalar fields. A location cannot go that way. It is
// stored as a GeoJSON point under doc.gps, and fieldSet.putLocation is the
// only writer of that shape — a property internal/search depends on when it
// documents which documents missing=gps can see. A second writer of the point
// would make that claim false, so a bulk edit that touches coordinates
// re-reads the files instead, and putLocation stays the only way a location
// enters the database.
//
// Files that fail extraction are reported per id rather than aborting the
// batch, because the writes have already happened: the caller needs to know
// which records are now stale, not to lose the ones that are fine.
func RefreshPhotos(ctx context.Context, s *db.Store, lib config.Library, ids []string) (map[string]error, error) {
	failed := map[string]error{}
	var jobs []pendingFile
	for _, id := range ids {
		rel, mtime, size, err := s.FileIdentity(ctx, id)
		if err != nil {
			failed[id] = fmt.Errorf("loading file %s: %w", id, err)
			continue
		}
		abs := filepath.Join(lib.Path, filepath.FromSlash(rel))
		if st, err := os.Stat(abs); err == nil {
			mtime, size = st.ModTime().Unix(), st.Size()
		}
		kind, _ := KindForExt(rel)
		if kind != config.MediaTypePhoto {
			failed[id] = fmt.Errorf("%s is not a photo", rel)
			continue
		}
		jobs = append(jobs, pendingFile{id: id, rel: rel, mtime: mtime, size: size, kind: kind})
	}

	var patches []db.Patch
	for start := 0; start < len(jobs); start += photoBatchSize {
		batch := jobs[start:min(start+photoBatchSize, len(jobs))]
		b := extractPhotoBatch(lib, batch)
		if b.err != nil {
			for _, j := range batch {
				failed[j.id] = fmt.Errorf("reading photo metadata for %s: %w", j.rel, b.err)
			}
			continue
		}
		for _, j := range batch {
			abs := filepath.Join(lib.Path, filepath.FromSlash(j.rel))
			u := photoUpdate(j, b.metas[abs], b.diagFor(abs))
			if u.failed {
				failed[j.id] = fmt.Errorf("metadata extraction failed for %s: %s", j.rel, u.reason)
				continue
			}
			// Same reasoning as RefreshFile: the edit rewrote the file, so
			// the stored signature no longer describes the bytes on disk,
			// and the stat has to be taken after the write rather than
			// before it or every later scan re-extracts the file.
			u.csig, _ = ContentSignature(abs)
			mtime, size := j.mtime, j.size
			if st, err := os.Stat(abs); err == nil {
				mtime, size = st.ModTime().Unix(), st.Size()
			}
			u.set["mtime"] = mtime
			u.set["size"] = size
			patches = append(patches, patchFor(u))
		}
	}

	if len(patches) > 0 {
		if err := s.ApplyPatches(ctx, patches); err != nil {
			return failed, fmt.Errorf("updating %d file(s): %w", len(patches), err)
		}
	}
	return failed, nil
}

// patchFor converts a computed metadata update into a store patch. It is
// a full metadata write, so the type subdocuments are replaced wholesale
// (ReplaceSubdocs) rather than deep-merged. The content signature rides
// along so a later scan can recognize this file if it moves.
func patchFor(u fileUpdate) db.Patch {
	unset := make([]string, 0, len(u.unset))
	for k := range u.unset {
		unset = append(unset, k)
	}
	if u.csig != "" {
		u.set["csig"] = u.csig
	}
	return db.Patch{ID: u.id, Set: u.set, Unset: unset, ReplaceSubdocs: true}
}

// selectFiles resolves opts.Mode into the concrete set of files to extract.
// The verify tier also reports truncated files into res as it goes.
func selectFiles(ctx context.Context, s *db.Store, lib config.Library, opts MetaOptions, res *MetaResult) ([]pendingFile, error) {
	if opts.Mode == SelectVerify {
		return verifiedPendingFiles(ctx, s, lib, opts, res)
	}
	return pendingFiles(ctx, s, lib, opts.Mode == SelectAll)
}

// pendingFiles finds files whose extraction witness has drifted from their
// current stat — see Store.PendingFiles (all files when force).
func pendingFiles(ctx context.Context, s *db.Store, lib config.Library, force bool) ([]pendingFile, error) {
	rows, err := s.PendingFiles(ctx, lib.ID, force)
	if err != nil {
		return nil, err
	}
	jobs := make([]pendingFile, len(rows))
	for i, r := range rows {
		jobs[i] = jobFor(r)
	}
	return jobs, nil
}

// verifiedPendingFiles is the --verify selection: every file in the library
// whose freshly computed content signature differs from the one stored for
// it, unioned with the ordinary stat-witness set (so --verify is strictly
// more thorough than a plain scan, never less).
//
// The stat pass is a cheap SQL query, so it runs first and its members are
// skipped by the hashing pass — a file already known to need extraction
// does not need to be read to prove it.
//
// It is also where the integrity check earns its keep. This pass already
// opens every file in the library, so the box-chain walk is a handful more
// reads against a file that is already open in the page cache — and the
// files it covers here, the ones whose signature still matches, are exactly
// the ones extraction will never see and therefore the only place a file
// that arrived truncated can be found. Files that *are* being re-extracted
// are checked in extractAV instead, so neither is reported twice.
func verifiedPendingFiles(ctx context.Context, s *db.Store, lib config.Library, opts MetaOptions, res *MetaResult) ([]pendingFile, error) {
	jobs, err := pendingFiles(ctx, s, lib, false)
	if err != nil {
		return nil, err
	}
	already := make(map[string]bool, len(jobs))
	for _, j := range jobs {
		already[j.id] = true
	}

	rows, err := s.SignedFiles(ctx, lib.ID)
	if err != nil {
		return nil, err
	}

	type result struct {
		job     pendingFile
		changed bool
		checked bool  // the completeness check ran on this file
		missing int64 // its verdict; only meaningful when checked
		replays bool  // the edit-list verdict; only meaningful when checked
		verdict mp4tags.Integrity
	}
	in := make(chan db.FileRow)
	out := make(chan result)
	var wg sync.WaitGroup
	for i := 0; i < opts.workers(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range in {
				abs := filepath.Join(lib.Path, filepath.FromSlash(r.Path))
				sig, err := ContentSignature(abs)
				// An unreadable file is left alone: extraction would fail on
				// it too, and treating it as changed would re-queue it on
				// every verify pass forever.
				changed := err == nil && sig != r.Csig
				v := result{job: jobFor(r), changed: changed}
				if !changed && err == nil && integrityCheckable(r.Path) {
					v.checked, v.verdict, v.replays = true, inspect(abs), replaysMedia(abs)
					v.missing = v.verdict.Missing
				}
				out <- v
			}
		}()
	}
	go func() {
		for _, r := range rows {
			if already[r.ID] {
				continue
			}
			in <- r
		}
		close(in)
		wg.Wait()
		close(out)
	}()

	toCheck := len(rows) - len(already)
	checked, mismatched := 0, 0
	for r := range out {
		checked++
		opts.report(PhaseVerify, checked, toCheck)
		if checked%1000 == 0 {
			fmt.Fprintf(opts.progressW(), "  verify: %d/%d\n", checked, toCheck)
		}
		if r.changed {
			mismatched++
			jobs = append(jobs, r.job)
		}
		if r.checked {
			noteIntegrity(res, opts, Incomplete{
				ID: r.job.id, Path: r.job.rel, Missing: r.missing,
				MissingSeconds: r.verdict.MissingSeconds,
				DeepChecked:    true, EditListReplays: r.replays, TrailingJunk: r.verdict.TrailingJunk,
			})
		}
	}
	if checked > 0 {
		fmt.Fprintf(opts.progressW(), "  verify: %d files checked, %d changed\n", checked, mismatched)
		if res.Incomplete > 0 {
			fmt.Fprintf(opts.progressW(), "  verify: %d incomplete\n", res.Incomplete)
		}
		if res.TrailingData > 0 {
			fmt.Fprintf(opts.progressW(), "  verify: %d with stray data after the media (Repair file removes it)\n", res.TrailingData)
		}
		if res.EditListReplays > 0 {
			fmt.Fprintf(opts.progressW(), "  verify: %d with an edit list that replays media (Repair file fixes it)\n", res.EditListReplays)
		}
	}
	return jobs, nil
}

// jobFor builds an extraction job from an indexed row, resolving the
// extractor from the file's own extension.
func jobFor(r db.FileRow) pendingFile {
	kind, _ := KindForExt(r.Path)
	return pendingFile{id: r.ID, rel: r.Path, mtime: r.Mtime, size: r.Size, kind: kind, csig: r.Csig}
}

// writeUpdates drains computed updates into batched patch transactions.
func writeUpdates(ctx context.Context, s *db.Store, jobs []pendingFile,
	updates <-chan fileUpdate, res *MetaResult, opts MetaOptions) error {

	patches := make([]db.Patch, 0, batchSize)
	flush := func() error {
		if len(patches) == 0 {
			return nil
		}
		if err := s.ApplyPatches(ctx, patches); err != nil {
			return fmt.Errorf("writing metadata: %w", err)
		}
		patches = patches[:0]
		return nil
	}

	done := 0
	for u := range updates {
		// The measured loudness goes when the file changed outside the server.
		// A moved or touched file has the same signature and keeps it. A full
		// rebuild drops every one, which is all it takes to have them measured
		// again, and a cancelled job then leaves the rest for the next scan.
		dropLoudness := u.audioChanged || opts.Mode == SelectAll
		done++
		opts.report(PhaseMetadata, done, len(jobs))
		if opts.Verbose {
			fmt.Fprintln(opts.progressW(), verboseLine(u))
		} else if done%500 == 0 {
			fmt.Fprintf(opts.progressW(), "  metadata: %d/%d\n", done, len(jobs))
		}
		// Reported regardless of whether extraction succeeded: an incomplete
		// file usually reads perfectly, and when it does not, the shortfall
		// is the more useful of the two things to say about it.
		if u.checked {
			noteIntegrity(res, opts, Incomplete{ID: u.id, Path: u.rel, Missing: u.missing,
				MissingSeconds: u.integrity.MissingSeconds,
				DeepChecked:    true, EditListReplays: u.replays, TrailingJunk: u.integrity.TrailingJunk})
		}
		if u.backfillAttempted {
			noteBackfillOutcome(res, opts, BackfillOutcome{ID: u.id, Path: u.rel, Reason: u.backfillFailReason})
		}
		if u.embedAttempted {
			noteEmbedOutcome(res, opts, EmbedOutcome{ID: u.id, Path: u.rel, Reason: u.embedFailReason})
		}
		if u.failed {
			res.Failed++
			f := Failure{ID: u.id, Path: u.rel, Reason: u.reason}
			if len(res.Failures) < maxTrackedFailures {
				res.Failures = append(res.Failures, f)
			}
			opts.reportFailure(f)
			// Persist the content signature even for files whose metadata
			// could not be extracted, so they are still move-detectable.
			if u.csig != "" {
				p := db.Patch{ID: u.id, Set: map[string]any{"csig": u.csig}}
				if dropLoudness {
					p.Unset = []string{"loudness"}
				}
				patches = append(patches, p)
			}
		} else {
			if dropLoudness {
				u.unset["loudness"] = ""
			}
			patches = append(patches, patchFor(u))
			res.Updated++
			if u.normalized {
				res.Normalized++
			}
			if u.backfilled {
				res.Backfilled++
			}
			if u.embedded {
				res.Embedded++
			}
		}
		if len(patches) >= batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// ---------- video / audio ----------
//
// Both types share one extraction flow: m4a is an MP4 container, so
// the same native ilst parser reads its tags — including the 'rate'
// star-rating atom, written identically by Kid3 for videos and music.
// Non-MP4 audio (mp3/flac/ogg) falls back to ffprobe's container tags
// (no rating; those formats' rating frames are not exposed by
// ffprobe).

func produceAV(lib config.Library, jobs []pendingFile, workers int, out chan<- fileUpdate, opts ExtractOptions) {
	probe := mediainfo.Available()

	jobCh := make(chan pendingFile)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				out <- extractAV(lib, j, probe, j.kind == config.MediaTypeAudio, opts)
			}
		}()
	}
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)
	wg.Wait()
}

// extractAV gathers tags and technical info for one video/audio file
// and builds its update. Failure of both sources marks the file failed
// (it stays pending for the next scan).
func extractAV(lib config.Library, j pendingFile, probe, audio bool, opts ExtractOptions) fileUpdate {
	abs := filepath.Join(lib.Path, filepath.FromSlash(j.rel))

	// Measure completeness before anything else touches the file, so what is
	// reported is the file as the scan found it. A truncated file is also
	// left unnormalized below: no write path may touch damaged media, which
	// is the same rule tagwrite enforces by refusing an incomplete file.
	missing, checked := int64(0), integrityCheckable(j.rel)
	replays := false
	var verdict mp4tags.Integrity
	if checked {
		verdict = inspect(abs)
		missing = verdict.Missing
		replays = replaysMedia(abs)
	}

	// Standardize ffmpeg-written QuickTime 'keys' metadata to iTunes-style
	// tags before reading, so mp4tags can read it and kid3 can later edit it
	// in place. Normalize is a cheap no-op for already-standard files; it
	// only rewrites keys-format MP4s, and only on a writable mount (it fails
	// fast otherwise, leaving the file to be read via the ffprobe fallback
	// below). See TC-0001.
	normalized := false
	// The signature of the file as found, for the same reason: whether its
	// audio changed is a question about what somebody else did to it.
	csig, rewritten := "", false
	if audio {
		csig, _ = ContentSignature(abs)
	}
	audioChanged := csig != "" && csig != j.csig
	// Nor a file whose edit list replays media: the normalize remux reads
	// it through ffmpeg, which would write the repeat into the file for
	// good. Repair file fixes the edit list first.
	if opts.Normalize && missing == 0 && !replays && mp4Exts[strings.ToLower(filepath.Ext(j.rel))] {
		if changed, err := tagnormalize.Normalize(abs); err == nil && changed {
			rewritten = true
			if st, err := os.Stat(abs); err == nil {
				normalized = true
				// The remux preserves mode (internal/fsattr) but not mtime,
				// and necessarily rewrites the container, so both size and
				// mtime move. Re-read both and extract against the
				// post-remux stat, so the witness stamped below describes
				// the file that now exists.
				j.mtime, j.size = st.ModTime().Unix(), st.Size()
			}
		}
	}

	if !audio || rewritten {
		csig, _ = ContentSignature(abs)
	}
	tags := &mp4tags.Tags{}
	var tech *mediainfo.Tech

	// Both readers' errors are kept, not just their success: when neither
	// source works they are the only account of why, and the file is
	// recorded as a failure carrying that text.
	ext := strings.ToLower(filepath.Ext(j.rel))
	tagsOK, mp4Container := false, mp4Exts[ext]
	var tagErr, techErr error
	if mp4Container {
		t, err := mp4tags.ParseFile(abs)
		if tagErr = err; err == nil {
			tags = t
			tagsOK = true
		}
	}
	techOK := false
	if probe {
		t, err := mediainfo.ProbeNice(context.Background(), abs, opts.ProbeNiceLevel)
		if techErr = err; err == nil {
			tech = t
			techOK = true
		}
	}
	if !tagsOK && !techOK {
		return fileUpdate{id: j.id, rel: j.rel, csig: csig, checked: checked, missing: missing, replays: replays, integrity: verdict,
			audioChanged: audioChanged, failed: true, reason: extractFailReason(ext, mp4Container, probe, tagErr, techErr)}
	}
	if audio {
		fillAudioTags(tags, tech, j.nameOf())
	} else {
		// Video: surface descriptive tags from ffprobe when the native
		// mp4tags reader found none — notably QuickTime 'keys'-format
		// (ffmpeg-written) metadata, which mp4tags cannot read. See
		// TC-0001.
		fillTagsFromProbe(tags, tech)
	}
	// The one field neither reader above can supply: an mp3's star rating
	// lives in an ID3v2 POPM frame, which ffprobe does not report at all.
	if tags.Rating == "" && id3Exts[strings.ToLower(filepath.Ext(j.rel))] {
		if p, ok, err := id3.ReadPopularimeter(abs); err == nil && ok {
			tags.Rating = strconv.Itoa(p.Rating)
		}
	}
	var t mediainfo.Tech
	if tech != nil {
		t = *tech
	}

	kind := config.MediaTypeVideo
	if audio {
		kind = config.MediaTypeAudio
	}
	capturedDate := captureDate(tags.Date)
	backfilled, backfillAttempted, backfillFailReason := false, false, ""
	if capturedDate == "" && dateset.ShouldBackfill(kind, opts.BackfillLibOverride, opts.BackfillGlobalOn) {
		backfillAttempted = true
		next := dateset.FromMtime(j.mtime)
		if _, err := dateset.Apply(kind, abs, next, opts.Protect); err == nil {
			capturedDate = next
			backfilled = true
			// The write changed the file's bytes (and, since mtime is no
			// longer preserved on write, its mtime too) — re-read both
			// before the witness below is stamped, same reasoning as the
			// tag-normalize restamp above.
			if st, err := os.Stat(abs); err == nil {
				j.mtime, j.size = st.ModTime().Unix(), st.Size()
			}
			if sig, err := ContentSignature(abs); err == nil {
				csig = sig
			}
		} else {
			backfillFailReason = err.Error()
		}
		// On failure, leave capturedDate empty rather than fail the whole
		// extraction over a missing writer or a locked file — the file
		// stays selectable via missing=date and a later scan retries it.
		// backfillFailReason carries the reason up to writeUpdates, which
		// records it as a retractable diagnostic (see noteBackfillOutcome).
	}

	// Opt-in scan-time thumbnail embed: a video with no cover-art stream
	// at all (t.CoverStreamIndex == nil) gets one, captured at the
	// library's default offset — but only once techOK, so a probe failure
	// (t left zero-value) can never be mistaken for "no cover" and trigger
	// a write this pass has no real evidence for.
	embedded, embedAttempted, embedFailReason := false, false, ""
	if techOK && t.CoverStreamIndex == nil && thumbembed.ShouldEmbed(kind, opts.EmbedDefaultThumbnail, j.rel) {
		embedAttempted = true
		if idx, err := thumbembed.Apply(context.Background(), abs, thumbembed.Options{
			OffsetSeconds: opts.ThumbSeekSeconds,
		}); err == nil {
			embedded = true
			t.CoverStreamIndex = &idx
		} else {
			embedFailReason = err.Error()
		}
		// Re-read size/csig before the witness below is stamped — same
		// reasoning as the backfill restamp above. On failure as well as
		// success: a stale witness would have every later scan see drift and
		// try the write again.
		if st, err := os.Stat(abs); err == nil {
			j.mtime, j.size = st.ModTime().Unix(), st.Size()
		}
		if sig, err := ContentSignature(abs); err == nil {
			csig = sig
		}
		// On failure, the file simply keeps no cover rather than failing
		// the whole extraction — it stays selectable via missing=cover and
		// a later scan retries it. embedFailReason carries the reason up
		// to writeUpdates, which records it as a retractable diagnostic
		// (see noteEmbedOutcome).
	}

	fs := newFieldSet(j.mtime, j.size)
	fs.put("title", tags.Title)
	fs.put("artist", tags.Artist)
	fs.put("album", tags.Album)
	fs.put("album_artist", tags.AlbumArtist)
	fs.put("genre", tags.Genre)
	fs.put("comment", tags.Comment)
	fs.put("date", capturedDate)
	fs.put("catalog_number", tags.CatalogNumber())
	fs.putStrings("keywords", keywords.Split(tags.Keywords))
	fs.putRating(ratingStarsOrUnrated(tags.Rating))
	fs.putInt("width", t.Width)
	fs.putInt("height", t.Height)
	if audio {
		sub := audioSubdoc(t)
		putCatalogIDs(sub, catalogid.FromFreeform(tags.Freeform).Or(catalogid.FromProbe(t.Tags)))
		fs.putSub("audio", sub, "video", "photo")
	} else {
		fs.putSub("video", videoSubdoc(t), "audio", "photo")
		lat, lon, alt, acc := videoLocation(t)
		fs.putLocation(lat, lon, alt, nil, acc)
	}
	u := fs.result(j.id, j.rel)
	u.csig, u.audioChanged = csig, audioChanged
	u.checked, u.missing, u.replays, u.integrity = checked, missing, replays, verdict
	if normalized || backfilled || embedAttempted {
		// The remux/backfill/embed write changed the file; keep the
		// record's stat in sync with disk so the witness matches it
		// (meta_mtime == mtime, meta_size == size) and the next scan sees
		// the file unchanged rather than re-extracting it.
		//
		// embedAttempted, not embedded: PendingFiles compares the witness
		// against these very columns, so stamping only the witness after a
		// failed-but-committed embed would leave them disagreeing and the
		// file pending forever — the same loop from the other side.
		u.normalized = normalized
		u.backfilled = backfilled
		u.embedded = embedded
		u.set["mtime"] = j.mtime
		u.set["size"] = j.size
	}
	u.backfillAttempted = backfillAttempted
	u.backfillFailReason = backfillFailReason
	u.embedAttempted = embedAttempted
	u.embedFailReason = embedFailReason
	return u
}

// extractFailReason explains why both metadata sources came up empty, in
// terms a user can act on. The distinctions matter: ffprobe missing from
// PATH is an operator problem affecting every file, while ffprobe rejecting
// one file is a problem with that file. The old code could not tell them
// apart — both produced the same bare "extraction failed".
func extractFailReason(ext string, mp4Container, probe bool, tagErr, techErr error) string {
	if !probe {
		return "ffprobe not found on PATH; no technical metadata can be read"
	}
	if techErr == nil {
		// Unreachable via extractAV (techErr == nil means techOK), but a
		// reason is cheaper than a caller having to handle "".
		return "no readable metadata"
	}
	if !mp4Container {
		// ffprobe is the only reader for this extension, so its complaint
		// is the whole story.
		return techErr.Error()
	}
	// An MP4-family file that neither reader could open. ffprobe's message
	// is the substantive one; the tag parser's says little more than "this
	// is not an MP4", so it is appended rather than led with.
	if tagErr != nil {
		return fmt.Sprintf("%v (mp4 tags: %v)", techErr, tagErr)
	}
	return techErr.Error()
}

// videoLocation reads capture coordinates from ffprobe's container tags.
// MP4 stores the position in the udta '©xyz' atom, which ffmpeg surfaces
// as the `location` tag; QuickTime (MOV) uses the Apple location key.
// Both hold an ISO 6709 string. accuracy comes from the Apple horizontal-
// accuracy key when present (MOV); MP4 '©xyz' carries no accuracy.
func videoLocation(t mediainfo.Tech) (lat, lon, alt, accuracy *float64) {
	iso := t.Tags["location"]
	if iso == "" {
		iso = t.Tags["com.apple.quicktime.location.iso6709"]
	}
	if iso == "" {
		return nil, nil, nil, nil
	}
	la, lo, a, ok := geo.ParseISO6709(iso)
	if !ok {
		return nil, nil, nil, nil
	}
	if acc, err := strconv.ParseFloat(t.Tags["com.apple.quicktime.location.accuracy.horizontal"], 64); err == nil {
		accuracy = &acc
	}
	return &la, &lo, a, accuracy
}

// DisplayRotation converts ffprobe's rotation (counter-clockwise degrees, a
// signed multiple of 90) to the clockwise turn a player applies to show the
// frame upright: 0, 90, 180 or 270. A phone held upright records -90 and
// this returns 90. Anything that is not a multiple of 90 is 0.
func DisplayRotation(ffprobe int) int {
	if ffprobe%90 != 0 {
		return 0
	}
	return ((-ffprobe)%360 + 360) % 360
}

func videoSubdoc(t mediainfo.Tech) map[string]any {
	m := compact(map[string]any{
		"duration": t.Duration, "video_codec": t.VideoCodec,
		"audio_codec": t.AudioCodec, "bitrate": t.Bitrate,
	})
	// Technical detail of the real video stream (db.VideoMeta). "unknown" is
	// ffprobe's word for absent and is never stored.
	vf := t.VideoFormat
	for k, v := range map[string]string{
		"profile": t.VideoProfile, "pix_fmt": vf.PixFmt, "color_range": vf.Range,
		"color_space": vf.Space, "color_transfer": vf.Transfer, "color_primaries": vf.Primaries,
	} {
		if v != "" && v != "unknown" {
			m[k] = v
		}
	}
	if t.VideoLevel > 0 {
		m["level"] = t.VideoLevel
	}
	if bd := mediainfo.BitDepth(vf.PixFmt); bd > 0 {
		m["bit_depth"] = bd
	}
	if r := DisplayRotation(t.Rotation); r != 0 {
		m["rotation"] = r
	}
	if t.FrameRate > 0 {
		// Two decimals: 29.97, not 29.97002997.
		m["frame_rate"] = math.Round(t.FrameRate*100) / 100
	}
	if chs := chapterDocs(t.Chapters); len(chs) > 0 {
		m["chapters"] = chs
	}
	if subs := subtitleDocs(t.Subtitles); len(subs) > 0 {
		m["subtitles"] = subs
	}
	if t.CoverStreamIndex != nil {
		m["cover_stream"] = *t.CoverStreamIndex
	}
	// Only when there is more than one: a single track is audio_codec
	// already. Read by the encode plan to name, before anything runs, an
	// audio track no MP4 can carry and the one it keeps (convert.EncodeFates).
	if tracks := audioTrackDocs(t.Streams); len(tracks) > 1 {
		m["audio_tracks"] = tracks
	}
	return m
}

// audioTrackDocs is every audio stream's identity, as db.AudioTrack
// subdocuments with empty fields omitted.
func audioTrackDocs(streams []mediainfo.Stream) []map[string]any {
	var out []map[string]any
	for _, st := range streams {
		if st.Type != "audio" {
			continue
		}
		out = append(out, compact(map[string]any{
			"codec": st.Codec, "tag": st.Tag, "channels": st.Channels, "layout": st.Layout,
			"language": st.Language, "title": st.Title,
		}))
	}
	return out
}

// chapterDocs converts extracted chapters to schemaless subdocuments,
// omitting empty end/title (but always keeping start, since a first
// chapter legitimately starts at 0).
func chapterDocs(chapters []mediainfo.Chapter) []map[string]any {
	if len(chapters) == 0 {
		return nil
	}
	out := make([]map[string]any, len(chapters))
	for i, c := range chapters {
		ch := map[string]any{"start": c.Start}
		if c.End > 0 {
			ch["end"] = c.End
		}
		if c.Title != "" {
			ch["title"] = c.Title
		}
		out[i] = ch
	}
	return out
}

// subtitleDocs converts extracted subtitle streams to schemaless
// subdocuments, mirroring chapterDocs. Index is the stream's ordinal
// position within t.Subtitles (the loop variable i), not
// mediainfo.SubtitleStream's own Index field — see db.SubtitleTrack's
// doc comment for why that distinction matters. Ours is computed the
// same way subwrite.inspect already distinguishes a track this server
// wrote from a user's own. Bitmap is computed once here, from Codec, via
// mediainfo.IsBitmapSubtitleCodec — the one classification list this
// server keeps, so neither the read path nor the web client re-derives
// it (finding 3).
func subtitleDocs(subs []mediainfo.SubtitleStream) []map[string]any {
	if len(subs) == 0 {
		return nil
	}
	out := make([]map[string]any, len(subs))
	for i, s := range subs {
		sub := map[string]any{"index": i}
		if s.Language != "" {
			sub["language"] = s.Language
		}
		if subwrite.IsOurs(s.Handler) {
			sub["ours"] = true
		}
		if s.Codec != "" {
			sub["codec"] = s.Codec
			if mediainfo.IsBitmapSubtitleCodec(s.Codec) {
				sub["bitmap"] = true
			}
		}
		out[i] = sub
	}
	return out
}

func audioSubdoc(t mediainfo.Tech) map[string]any {
	m := compact(map[string]any{
		"duration": t.Duration, "audio_codec": t.AudioCodec, "bitrate": t.Bitrate,
		"sample_rate": t.SampleRate, "channels": t.Channels,
		"track": parseTrack(t.Tags["track"]),
	})
	if subs := subtitleDocs(t.Subtitles); len(subs) > 0 {
		m["subtitles"] = subs
	}
	// An audio file's embedded artwork is the only video-type stream
	// ffprobe ever reports for it, so CoverStreamIndex being set at all
	// (regardless of which index) is the whole "has art" signal here.
	if t.CoverStreamIndex != nil {
		m["has_cover"] = true
	}
	return m
}

// putCatalogIDs records the file's catalog ids in its audio subdocument.
// m4a's come from internal/mp4tags' freeform atoms first (the native reader,
// as for every other MP4 tag), then ffprobe's tags, which carry mp3 TXXX
// frames and Vorbis comments (and MP4 freeform names too). An invalid value
// is never recorded (catalogid.FromProbe/FromFreeform).
func putCatalogIDs(sub map[string]any, ids catalogid.IDs) {
	if ids.MusicBrainzReleaseGroup != "" {
		sub[catalogid.FieldMusicBrainzReleaseGroup] = ids.MusicBrainzReleaseGroup
	}
	if ids.ITunesCollection != "" {
		sub[catalogid.FieldITunesCollection] = ids.ITunesCollection
	}
}

// fillTagsFromProbe supplements missing descriptive tags from ffprobe's
// container tags (tech.Tags). For MP4s these include the QuickTime 'keys'
// metadata that internal/mp4tags cannot read, so this is how ffmpeg-tagged
// (keys-format) files surface their title/artist/genre/… until they are
// normalized; for non-MP4 audio it picks up ID3/Vorbis tags. Each field is
// only filled when still empty, so native tags always win.
func fillTagsFromProbe(t *mp4tags.Tags, tech *mediainfo.Tech) {
	if tech == nil {
		return
	}
	pick := func(dst *string, keys ...string) {
		if *dst != "" {
			return
		}
		for _, k := range keys {
			if v := tech.Tags[k]; v != "" {
				*dst = v
				return
			}
		}
	}
	pick(&t.Title, "title")
	pick(&t.Artist, "artist")
	pick(&t.Album, "album")
	pick(&t.AlbumArtist, "album_artist", "albumartist")
	pick(&t.Genre, "genre")
	// Some ffmpeg builds suffix an ID3 comment with its language; kid3 writes
	// "eng". Without these an mp3's comment goes missing after a tag write.
	pick(&t.Comment, "comment", "comment-eng", "comment-xxx")
	pick(&t.Date, "date", "year")
	// Star ratings for the non-MP4 containers: Vorbis comments (flac/ogg)
	// and Matroska tags both spell it RATING, and ffprobe surfaces both.
	// This is the only way those ratings are read — internal/mp4tags reads
	// the 'rate' atom and nothing else. MP4s are unaffected: ffprobe cannot
	// see the 'rate' atom at all, and the native value already won above.
	//
	// mp3 is not covered *here*: its rating is an ID3 POPM frame, which
	// ffprobe does not report. extractAV reads it via internal/id3 after
	// calling this, so leaving Rating empty here is what lets that run.
	pick(&t.Rating, "rating")
}

// fillAudioTags supplements missing audio tags: first from ffprobe's
// container tags (ID3/Vorbis for non-MP4 formats, keys metadata for MP4),
// then artist/album from the Plex-style ARTIST/ALBUM/track layout.
func fillAudioTags(t *mp4tags.Tags, tech *mediainfo.Tech, rel string) {
	fillTagsFromProbe(t, tech)
	parts := strings.Split(rel, "/")
	if len(parts) >= 3 { // ARTIST/ALBUM/.../track.ext
		if t.Artist == "" {
			t.Artist = parts[0]
		}
		if t.Album == "" {
			t.Album = parts[len(parts)-2]
		}
	}
	if t.Title == "" {
		base := parts[len(parts)-1]
		t.Title = strings.TrimSuffix(base, filepath.Ext(base))
	}
}

// parseTrack extracts the leading number from a track tag ("3" or
// "3/12"); 0 when absent or malformed.
func parseTrack(s string) int {
	s, _, _ = strings.Cut(s, "/")
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

// ---------- photo ----------

type photoBatch struct {
	jobs  []pendingFile
	metas map[string]*photometa.Meta // keyed by absolute path
	err   error
	diag  []string // exiftool's stderr lines, for explaining absent entries
}

// diagFor returns the exiftool complaint naming abs, if it made one.
// exiftool reports per-file problems as "Error: <what> - <path>", so the
// path is the only reliable way to attribute a line to a file in a batch.
func (b photoBatch) diagFor(abs string) string {
	for _, ln := range b.diag {
		if strings.Contains(ln, abs) {
			return ln
		}
	}
	return ""
}

func producePhotos(lib config.Library, jobs []pendingFile, workers int, out chan<- fileUpdate, progressW io.Writer, opts ExtractOptions) {
	if !photometa.Available() {
		const reason = "exiftool not found on PATH; no photo metadata can be read"
		fmt.Fprintln(progressW, "warning: "+reason)
		for _, j := range jobs {
			csig, _ := ContentSignature(filepath.Join(lib.Path, filepath.FromSlash(j.rel)))
			out <- fileUpdate{id: j.id, rel: j.rel, csig: csig, failed: true, reason: reason}
		}
		return
	}

	batchCh := make(chan []pendingFile)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range batchCh {
				b := extractPhotoBatch(lib, batch)
				for _, j := range b.jobs {
					abs := filepath.Join(lib.Path, filepath.FromSlash(j.rel))
					var u fileUpdate
					if b.err != nil {
						fmt.Fprintf(progressW, "warning: %v\n", b.err)
						u = fileUpdate{id: j.id, rel: j.rel, failed: true, reason: b.err.Error()}
					} else {
						m := b.metas[abs]
						backfilled, attempted, failReason := backfillPhotoDate(abs, &j, m, opts)
						u = photoUpdate(j, m, b.diagFor(abs))
						if backfilled {
							u.backfilled = true
							u.set["mtime"] = j.mtime
							u.set["size"] = j.size
						}
						u.backfillAttempted = attempted
						u.backfillFailReason = failReason
					}
					u.csig, _ = ContentSignature(abs)
					out <- u
				}
			}
		}()
	}
	for start := 0; start < len(jobs); start += photoBatchSize {
		batchCh <- jobs[start:min(start+photoBatchSize, len(jobs))]
	}
	close(batchCh)
	wg.Wait()
}

// backfillPhotoDate writes a date tag derived from j.mtime onto abs when m
// has none and opts allows it (see dateset.ShouldBackfill), mutating m.Date
// and re-stating j so the caller's fieldSet/witness reflect the file as it
// now exists. Reports whether it wrote. Shared by producePhotos and
// RefreshFile's photo branch so the decision and the write happen in
// exactly one place.
// backfillPhotoDate returns whether it wrote (backfilled), whether it
// attempted a write at all (attempted — false when the file already had a
// date or was not an eligible candidate), and the write's error when it
// attempted and failed (failReason, empty otherwise). Mirrors extractAV's
// own three-way report so writeUpdates can call noteBackfillOutcome for
// either extraction path the same way.
func backfillPhotoDate(abs string, j *pendingFile, m *photometa.Meta, opts ExtractOptions) (backfilled, attempted bool, failReason string) {
	if m == nil || m.Date != "" {
		return false, false, ""
	}
	if !dateset.ShouldBackfill(config.MediaTypePhoto, opts.BackfillLibOverride, opts.BackfillGlobalOn) {
		return false, false, ""
	}
	next := dateset.FromMtime(j.mtime)
	if _, err := dateset.Apply(config.MediaTypePhoto, abs, next, opts.Protect); err != nil {
		return false, true, err.Error()
	}
	m.Date = next
	if st, err := os.Stat(abs); err == nil {
		j.mtime, j.size = st.ModTime().Unix(), st.Size()
	}
	return true, true, ""
}

// photoUpdate builds the update for one photo. diag is exiftool's complaint
// about this file, if it made one; it is the reason when m is nil.
func photoUpdate(j pendingFile, m *photometa.Meta, diag string) fileUpdate {
	if m == nil {
		// exiftool could not read it; stays pending.
		reason := diag
		if reason == "" {
			reason = "exiftool returned no metadata for this file"
		}
		return fileUpdate{id: j.id, rel: j.rel, failed: true, reason: reason}
	}
	rating := -1
	if m.Rating != nil {
		rating = *m.Rating
	}

	fs := newFieldSet(j.mtime, j.size)
	fs.put("title", m.Title)
	fs.put("album", albumFromPath(j.nameOf()))
	fs.put("comment", m.Description)
	fs.put("date", m.Date)
	fs.putRating(rating)
	fs.putInt("width", m.Width)
	fs.putInt("height", m.Height)
	fs.putLocation(m.GPSLat, m.GPSLon, m.Altitude, m.Direction, m.Accuracy)
	fs.putPlace(placeDoc(m))
	fs.putStrings("keywords", keywords.Normalize(m.Keywords))
	fs.putSub("photo", photoSubdoc(m), "video", "audio")
	return fs.result(j.id, j.rel)
}

// placeDoc builds the resolved-location subdocument from a photo's
// XMP/IPTC location tags, omitting empty fields. Empty map => no place.
func placeDoc(m *photometa.Meta) map[string]any {
	p := map[string]any{}
	if m.City != "" {
		p["city"] = m.City
	}
	if m.State != "" {
		p["state"] = m.State
	}
	if m.Country != "" {
		p["country"] = m.Country
	}
	if m.CountryCode != "" {
		p["country_code"] = m.CountryCode
	}
	if m.Sublocation != "" {
		p["sublocation"] = m.Sublocation
	}
	return p
}

func photoSubdoc(m *photometa.Meta) map[string]any {
	sub := map[string]any{}
	if m.Camera != "" {
		sub["camera"] = m.Camera
	}
	return sub
}

func extractPhotoBatch(lib config.Library, batch []pendingFile) photoBatch {
	paths := make([]string, len(batch))
	for i, j := range batch {
		paths[i] = filepath.Join(lib.Path, filepath.FromSlash(j.rel))
	}
	metas, diag, err := photometa.ExtractDiag(paths)
	out := photoBatch{jobs: batch, err: err, diag: diag}
	if err == nil {
		out.metas = make(map[string]*photometa.Meta, len(metas))
		for i := range metas {
			out.metas[metas[i].SourceFile] = &metas[i]
		}
	}
	return out
}

// AlbumFromPath is albumFromPath, exported for the one caller that has to
// apply it a second time: an upload commit reads a photo's metadata while
// the bytes are still in .tc-staging, so it cannot know the parent
// directory until it has placed the file. Re-deriving from the final path
// is what makes an uploaded record identical to the one a later scan of
// the same file would produce.
func AlbumFromPath(rel string) string { return albumFromPath(rel) }

// albumFromPath treats a photo's parent directory name as its album
// (there is no in-file album standard). Files at the library root
// have no album.
func albumFromPath(rel string) string {
	dir := path.Dir(rel)
	if dir == "." || dir == "/" {
		return ""
	}
	return path.Base(dir)
}

// ---------- field-set builder ----------

// fieldSet accumulates $set / $unset fields so that a re-scan both
// records new values and clears ones that disappeared (keeping the
// document schemaless — absent fields simply do not exist).
type fieldSet struct {
	set   map[string]any
	unset map[string]any
}

// newFieldSet seeds the update with the extraction witness. Both halves
// must be stamped together: PendingFiles treats a missing meta_size as
// "needs extraction", so writing only meta_mtime would leave the file
// permanently pending.
func newFieldSet(metaMtime, metaSize int64) *fieldSet {
	return &fieldSet{
		set:   map[string]any{"meta_mtime": metaMtime, "meta_size": metaSize},
		unset: map[string]any{},
	}
}

// captureDate trims a raw AV date tag and drops values that carry no date at
// all. Video/audio dates come straight from ffprobe container tags and the
// ©day atom with no normalization (unlike photos, which exiftool normalizes),
// so a source that writes a blank/whitespace date atom would otherwise be
// stored as a present-but-empty $.date: invisible in the list yet non-NULL, so
// the "needs date" filter (date IS NULL) skips it. Requiring a digit drops
// whitespace/garbage while keeping partial dates like "2023".
func captureDate(s string) string {
	s = strings.TrimSpace(s)
	if !strings.ContainsAny(s, "0123456789") {
		return ""
	}
	return s
}

func (f *fieldSet) put(field, val string) {
	if val != "" {
		f.set[field] = val
	} else {
		f.unset[field] = ""
	}
}

func (f *fieldSet) putInt(field string, val int) {
	if val != 0 {
		f.set[field] = val
	} else {
		f.unset[field] = ""
	}
}

// putFloat sets a float field, or unsets it when the value is nil.
func (f *fieldSet) putFloat(field string, val *float64) {
	if val != nil {
		f.set[field] = *val
	} else {
		f.unset[field] = ""
	}
}

// putLocation sets (or clears) the shared capture-location fields:
// the GeoJSON point plus altitude/direction/accuracy siblings. It is
// used by both photo and A/V extraction so location has one home on the
// document regardless of media type.
func (f *fieldSet) putLocation(lat, lon, alt, direction, accuracy *float64) {
	if lat != nil && lon != nil {
		f.set["gps"] = db.GeoPoint{Type: "Point", Coordinates: []float64{*lon, *lat}}
	} else {
		f.unset["gps"] = ""
	}
	f.putFloat("altitude", alt)
	f.putFloat("direction", direction)
	f.putFloat("accuracy", accuracy)
}

// putPlace sets the resolved-location subdocument, or unsets it when the
// file carries no place tags (so a re-scan clears a place that went away).
func (f *fieldSet) putPlace(place map[string]any) {
	if len(place) > 0 {
		f.set["place"] = place
	} else {
		f.unset["place"] = ""
	}
}

// putStrings sets a list field (normalized, so a re-scan writes exactly
// what the file carries), or unsets it when the list is empty — the same
// clear-on-absence rule as put/putPlace, so a keyword removed from a file
// disappears from the record on the next scan.
func (f *fieldSet) putStrings(field string, vals []string) {
	if len(vals) > 0 {
		f.set[field] = vals
	} else {
		f.unset[field] = ""
	}
}

// putRating sets rating, or unsets it when stars < 0.
func (f *fieldSet) putRating(stars int) {
	if stars >= 0 {
		f.set["rating"] = stars
	} else {
		f.unset["rating"] = ""
	}
}

// putSub sets a non-empty type subdocument (unsetting it when empty)
// and always unsets the other types' subdocuments.
func (f *fieldSet) putSub(field string, sub map[string]any, others ...string) {
	if len(sub) > 0 {
		f.set[field] = sub
	} else {
		f.unset[field] = ""
	}
	for _, o := range others {
		f.unset[o] = ""
	}
}

func (f *fieldSet) result(id string, rel string) fileUpdate {
	return fileUpdate{id: id, rel: rel, set: f.set, unset: f.unset}
}

// verboseLine renders one file's extracted metadata for `scan --verbose`,
// so it is visible exactly what the scanner read and is about to write
// (or why a file failed and stays pending).
func verboseLine(u fileUpdate) string {
	if u.failed {
		return fmt.Sprintf("  ✗ %s (%s)", u.rel, u.reason)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  ✓ %s", u.rel)
	// Descriptive fields in a stable, readable order.
	for _, k := range []string{
		"rating", "title", "artist", "album",
		"album_artist", "genre", "comment", "date", "catalog_number",
		"width", "height",
	} {
		if v, ok := u.set[k]; ok {
			fmt.Fprintf(&b, " %s=%v", k, v)
		}
	}
	// Technical subdocument (video/audio/photo), summarized.
	for _, k := range []string{"video", "audio", "photo"} {
		if sub, ok := u.set[k].(map[string]any); ok {
			fmt.Fprintf(&b, " %s{", k)
			first := true
			for _, sk := range subdocKeys(sub) {
				if !first {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, "%s=%v", sk, sub[sk])
				first = false
			}
			b.WriteString("}")
		}
	}
	// Cleared fields (present in the file document but not in this file).
	if len(u.unset) > 0 {
		fmt.Fprintf(&b, " (unset: %s)", strings.Join(sortedKeys(u.unset), ","))
	}
	return b.String()
}

// subdocKeys returns a subdocument's keys in a stable order.
func subdocKeys(m map[string]any) []string { return sortedKeys(m) }

// sortedKeys returns the keys of a map sorted alphabetically.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---------- shared helpers ----------

// ratingStarsOrUnrated normalizes the MP4 'rate' atom to 0-5 stars,
// or -1 when there is no readable rating tag.
func ratingStarsOrUnrated(raw string) int {
	if stars, ok := ratingStars(raw); ok {
		return stars
	}
	return -1
}

// ratingStars normalizes a raw rating tag value to 0-5 stars. The value
// may come from an MP4 'rate' atom, a Vorbis comment or a Matroska tag —
// none of which agree on a scale, and none of which record which scale
// they used. Three are recognized, widest-apart first:
//
//   - 1-5 is taken literally. Nothing rates on a percent scale in single
//     digits, several tools (and the Matroska spec) use 0-5 outright, and
//     Windows Media Player's 1-star value is also 1, so all three agree
//     here. Without this, a 4 on a 0-5 scale collapsed to 1 star.
//   - Up to 100 is the Kid3/MediaMonkey percent scale (stars x 20). This
//     is what we write — see tagwrite.starPercent — so our own values
//     always round-trip exactly.
//   - Above 100 uses ID3 POPM thresholds (64=2, 128=3, 196=4, 255=5).
//
// The overlap between scales is genuinely ambiguous and cannot be resolved
// from the value alone: Windows Media Player's 2-star 64 reads as 3 here.
// Disambiguating needs the POPM identifier field, which is tracked as a
// later step in TC-0008.
func ratingStars(raw string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 0 {
		return 0, false
	}
	switch {
	case v == 0:
		return 0, true
	case v <= 5:
		return v, true
	case v <= 100:
		s := (v + 10) / 20
		if s < 1 {
			s = 1
		}
		return s, true
	case v >= 224:
		return 5, true
	case v >= 160:
		return 4, true
	case v >= 96:
		return 3, true
	case v >= 32:
		return 2, true
	default:
		return 1, true
	}
}

// compact drops zero-valued entries from a map so technical
// subdocuments stay schemaless (absent = unknown).
func compact(m map[string]any) map[string]any {
	for k, v := range m {
		switch x := v.(type) {
		case string:
			if x == "" {
				delete(m, k)
			}
		case int:
			if x == 0 {
				delete(m, k)
			}
		case int64:
			if x == 0 {
				delete(m, k)
			}
		case float64:
			if x == 0 {
				delete(m, k)
			}
		}
	}
	return m
}
