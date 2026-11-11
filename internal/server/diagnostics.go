package server

// Recording of scan diagnostics. A dashboard-triggered scan reported only
// counts — "16 failed" named no file and gave no reason, so the one person
// who could fix the files had no way to find them. The scan pipeline now
// reports each unreadable file and the tool's own explanation; this turns
// that stream into library_events rows.
//
// Recording is per-library and opt-out (config.Library.Diagnostics). "Off"
// means no history at all, so a scan of a library with it off also clears
// whatever earlier scans left behind — a privacy switch that only stopped
// new writes while retaining old ones would be misleading.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// eventFlushSize is how many failures accumulate before a write. Failures
// arrive from every extraction worker, and a badly broken library can
// produce thousands.
const eventFlushSize = 100

// recorder collects a scan's diagnostics and writes them in batches.
// The zero-value-ish disabled form (enabled false) discards everything, so
// callers never branch on whether recording is on.
type recorder struct {
	ctx     context.Context
	store   *db.Store
	library string
	enabled bool
	// Retention as the library configures it, applied when the scan ends.
	// Held here rather than read from a constant so a scan and the
	// scheduler's log_prune job enforce the same policy — two places
	// trimming the same table to different limits would make the effective
	// retention depend on which ran last.
	maxEntries int
	maxAge     time.Duration

	mu  sync.Mutex
	buf []db.LibraryEvent
	// retract are file ids whose media_incomplete row must go: files that
	// carried one when this scan started and have now been re-checked. See
	// integrity() for why this event cannot use the blanket clear.
	retract []string
	// flagged is the set of files carrying a media_incomplete row at the
	// start of the scan. Usually empty, in which case no delete is ever
	// queued; membership is what tells integrity() whether a healthy file
	// has an old finding worth retracting.
	flagged map[string]bool

	// retractBackfill and flaggedBackfill are the same pair for
	// EventBackfillFailed, kept separate rather than folded into
	// retract/flagged above: the two events retract on unrelated
	// conditions (a file being whole vs. a backfill write landing), and a
	// file could in principle carry both. See backfillFailure().
	retractBackfill []string
	flaggedBackfill map[string]bool

	// retractEditList and flaggedEditList are the same pair again for
	// EventEditListReplays, which shares media_incomplete's lifecycle (a
	// finding from the integrity check, retracted only by a clean recheck
	// of that file) but not its condition. See integrity().
	retractEditList []string
	flaggedEditList map[string]bool

	// retractTrailing and flaggedTrailing: the same pair for
	// EventTrailingData, under the same DeepChecked guard.
	retractTrailing []string
	flaggedTrailing map[string]bool
}

// newRecorder prepares diagnostics recording for one scan of lib. When the
// library has diagnostics off it also purges any existing history.
func (s *Server) newRecorder(ctx context.Context, lib config.Library) *recorder {
	r := &recorder{
		ctx: ctx, store: s.store, library: lib.ID,
		enabled:    lib.RecordsDiagnostics(),
		maxEntries: lib.LogRetentionEntries(),
		maxAge:     lib.LogRetentionAge(),
	}
	if !r.enabled {
		if err := s.store.ClearEvents(ctx, lib.ID); err != nil {
			slog.Error("clearing diagnostics", "library", lib.ID, "err", err)
		}
		return r
	}
	// Per-file failures describe the library as it is now, not a running
	// log: without this every scan would append a fresh copy of the same
	// rows. The scan-level history (scan_done/scan_error) is kept.
	if err := s.store.ClearEventsFor(ctx, lib.ID, db.EventExtractFailed); err != nil {
		slog.Error("clearing extraction failures", "library", lib.ID, "err", err)
	}
	// media_incomplete cannot be cleared the same way — see integrity().
	flagged, err := s.store.EventFileIDs(ctx, lib.ID, db.EventMediaIncomplete)
	if err != nil {
		slog.Error("reading incomplete-media findings", "library", lib.ID, "err", err)
	}
	r.flagged = flagged
	// backfill_failed cannot be blanket-cleared either — see
	// backfillFailure(): a file that failed once stays not-pending once its
	// other fields extract fine, so an ordinary scan never revisits it to
	// re-produce the row a blanket clear just deleted.
	flaggedBackfill, err := s.store.EventFileIDs(ctx, lib.ID, db.EventBackfillFailed)
	if err != nil {
		slog.Error("reading backfill failures", "library", lib.ID, "err", err)
	}
	r.flaggedBackfill = flaggedBackfill
	flaggedEditList, err := s.store.EventFileIDs(ctx, lib.ID, db.EventEditListReplays)
	if err != nil {
		slog.Error("reading edit-list findings", "library", lib.ID, "err", err)
	}
	r.flaggedEditList = flaggedEditList
	flaggedTrailing, err := s.store.EventFileIDs(ctx, lib.ID, db.EventTrailingData)
	if err != nil {
		slog.Error("reading trailing-data findings", "library", lib.ID, "err", err)
	}
	r.flaggedTrailing = flaggedTrailing
	return r
}

// failure is the scan.MetaOptions.OnFailure sink. It is called from the
// extraction workers, so it takes the lock like any other mutator.
func (r *recorder) failure(f scan.Failure) {
	if !r.enabled {
		return
	}
	r.mu.Lock()
	r.buf = append(r.buf, db.LibraryEvent{
		Library: r.library,
		TS:      time.Now().Unix(),
		Level:   db.LevelError,
		Event:   db.EventExtractFailed,
		FileID:  f.ID,
		Path:    f.Path,
		Detail:  db.TrimDetail(f.Reason),
	})
	full := len(r.buf) >= eventFlushSize
	r.mu.Unlock()
	if full {
		r.flush()
	}
}

// integrity is the scan.MetaOptions.OnIntegrity sink: the result of the
// completeness check for every file the scan looked at, whole ones included.
//
// It cannot use the blanket ClearEventsFor that failure() relies on. That
// works for extract_failed because every scan re-visits the same candidate
// set, so a wipe-and-rewrite leaves the truth. This event is different in
// both directions: an ordinary scan checks only the pending files, so a wipe
// would erase what a --verify sweep found across the whole library the night
// before — and yet a finding must still disappear once the file is restored,
// or the list goes on accusing a healthy file forever.
//
// So a finding is retracted only by the scan that re-checked that exact file
// and found it whole. The delete is queued rather than issued because it must
// land before the insert for the same file (a file still incomplete gets both,
// in one flush), and it is skipped entirely unless the file is one of the few
// carrying an old row.
func (r *recorder) integrity(i scan.Incomplete) {
	if !r.enabled {
		return
	}
	r.mu.Lock()
	if r.flagged[i.ID] {
		r.retract = append(r.retract, i.ID)
	}
	if i.Missing > 0 {
		r.buf = append(r.buf, db.LibraryEvent{
			Library: r.library,
			TS:      time.Now().Unix(),
			Level:   db.LevelError,
			Event:   db.EventMediaIncomplete,
			FileID:  i.ID,
			Path:    i.Path,
			Detail:  incompleteDetail(i),
		})
	}
	// The edit-list verdict follows the same rule, but only when this check
	// actually looked at it: Refresh and restore-metadata report
	// truncation alone, and their zero value must not retract a finding.
	if i.DeepChecked {
		if r.flaggedEditList[i.ID] {
			r.retractEditList = append(r.retractEditList, i.ID)
		}
		if i.EditListReplays {
			r.buf = append(r.buf, db.LibraryEvent{
				Library: r.library,
				TS:      time.Now().Unix(),
				Level:   db.LevelWarn,
				Event:   db.EventEditListReplays,
				FileID:  i.ID,
				Path:    i.Path,
				Detail:  editListDetail,
			})
		}
		if r.flaggedTrailing[i.ID] {
			r.retractTrailing = append(r.retractTrailing, i.ID)
		}
		if i.TrailingJunk > 0 {
			r.buf = append(r.buf, db.LibraryEvent{
				Library: r.library,
				TS:      time.Now().Unix(),
				Level:   db.LevelWarn,
				Event:   db.EventTrailingData,
				FileID:  i.ID,
				Path:    i.Path,
				Detail:  trailingDetail(i.TrailingJunk),
			})
		}
	}
	full := len(r.buf) >= eventFlushSize
	r.mu.Unlock()
	if full {
		r.flush()
	}
}

// backfillFailure is the scan.MetaOptions.OnBackfillOutcome sink: the
// verdict for every file this pass actually attempted to backfill (unlike
// OnFailure/OnIntegrity, a file this pass never considered — already dated,
// or not eligible — reports nothing here at all).
//
// It cannot use failure()'s blanket ClearEventsFor, for the same reason
// integrity() cannot: a backfill-failed file otherwise extracts fine, so
// its witness updates and an ordinary scan never revisits it — a blanket
// clear at the next scan's start would delete the row and nothing would
// ever re-produce it, even though the underlying file is still dateless.
// So a finding is retracted only by the pass that re-attempted that exact
// file and either succeeded or found it no longer a candidate.
func (r *recorder) backfillFailure(b scan.BackfillOutcome) {
	if !r.enabled {
		return
	}
	r.mu.Lock()
	if r.flaggedBackfill[b.ID] {
		r.retractBackfill = append(r.retractBackfill, b.ID)
	}
	if b.Reason != "" {
		r.buf = append(r.buf, db.LibraryEvent{
			Library: r.library,
			TS:      time.Now().Unix(),
			Level:   db.LevelWarn,
			Event:   db.EventBackfillFailed,
			FileID:  b.ID,
			Path:    b.Path,
			Detail:  db.TrimDetail(b.Reason),
		})
	}
	full := len(r.buf) >= eventFlushSize
	r.mu.Unlock()
	if full {
		r.flush()
	}
}

// editListDetail is the edit_list_replays event text: what is wrong in
// terms of what the user sees, and the fix, so the finding is actionable
// from the diagnostics list alone.
const editListDetail = "the file's edit list plays the same media more than once, " +
	"so it reads longer than it is and any encode or remux repeats it. " +
	"Fix: open the file and use Repair file (nothing is re-encoded)."

// incompleteDetail describes the shortfall in the terms the user needs: how
// much media is gone. It deliberately does not speculate about the cause —
// tagwrite already distinguishes a write that tore here and now (ErrTorn)
// from a file that arrived damaged (ErrIncomplete), and this check only ever
// sees the second.
//
// The loss is stated as playing time when the sample tables say how much,
// since "the last 8.8 s" is what a viewer can judge; bytes only when they
// cannot be read. Repair file can end the file cleanly at what is there —
// only a backup brings the missing part back.
func incompleteDetail(i scan.Incomplete) string {
	lost := humanBytes(i.Missing) + " of media is"
	if i.MissingSeconds >= 0.05 {
		lost = fmt.Sprintf("the last %s of this file are", humanSeconds(i.MissingSeconds))
	}
	return fmt.Sprintf("%s missing: the file was cut short. Repair file can end it cleanly at "+
		"what is there; only a backup can bring back the missing part.", lost)
}

// trailingDetail is the trailing_data event text.
func trailingDetail(junk int64) string {
	return fmt.Sprintf("%s of stray data follow the end of the media; nothing is missing. "+
		"Repair file removes it.", humanBytes(junk))
}

// humanSeconds renders a loss of playing time: "0.4 s", "8.8 s", "4 min 40 s".
func humanSeconds(s float64) string {
	if s < 60 {
		return fmt.Sprintf("%.1f s", s)
	}
	m := int(s) / 60
	return fmt.Sprintf("%d min %d s", m, int(s)-m*60)
}

// humanBytes renders a byte count the way the dashboard's formatSize does,
// so a detail string written here reads like every other size in the UI.
func humanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	v, i := float64(n), -1
	for {
		v /= 1024
		i++
		if v < 1024 || i == len(units)-1 {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// scanDone records the summary of a successful scan.
func (r *recorder) scanDone(mode scan.SelectMode, res *scanResult) {
	if !r.enabled {
		return
	}
	level := db.LevelInfo
	if res.MetaFailed > 0 || res.MetaIncomplete > 0 || res.MetaBackfillFailed > 0 {
		level = db.LevelWarn
	}
	r.append(db.LibraryEvent{
		Library: r.library,
		TS:      time.Now().Unix(),
		Level:   level,
		Event:   db.EventScanDone,
		Detail:  scanSummary(mode, res),
	})
}

// scanError records a scan that failed outright (an unmounted library, a
// database error) as opposed to individual files failing to extract.
func (r *recorder) scanError(err error) {
	if !r.enabled {
		return
	}
	r.append(db.LibraryEvent{
		Library: r.library,
		TS:      time.Now().Unix(),
		Level:   db.LevelError,
		Event:   db.EventScanError,
		Detail:  db.TrimDetail(err.Error()),
	})
}

// scanSummary renders a finished scan in the same shape the dashboard and
// CLI print, so the history reads like the line the user saw at the time.
func scanSummary(mode scan.SelectMode, r *scanResult) string {
	s := fmt.Sprintf("%s scan: %d files — %d added, %d updated, %d moved, %d purged, %d unchanged",
		mode, r.Found, r.Added, r.Updated, r.Moved, r.Purged, r.Unchanged)
	if r.MetaPending > 0 {
		s += fmt.Sprintf("; metadata %d of %d re-read", r.MetaUpdated, r.MetaPending)
		if r.MetaFailed > 0 {
			s += fmt.Sprintf(", %d failed", r.MetaFailed)
		}
	}
	// Reported outside the metadata clause because it is not conditional on
	// anything having been re-read: a verify sweep can check every file,
	// re-extract none of them, and still be the pass that finds the damage.
	if r.MetaIncomplete > 0 {
		s += fmt.Sprintf("; %d incomplete", r.MetaIncomplete)
	}
	if r.MetaBackfillFailed > 0 {
		s += fmt.Sprintf("; %d date backfill failed", r.MetaBackfillFailed)
	}
	return s
}

func (r *recorder) append(e db.LibraryEvent) {
	r.mu.Lock()
	r.buf = append(r.buf, e)
	r.mu.Unlock()
}

// flush writes and empties the buffers. Failing to record diagnostics must
// never fail the scan, so errors are logged and dropped.
//
// Retractions are applied before appends, and that order is load-bearing: a
// file that is still incomplete is queued for both in the same integrity()
// call, so deleting afterwards would remove the row that was just written.
func (r *recorder) flush() {
	r.mu.Lock()
	batch, retract, retractBackfill := r.buf, r.retract, r.retractBackfill
	retractEditList, retractTrailing := r.retractEditList, r.retractTrailing
	r.buf, r.retract, r.retractBackfill = nil, nil, nil
	r.retractEditList, r.retractTrailing = nil, nil
	r.mu.Unlock()
	if len(retract) > 0 {
		if err := r.store.DeleteEventsForFiles(r.ctx, r.library, db.EventMediaIncomplete, retract); err != nil {
			slog.Error("retracting incomplete-media findings", "library", r.library, "err", err)
		}
	}
	if len(retractEditList) > 0 {
		if err := r.store.DeleteEventsForFiles(r.ctx, r.library, db.EventEditListReplays, retractEditList); err != nil {
			slog.Error("retracting edit-list findings", "library", r.library, "err", err)
		}
	}
	if len(retractTrailing) > 0 {
		if err := r.store.DeleteEventsForFiles(r.ctx, r.library, db.EventTrailingData, retractTrailing); err != nil {
			slog.Error("retracting trailing-data findings", "library", r.library, "err", err)
		}
	}
	if len(retractBackfill) > 0 {
		if err := r.store.DeleteEventsForFiles(r.ctx, r.library, db.EventBackfillFailed, retractBackfill); err != nil {
			slog.Error("retracting backfill failures", "library", r.library, "err", err)
		}
	}
	if len(batch) == 0 {
		return
	}
	if err := r.store.AppendEvents(r.ctx, batch); err != nil {
		slog.Error("recording diagnostics", "library", r.library, "events", len(batch), "err", err)
	}
}

// close flushes the tail of the buffer and bounds the retained history.
func (r *recorder) close() {
	if !r.enabled {
		return
	}
	r.flush()
	// Applying retention here as well as on the scheduler's timer is not
	// redundant: a scan is what grows this table, so bounding it at the
	// end keeps a single badly broken library from sitting at many times
	// its cap until the next scheduled prune comes round.
	var olderThan int64
	if r.maxAge > 0 {
		olderThan = time.Now().Add(-r.maxAge).Unix()
	}
	if _, err := r.store.ApplyEventRetention(r.ctx, r.library, r.maxEntries, olderThan); err != nil {
		slog.Error("pruning diagnostics", "library", r.library, "err", err)
	}
}
