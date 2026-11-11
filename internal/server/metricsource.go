package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/metrics"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// mountCheckTTL memoizes the filesystem probes separately from the snapshot
// cache, and for longer.
//
// os.Stat on a spun-down or half-dropped USB enclosure can block for seconds —
// the 2026-08-15 incident was a drive doing exactly that — and a scrape that
// hangs on the failure it exists to observe is the worst outcome available.
// Thirty seconds is far below the rate at which a drive is plugged or
// unplugged, and far above a scrape interval.
const mountCheckTTL = 30 * time.Second

// mountState is one library path's last probe.
type mountState struct {
	online   bool
	writable bool
	at       time.Time
}

// metricsSource gathers the inventory a scrape reports.
//
// The queries are deliberately the ones the library listing already runs per
// page load — LibraryStats and JobRuns, neither of which joins or touches the
// files table. The rule to hold as this grows: *the metrics endpoint runs no
// query the dashboard does not already run, and never touches files.* Anything
// that would break it (per-kind counts, trash sizes) gets computed at scan time
// into a libraries column instead.
type metricsSource struct {
	srv *Server

	mu     sync.Mutex
	mounts map[string]mountState
}

func newMetricsSource(s *Server) *metricsSource {
	return &metricsSource{srv: s, mounts: map[string]mountState{}}
}

// snapshot implements metrics.SnapshotFunc.
func (m *metricsSource) snapshot(ctx context.Context) (metrics.Snapshot, error) {
	libs, err := m.srv.store.ListLibraries(ctx)
	if err != nil {
		return metrics.Snapshot{}, err
	}
	stats, err := m.srv.libraryStats(ctx)
	if err != nil {
		return metrics.Snapshot{}, err
	}
	runs, err := m.srv.store.JobRuns(ctx)
	if err != nil {
		return metrics.Snapshot{}, err
	}

	snap := metrics.Snapshot{Libraries: make([]metrics.LibrarySnapshot, 0, len(libs))}
	for _, lib := range libs {
		online, writable := m.mountOf(lib.Path)
		l := metrics.LibrarySnapshot{
			ID:       lib.ID,
			Type:     string(lib.Type),
			Online:   online,
			Writable: writable,
			Scanning: m.srv.scans.running(lib.ID),
		}
		if st, ok := stats[lib.ID]; ok {
			l.Files, l.Bytes = st.FileCount, st.TotalSize
			l.TrashBytes, l.TrashFiles = st.TrashBytes, st.TrashFiles
			l.TrashMeasured = st.TrashMeasured
			if st.LastScan != nil {
				l.LastScan = *st.LastScan
			}
		}
		snap.Libraries = append(snap.Libraries, l)
	}
	for _, r := range runs {
		if r.LastOK.IsZero() {
			continue
		}
		snap.Jobs = append(snap.Jobs, metrics.JobSnapshot{
			Job: r.Job, Scope: r.Scope, LastOK: r.LastOK.Unix(),
		})
	}
	return snap, nil
}

// mountOf returns the memoized online/writable state of a library path.
func (m *metricsSource) mountOf(path string) (online, writable bool) {
	m.mu.Lock()
	if st, ok := m.mounts[path]; ok && time.Since(st.at) < mountCheckTTL {
		m.mu.Unlock()
		return st.online, st.writable
	}
	m.mu.Unlock()

	// Probed outside the lock: a stat on a sick drive can block, and holding
	// the lock through it would queue every other library behind it.
	st := mountState{online: mounted(path), at: time.Now()}
	if st.online {
		st.writable = pathWritable(path)
	}

	m.mu.Lock()
	m.mounts[path] = st
	m.mu.Unlock()
	return st.online, st.writable
}

// jobResultLabel names a scheduled run's outcome for the metric.
//
// A skipped job is its own outcome rather than an error: the scheduler skips
// deliberately (an offline library, a scan already in flight) and deliberately
// records no run, so this counter is the only thing that explains why a job's
// last_success is going stale.
func jobResultLabel(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, errJobSkipped):
		return "skipped"
	default:
		return "error"
	}
}

// scanResultLabel names a scan's outcome, keeping an offline library out of
// the error rate — a removable drive being unplugged is not a fault, and
// counting it as one would make the error rate meaningless on exactly the
// setups this product is for.
func scanResultLabel(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, scan.ErrNotMounted):
		return "not_mounted"
	default:
		return "error"
	}
}
