package metrics

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// snapshotTTL caches a scrape's data for slightly less than a typical scrape
// interval, so a second scraper — or a one-second interval someone set by hand
// — cannot multiply database load, while a normal 15s scrape never sees a
// stale number.
const snapshotTTL = 10 * time.Second

// snapshotTimeout bounds the gather. A scrape that hangs on the exact failure
// it exists to observe (a USB enclosure that has stopped answering) is the
// worst possible outcome.
const snapshotTimeout = 2 * time.Second

// LibrarySnapshot is one library's inventory at scrape time.
//
// Plain data, no prometheus types: the server supplies these, and the whole
// point of the one-package rule is that the server never touches the metrics
// library.
type LibrarySnapshot struct {
	ID       string
	Type     string // video|photo|audio|mixed
	Files    int64
	Bytes    int64
	Online   bool // base path present
	Writable bool // mount is read-write
	Scanning bool
	LastScan int64 // unix seconds; 0 = never scanned
	// Trash figures come from the value a scan cached, never from a walk: the
	// rule for this endpoint is that a scrape runs no query the dashboard does
	// not already run, and walking a trash directory every 15 seconds is the
	// opposite of that. TrashMeasured is emitted so a stale figure is visibly
	// stale.
	TrashBytes    int64
	TrashFiles    int64
	TrashMeasured int64
}

// JobSnapshot is one maintenance job's last success, read from job_runs so it
// survives a restart — unlike an in-process counter, which is exactly why this
// one is a gauge from the database rather than something incremented in memory.
type JobSnapshot struct {
	Job    string
	Scope  string // library id, or "" for server-wide
	LastOK int64  // unix seconds; 0 = never succeeded
}

// Snapshot is everything a scrape reads from outside the registry.
type Snapshot struct {
	Libraries []LibrarySnapshot
	Jobs      []JobSnapshot
}

// SnapshotFunc gathers a Snapshot. It is called at most once per snapshotTTL.
type SnapshotFunc func(context.Context) (Snapshot, error)

// SetSnapshotSource attaches the inventory collector.
//
// These are read at scrape time from the database rather than kept as gauges
// updated on write, for a reason specific to this product: `tidecomb scan` is a
// separate process against the same SQLite file. An in-process gauge would be
// blind to a CLI scan, blind to a second server, and wrong after every restart
// until the next scan. The libraries row is the authority *and* is already the
// cache — a scan updates file_count and total_size — so reading it costs one
// query with no join and no touch of the files table.
func (r *Registry) SetSnapshotSource(fn SnapshotFunc) {
	c := &inventoryCollector{reg: r, source: fn}
	r.inventory = c
	r.MustRegister(c)
}

// inventoryCollector emits const metrics built from a Snapshot.
//
// Const metrics rather than persistent gauges, deliberately: a library that has
// been deleted simply stops being emitted, so there is no stale series anyone
// has to remember to delete. The cache is the one thing that has to be told
// (see invalidate), or a deleted library lingers for the rest of the TTL.
type inventoryCollector struct {
	reg    *Registry
	source SnapshotFunc

	mu     sync.Mutex
	cached Snapshot
	taken  time.Time
	valid  bool
}

var (
	descLibraryFiles = prometheus.NewDesc(
		"tidecomb_library_files", "Files indexed in this library.", []string{"library"}, nil)
	descLibraryBytes = prometheus.NewDesc(
		"tidecomb_library_bytes", "Total size of the files indexed in this library.", []string{"library"}, nil)
	descLibraryOnline = prometheus.NewDesc(
		"tidecomb_library_online",
		"1 when the library's base path is present. An offline library skips its "+
			"scan silently, which is right for the UI and invisible to an operator.",
		[]string{"library"}, nil)
	descLibraryWritable = prometheus.NewDesc(
		"tidecomb_library_writable", "1 when the library's mount is writable by the server.",
		[]string{"library"}, nil)
	descLibraryScanning = prometheus.NewDesc(
		"tidecomb_library_scanning", "1 while a scan is in flight for this library.",
		[]string{"library"}, nil)
	descLibraryLastScan = prometheus.NewDesc(
		"tidecomb_library_last_scan_timestamp_seconds",
		"When this library last completed a scan; absent if never.",
		[]string{"library"}, nil)
	descLibraryInfo = prometheus.NewDesc(
		"tidecomb_library_info", "Library metadata; always 1.", []string{"library", "type"}, nil)
	descTrashBytes = prometheus.NewDesc(
		"tidecomb_library_trash_bytes",
		"Bytes in this library's trash when it was last measured.",
		[]string{"library"}, nil)
	descTrashFiles = prometheus.NewDesc(
		"tidecomb_library_trash_files", "Files in this library's trash when last measured.",
		[]string{"library"}, nil)
	descTrashMeasured = prometheus.NewDesc(
		"tidecomb_library_trash_measured_timestamp_seconds",
		"When the trash figures were taken; absent if never measured.",
		[]string{"library"}, nil)
	descJobLastOK = prometheus.NewDesc(
		"tidecomb_job_last_success_timestamp_seconds",
		"When this maintenance job last succeeded, from job_runs so it survives a restart.",
		[]string{"job", "scope"}, nil)
)

func (c *inventoryCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- descLibraryFiles
	ch <- descLibraryBytes
	ch <- descLibraryOnline
	ch <- descLibraryWritable
	ch <- descLibraryScanning
	ch <- descLibraryLastScan
	ch <- descLibraryInfo
	ch <- descTrashBytes
	ch <- descTrashFiles
	ch <- descTrashMeasured
	ch <- descJobLastOK
}

// Collect emits the snapshot. It never fails a scrape: on a gather error it
// counts the error and emits nothing, because an endpoint that returns 500
// during an incident deletes the data needed to understand the incident.
func (c *inventoryCollector) Collect(ch chan<- prometheus.Metric) {
	snap, ok := c.snapshot()
	if !ok {
		return
	}
	b := func(v bool) float64 {
		if v {
			return 1
		}
		return 0
	}
	for _, l := range snap.Libraries {
		g := func(d *prometheus.Desc, v float64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, l.ID)
		}
		g(descLibraryFiles, float64(l.Files))
		g(descLibraryBytes, float64(l.Bytes))
		g(descLibraryOnline, b(l.Online))
		g(descLibraryWritable, b(l.Writable))
		g(descLibraryScanning, b(l.Scanning))
		if l.LastScan > 0 {
			// Absent rather than zero when never scanned: a zero timestamp
			// reads as 1970 and makes "time since last scan" alerts fire on
			// libraries that have simply never run one.
			g(descLibraryLastScan, float64(l.LastScan))
		}
		ch <- prometheus.MustNewConstMetric(descLibraryInfo, prometheus.GaugeValue, 1, l.ID, l.Type)
		if l.TrashMeasured > 0 {
			// Emitted only once measured, so an unscanned library does not
			// report an empty trash it has never looked at.
			g(descTrashBytes, float64(l.TrashBytes))
			g(descTrashFiles, float64(l.TrashFiles))
			g(descTrashMeasured, float64(l.TrashMeasured))
		}
	}
	for _, j := range snap.Jobs {
		if j.LastOK <= 0 {
			continue
		}
		ch <- prometheus.MustNewConstMetric(descJobLastOK, prometheus.GaugeValue,
			float64(j.LastOK), j.Job, j.Scope)
	}
}

// snapshot returns the cached data, refreshing it when stale.
func (c *inventoryCollector) snapshot() (Snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.valid && time.Since(c.taken) < snapshotTTL {
		return c.cached, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), snapshotTimeout)
	defer cancel()
	snap, err := c.source(ctx)
	if err != nil {
		c.reg.ScrapeError()
		return Snapshot{}, false
	}
	c.cached, c.taken, c.valid = snap, time.Now(), true
	return snap, true
}

// invalidate drops the cached snapshot so the next scrape re-reads.
//
// Called when a library is deleted: the gauges would otherwise go on reporting
// it for the rest of the TTL, and "the deleted library is still listed" is
// exactly the kind of small lie that makes someone stop trusting a dashboard.
func (c *inventoryCollector) invalidate() {
	c.mu.Lock()
	c.valid = false
	c.mu.Unlock()
}
