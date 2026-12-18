package metrics

import (
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Namespace prefixes every metric.
const Namespace = "tidecomb"

// httpBuckets are latency buckets for the HTTP surface.
//
// Per-domain rather than shared, and deliberately not client_golang's defaults:
// this range is chosen for an API and a dashboard, where anything past ten
// seconds is already a failure. Scans and conversions get their own sets when
// they land — their useful range is minutes.
//
// A note for whoever reads a dashboard: on /api/files/{id}/stream this measures
// how long the *download* took, so a feature-length video lands in +Inf. That
// is harmless (per-route series pollute nothing else) but it is not latency.
var httpBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

// Registry is this process's metrics, explicitly registered.
//
// Not the default registry and not promauto: nothing should be able to
// self-register behind our back, and a test wants a clean registry per case
// rather than whatever a previous test left in a global.
type Registry struct {
	reg *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	httpInFlight prometheus.Gauge
	buildInfo    *prometheus.GaugeVec
	scrapeErrors prometheus.Counter

	events       *prometheus.CounterVec
	tagWrites    *prometheus.CounterVec
	workRejected *prometheus.CounterVec
	loginAttempt *prometheus.CounterVec
	tagWriteTime *prometheus.HistogramVec

	inventory    *inventoryCollector
	scanRuns     *prometheus.CounterVec
	scanTime     *prometheus.HistogramVec
	scanFiles    *prometheus.CounterVec
	scanFailures *prometheus.CounterVec
	scanBroken   *prometheus.CounterVec
	jobRuns      *prometheus.CounterVec
	jobTime      *prometheus.HistogramVec
	bytesSent    *prometheus.CounterVec
	bytesRecv    *prometheus.CounterVec
	uploads      *prometheus.CounterVec

	// rollup is a second, drainable tally of the same events, for the daily
	// rollup in SQLite.
	//
	// A separate accumulator rather than re-reading the Prometheus counters,
	// because draining removes a whole class of bug: a reader of cumulative
	// counters has to detect a process restart (the value going backwards) and
	// treat the current value as the delta, and getting that wrong produces
	// numbers that look plausible and are quietly wrong. A drain has no such
	// case — it takes what has accumulated and zeroes it. Both are fed from one
	// call site, so they cannot disagree about what happened, only about the
	// window they describe.
	rollupMu sync.Mutex
	rollup   map[string]*RollupDelta
}

// RollupDelta is what happened to one library since the last drain.
//
// Deltas only. Levels — file counts, bytes on disk, trash size — are read from
// the database at flush time by the caller, because they are facts about the
// library rather than things that happened to it.
type RollupDelta struct {
	BytesSent int64 // media bytes served
	// BytesRecv is media bytes *accepted* from clients. It is a separate
	// counter rather than a signed adjustment to BytesSent because the two
	// answer different questions — "is this library being read" and "is
	// anything backing up into it" — and a link that is saturated in one
	// direction says nothing about the other.
	BytesRecv int64
	Uploads   int64 // files committed into the library
	Writes    int64 // tag writes attempted
	Events    int64 // reported events (failures)
}

// Bounded label values for scans and jobs. Same reasoning as knownEvents: an
// unexpected value is folded into "other" rather than becoming a series.
var (
	knownScanModes = map[string]bool{"pending": true, "verify": true, "all": true}
	// not_mounted is its own result rather than an error: an offline library is
	// the normal state of a removable drive, and counting it as a failure would
	// make the error rate meaningless on exactly the setups this product is for.
	knownScanResults  = map[string]bool{"ok": true, "error": true, "not_mounted": true}
	knownScanOutcomes = map[string]bool{
		"added": true, "updated": true, "moved": true, "purged": true, "unchanged": true,
	}
	knownJobs = map[string]bool{
		"scan": true, "log_prune": true, "temp_sweep": true,
		"session_sweep": true, "thumb_evict": true, "upload_sweep": true,
		"history_prune": true, "artwork_prune": true, "analyze": true,
	}
	// skipped is recorded even though the scheduler deliberately does not
	// record a *run* for it — the counter is what explains why last_success is
	// going stale on a library whose drive is unplugged.
	knownJobResults = map[string]bool{"ok": true, "error": true, "skipped": true}
)

// scanBuckets span a pending scan of a small library (seconds) to a full
// re-extract of a large one (hours). The HTTP buckets would put every scan in
// +Inf.
var scanBuckets = []float64{1, 5, 15, 60, 300, 900, 1800, 3600, 7200, 21600}

// Event names accepted as a label value.
//
// The list is the enforcement point for the whole cardinality argument: an
// event this package has not been told about is counted as "other" rather than
// becoming a new series, so a typo or a name invented at a call site cannot
// grow the metric. It mirrors telemetry's vocabulary, and the duplication is
// deliberate — telemetry must not import this package, and a compile-time
// coupling between them would be a worse trade than a list a test keeps in
// step.
//
// ⚠️ That test is TestKnownEventsCoversTheVocabulary, and it did not exist
// until 2026-08-22 — this comment claimed it did. Two names had silently gone
// missing in the meantime (temp_swept, upload_failed), so every one of those
// events was counted as "other": present in the logs and in library_events,
// invisible in the metric that was supposed to alert on it. An unenforced
// convention between two packages is not a convention.
var knownEvents = map[string]bool{
	"extract_failed":    true,
	"media_incomplete":  true,
	"backfill_failed":   true,
	"scan_done":         true,
	"scan_error":        true,
	"write_failed":      true,
	"write_torn":        true,
	"convert_failed":    true,
	"delete_failed":     true,
	"move_failed":       true,
	"job_failed":        true,
	"temp_swept":        true,
	"upload_failed":     true,
	"encode_failed":     true,
	"repair_failed":     true,
	"edit_list_replays": true,
	"trailing_data":     true,
}

// Tag-write routes, the two paths tagwrite.WriteSafe can take.
const (
	RouteInPlace = "in_place"
	RouteCopy    = "copy"
)

// Work classes a request can be turned away from with 503 when its budget
// is full (TC-0183 stage 3): short renders (cold thumbnails, views,
// subtitle extraction) and long ffmpeg runs (transcoded downloads).
const (
	WorkRender    = "render"
	WorkTranscode = "transcode"
)

// Login outcomes (TC-0183): a success, a wrong username/password/token, and
// an attempt refused by the rate limit before any password was checked.
// Outcome only — never the username or the client address, which are the
// private and unbounded parts. The ratio of the last two to the first is
// what an alert on an Internet-exposed server watches.
const (
	LoginOK             = "ok"
	LoginBadCredentials = "bad_credentials"
	LoginRateLimited    = "rate_limited"
)

// tagWriteBuckets span an in-place tag edit (milliseconds, dominated by kid3's
// process startup) and a whole-file copy of a large video (tens of seconds).
// The HTTP buckets are wrong for both ends of that.
var tagWriteBuckets = []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}

// New builds a registry with the process collectors attached.
//
// The Go and process collectors are worth their weight here specifically:
// detached scan and convert jobs plus a bounded worker pool are exactly the
// shape that leaks goroutines, and a goroutine count over time is how you see
// it.
func New(apiVersion, goVersion string) *Registry {
	r := &Registry{reg: prometheus.NewRegistry(), rollup: map[string]*RollupDelta{}}

	r.httpRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "http", Name: "requests_total",
		Help: "HTTP requests by matched route, method and status class.",
	}, []string{"route", "method", "code"})

	r.httpDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace, Subsystem: "http", Name: "request_duration_seconds",
		Help:    "HTTP request duration by matched route and method.",
		Buckets: httpBuckets,
	}, []string{"route", "method"}) // no code: it multiplies every bucket for a question nobody asks

	r.httpInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace, Subsystem: "http", Name: "requests_in_flight",
		Help: "HTTP requests currently being served.",
	})

	r.buildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: Namespace, Name: "build_info",
		Help: "Build and contract versions; always 1.",
	}, []string{"api_version", "go_version"})

	r.scrapeErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace, Name: "scrape_errors_total",
		Help: "Scrapes that could not gather part of their data.",
	})

	// The counter behind every Signal that names an event. One metric rather
	// than one per event, because the event name is already the join key
	// across the log and library_events — making it a label keeps the three
	// tiers describing the same thing, and a new event name gets a metric
	// without anyone remembering to add one.
	r.events = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Name: "events_total",
		Help: "Reported events by name and library ('' for server-wide).",
	}, []string{"event", "library"})

	r.tagWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "tag_write", Name: "total",
		Help: "Tag writes by library and the path taken (in_place or copy).",
	}, []string{"library", "route"})

	r.workRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "work", Name: "rejected_total",
		Help: "Requests answered 503 because their work budget was full, by class (render, transcode).",
	}, []string{"class"})

	r.loginAttempt = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "login", Name: "attempts_total",
		Help: "Sign-in attempts by result (ok, bad_credentials, rate_limited).",
	}, []string{"result"})

	r.tagWriteTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace, Subsystem: "tag_write", Name: "duration_seconds",
		Help:    "Tag write duration by path taken.",
		Buckets: tagWriteBuckets,
	}, []string{"route"}) // no library: the question is what the path costs, not whose file it was

	r.scanRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "scan", Name: "runs_total",
		Help: "Scans by library, tier and outcome.",
	}, []string{"library", "mode", "result"})

	r.scanTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace, Subsystem: "scan", Name: "duration_seconds",
		Help:    "Scan duration by library.",
		Buckets: scanBuckets,
	}, []string{"library"})

	r.scanFiles = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "scan", Name: "files_total",
		Help: "Files a scan added, updated, moved, purged or left unchanged. " +
			"A purge spike is the signal that a drive half-mounted or a path moved.",
	}, []string{"library", "outcome"})

	r.scanFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "scan", Name: "extract_failures_total",
		Help: "Files whose metadata could not be extracted.",
	}, []string{"library"})

	// The counter that answers "is this storage eating my media". Unlike
	// extract_failures_total, a file counted here read back perfectly: it is
	// indexed, searchable and half-playable, and only the container's own
	// arithmetic gives it away. A non-zero value on a library that was fine
	// yesterday is a copy that did not finish or a drive that is dropping
	// writes.
	r.scanBroken = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "scan", Name: "incomplete_total",
		Help: "Files found truncated: the container declares more bytes than the file holds.",
	}, []string{"library"})

	r.jobRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "job", Name: "runs_total",
		Help: "Scheduled maintenance runs by job and outcome.",
	}, []string{"job", "result"})

	r.bytesSent = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "media", Name: "bytes_sent_total",
		Help: "Media bytes served, by library and kind. The signal for whether " +
			"a library is being used at all.",
	}, []string{"library", "kind"})

	// Bytes in, against bytes out above. An appliance whose whole purpose is
	// to receive a phone's camera roll would otherwise look idle: the
	// existing counter only moves when something is served.
	r.bytesRecv = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "media", Name: "bytes_received_total",
		Help: "Media bytes accepted from clients, by library and kind. Counted " +
			"as chunks are written, so an upload in progress moves it.",
	}, []string{"library", "kind"})

	// Outcomes, not just failures. A duplicate is the expected result of a
	// repeat backup rather than a problem, so an error rate computed against
	// committed-only would climb every night on a healthy server; keeping the
	// three in one counter is what makes the ratio mean something.
	r.uploads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace, Subsystem: "media", Name: "uploads_total",
		Help: "Upload commits by library and outcome: committed, duplicate or failed.",
	}, []string{"library", "result"})

	r.jobTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: Namespace, Subsystem: "job", Name: "duration_seconds",
		Help:    "Scheduled maintenance duration by job.",
		Buckets: scanBuckets,
	}, []string{"job"})

	r.reg.MustRegister(
		r.httpRequests, r.httpDuration, r.httpInFlight, r.buildInfo, r.scrapeErrors,
		r.events, r.tagWrites, r.tagWriteTime, r.workRejected, r.loginAttempt,
		r.scanRuns, r.scanTime, r.scanFiles, r.scanFailures, r.scanBroken, r.jobRuns, r.jobTime,
		r.bytesRecv, r.uploads,
		r.bytesSent,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	r.buildInfo.WithLabelValues(apiVersion, goVersion).Set(1)
	return r
}

// Handler serves the exposition format.
//
// Errors during gathering are reported rather than turned into a 500: a
// metrics endpoint that fails during an incident deletes the data you need to
// understand the incident.
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.reg, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
		ErrorLog:      nil,
		Registry:      r.reg,
	})
}

// ScrapeError counts a partial gather, for collectors that choose to serve what
// they have rather than fail.
func (r *Registry) ScrapeError() { r.scrapeErrors.Inc() }

// Gatherer exposes the registry for tests and for collectors registered later.
func (r *Registry) Gatherer() prometheus.Gatherer { return r.reg }

// MustRegister adds a collector, for the phases that add their own.
func (r *Registry) MustRegister(cs ...prometheus.Collector) { r.reg.MustRegister(cs...) }

// routeLabel turns a ServeMux pattern into the route label.
//
// A pattern registered with a method carries it in the string ("GET /healthz"),
// and the method is already its own label — repeating it inside the route both
// wastes bytes on every series and stops an operator aggregating across methods
// on one path. The pattern is otherwise used verbatim: it is written by us, in
// server.go, and is therefore the bounded set this label is allowed to draw
// from.
func routeLabel(pattern string) string {
	if pattern == "" {
		return "other"
	}
	if i := strings.IndexByte(pattern, ' '); i > 0 {
		return pattern[i+1:]
	}
	return pattern
}

// Instrument wraps a mux with the HTTP metrics.
//
// It must wrap the *mux*, not sit inside a handler, because the route label
// comes from http.Request.Pattern — which ServeMux fills in on the request
// itself as it dispatches. Reading it after next.ServeHTTP therefore yields
// the matched pattern ("/api/files/{id}"), never the raw path, so the classic
// unbounded-path-label mistake is impossible by construction rather than by
// discipline: even the SPA catch-all collapses every asset and deep link to
// route="/".
//
// Two consequences worth stating: the same *http.Request pointer must be
// passed through (a clone would not carry the pattern back), and an empty
// pattern — a request no route matched — becomes "other" rather than a label
// per URL.
func (r *Registry) Instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := timeNow()
		r.httpInFlight.Inc()
		defer r.httpInFlight.Dec()

		rec := newRecorder(w)
		next.ServeHTTP(rec, req)

		route := routeLabel(req.Pattern)
		method := req.Method
		r.httpRequests.WithLabelValues(route, method, strconv.Itoa(rec.status)).Inc()
		r.httpDuration.WithLabelValues(route, method).Observe(timeSince(start))
	})
}

// Event counts one reported event.
//
// An unknown name is folded into "other" rather than admitted as a label
// value: the vocabulary is a contract, and a metric is the wrong place to
// discover that someone broke it. library is "" for server-wide events, which
// is a bounded value like any other.
func (r *Registry) Event(event, library string) {
	if !knownEvents[event] {
		event = "other"
	}
	r.events.WithLabelValues(event, library).Inc()
	r.addRollup(library, func(d *RollupDelta) { d.Events++ })
}

// WorkRejected counts one request turned away (503) because its class's
// budget was full. Class only — never who or what was asked for, which is
// the private part (finding 7's observability rule).
func (r *Registry) WorkRejected(class string) {
	if class != WorkRender && class != WorkTranscode {
		class = "other"
	}
	r.workRejected.WithLabelValues(class).Inc()
}

// LoginAttempt counts one sign-in attempt by result.
func (r *Registry) LoginAttempt(result string) {
	if result != LoginOK && result != LoginBadCredentials && result != LoginRateLimited {
		result = "other"
	}
	r.loginAttempt.WithLabelValues(result).Inc()
}

// TagWrite records one tag write: which path it took, and how long it took.
//
// The route is the whole point. It says how much of a library sits on storage
// where an edit rewrites the file — which is both the exposure the 2026-08-15
// incident came from and, read the other way, what turning on
// always_copy_tag_writes would cost before anyone turns it on.
func (r *Registry) TagWrite(library, route string, seconds float64) {
	if route != RouteInPlace && route != RouteCopy {
		route = "other"
	}
	r.tagWrites.WithLabelValues(library, route).Inc()
	r.tagWriteTime.WithLabelValues(route).Observe(seconds)
	r.addRollup(library, func(d *RollupDelta) { d.Writes++ })
}

// ScanFinished records one completed scan.
func (r *Registry) ScanFinished(library, mode, result string, seconds float64) {
	if !knownScanModes[mode] {
		mode = "other"
	}
	if !knownScanResults[result] {
		result = "other"
	}
	r.scanRuns.WithLabelValues(library, mode, result).Inc()
	// A skipped scan took no time worth recording, and observing a near-zero
	// duration for one would drag the histogram toward a number that never
	// happened.
	if result != "not_mounted" {
		r.scanTime.WithLabelValues(library).Observe(seconds)
	}
}

// ScanFiles records what a scan did to the index.
func (r *Registry) ScanFiles(library, outcome string, n int) {
	if n <= 0 {
		return
	}
	if !knownScanOutcomes[outcome] {
		outcome = "other"
	}
	r.scanFiles.WithLabelValues(library, outcome).Add(float64(n))
}

// ScanExtractFailures records files whose metadata could not be read.
func (r *Registry) ScanExtractFailures(library string, n int) {
	if n > 0 {
		r.scanFailures.WithLabelValues(library).Add(float64(n))
	}
}

// ScanIncomplete records files found to be truncated.
func (r *Registry) ScanIncomplete(library string, n int) {
	if n > 0 {
		r.scanBroken.WithLabelValues(library).Add(float64(n))
	}
}

// JobFinished records one scheduled maintenance run.
func (r *Registry) JobFinished(job, result string, seconds float64) {
	if !knownJobs[job] {
		job = "other"
	}
	if !knownJobResults[result] {
		result = "other"
	}
	r.jobRuns.WithLabelValues(job, result).Inc()
	if result != "skipped" {
		r.jobTime.WithLabelValues(job).Observe(seconds)
	}
}

// MediaBytesSent records bytes served from a library.
//
// Called once per response rather than per chunk: the question is "is this
// library being used", and a counter updated on every write would cost a lock
// per buffer for a number nobody reads at that resolution.
func (r *Registry) MediaBytesSent(library, kind string, n int64) {
	if n <= 0 {
		return
	}
	if !knownKinds[kind] {
		kind = "other"
	}
	r.bytesSent.WithLabelValues(library, kind).Add(float64(n))
	r.addRollup(library, func(d *RollupDelta) { d.BytesSent += n })
}

// MediaBytesReceived records bytes accepted into a library.
//
// Called once per chunk, unlike MediaBytesSent's once per response. The
// asymmetry is deliberate: an upload's chunks are megabytes apart rather than
// buffer-sized, and a 4 GB video that takes an hour would otherwise show as
// nothing at all until it finished — which is the opposite of what someone
// watching a backup wants to see.
func (r *Registry) MediaBytesReceived(library, kind string, n int64) {
	if n <= 0 {
		return
	}
	if !knownKinds[kind] {
		kind = "other"
	}
	r.bytesRecv.WithLabelValues(library, kind).Add(float64(n))
	r.addRollup(library, func(d *RollupDelta) { d.BytesRecv += n })
}

// Upload outcomes, bounded like every other label value here.
const (
	UploadCommitted = "committed"
	UploadDuplicate = "duplicate"
	UploadFailed    = "failed"
)

var knownUploadResults = map[string]bool{
	UploadCommitted: true, UploadDuplicate: true, UploadFailed: true,
}

// UploadFinished records one commit's outcome.
//
// Only a committed upload adds to the daily rollup's file count: a duplicate
// added nothing to the library, and counting it would make the graph claim
// files that are not there. The Prometheus counter still sees all three,
// because "how much of tonight's backup was already here" is a real question
// and the answer is not available anywhere else.
func (r *Registry) UploadFinished(library, result string) {
	if !knownUploadResults[result] {
		result = "other"
	}
	r.uploads.WithLabelValues(library, result).Inc()
	if result == UploadCommitted {
		r.addRollup(library, func(d *RollupDelta) { d.Uploads++ })
	}
}

// knownKinds bounds the kind label to the three a file can be.
var knownKinds = map[string]bool{"video": true, "photo": true, "audio": true}

// addRollup applies fn to a library's pending delta.
func (r *Registry) addRollup(library string, fn func(*RollupDelta)) {
	r.rollupMu.Lock()
	defer r.rollupMu.Unlock()
	d, ok := r.rollup[library]
	if !ok {
		d = &RollupDelta{}
		r.rollup[library] = d
	}
	fn(d)
}

// DrainRollup returns and clears what has accumulated since the last call.
//
// Libraries with nothing to report are absent, which is what lets an idle
// server write nothing at all: the flush has no rows, so it touches no disk
// and spins up no drive.
func (r *Registry) DrainRollup() map[string]RollupDelta {
	r.rollupMu.Lock()
	defer r.rollupMu.Unlock()
	if len(r.rollup) == 0 {
		return nil
	}
	out := make(map[string]RollupDelta, len(r.rollup))
	for lib, d := range r.rollup {
		out[lib] = *d
	}
	r.rollup = map[string]*RollupDelta{}
	return out
}

// ForgetLibrary drops every series carrying this library id.
//
// Deleting a library already has to purge library_events and job_runs by hand
// — there is no FK, on purpose — and in-process counters are the third thing in
// that list. Without this a deleted library's id stays in the metrics for the
// life of the process: a series that will never be written again, reported as
// though it were live, in a system whose whole premise is bounded labels.
func (r *Registry) ForgetLibrary(id string) {
	labels := prometheus.Labels{"library": id}
	r.events.DeletePartialMatch(labels)
	r.tagWrites.DeletePartialMatch(labels)
	r.scanRuns.DeletePartialMatch(labels)
	r.scanTime.DeletePartialMatch(labels)
	r.scanFiles.DeletePartialMatch(labels)
	r.scanFailures.DeletePartialMatch(labels)
	r.scanBroken.DeletePartialMatch(labels)
	r.bytesSent.DeletePartialMatch(labels)
	r.bytesRecv.DeletePartialMatch(labels)
	r.uploads.DeletePartialMatch(labels)
	r.rollupMu.Lock()
	delete(r.rollup, id)
	r.rollupMu.Unlock()
	// The inventory gauges are const metrics built from a snapshot, so they
	// need no purge — but they do need the cache dropped, or they would go on
	// reporting the deleted library until the TTL expires.
	if r.inventory != nil {
		r.inventory.invalidate()
	}
}

// LabelValues reports the bounded sets this package will emit, for the test
// that proves the cardinality claim rather than asserting it.
func LabelValues() map[string][]string {
	events := make([]string, 0, len(knownEvents)+1)
	for e := range knownEvents {
		events = append(events, e)
	}
	events = append(events, "other")
	keys := func(m map[string]bool) []string {
		out := make([]string, 0, len(m)+1)
		for k := range m {
			out = append(out, k)
		}
		return append(out, "other")
	}
	return map[string][]string{
		"event":   events,
		"route":   {RouteInPlace, RouteCopy, "other"},
		"mode":    keys(knownScanModes),
		"result":  append(keys(knownScanResults), keys(knownJobResults)...),
		"outcome": keys(knownScanOutcomes),
		"job":     keys(knownJobs),
		"kind":    keys(knownKinds),
	}
}
