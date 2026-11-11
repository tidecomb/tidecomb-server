// Package metrics is the only place in this codebase that imports
// prometheus/client_golang.
//
// That rule is what makes the cardinality bound provable rather than
// aspirational. Label values can only come from constants declared here, so a
// test can enumerate them and no handler can pass a file path into a time
// series by accident. It also means the exposition implementation could be
// replaced without touching a call site. TestNoPrometheusImportOutsideMetrics
// enforces it.
//
// The privacy rule, from TC-0028: **library
// is the deepest label**. A library id is bounded (an admin-created row,
// validated to ^[a-z0-9][a-z0-9_-]*$), stable, and the granularity every
// operator question is asked at. A file path, file id, username or search term
// is unbounded and is also the private part — none of them appear here, ever.
//
// Metrics are `internal/metrics`, and it is the only package allowed to import
// `prometheus/client_golang` (enforced by
// `TestNoPrometheusImportOutsideMetrics`). That rule is what makes the
// cardinality bound provable: label values can only be constants declared
// there, so nothing can put a path in a time series by accident, and the
// exposition library stays replaceable. `library` is the deepest label — never
// a file id, path, username or search term. The HTTP `route` label comes from
// `http.Request.Pattern` (read after `mux.ServeHTTP`, which is why
// `metrics.Instrument` wraps the mux rather than sitting in a handler), so the
// SPA catch-all collapses every asset and deep link to `route="/"` by
// construction; `routeLabel` strips the method the pattern carries, since it
// is already its own label.
//
// The `ResponseWriter` wrapper must forward `ReadFrom` and `Flush` —
// `http.ServeContent` streams every byte of media through the `io.ReaderFrom`
// fast path, and hiding it does not fail, it silently turns each stream into a
// userspace copy loop. `GET /metrics` is not behind `s.auth` (a scraper holds
// no cookie): it takes `--metrics-token`/`$TIDECOMB_METRICS_TOKEN` — deliberately
// not the admin token, which is a key to every file — and that flag is what
// turns the endpoint on: `--token` alone does not expose it, because enabling
// a network surface as a side effect of setting an unrelated credential is the
// wrong default.
//
// Absent it (outside open loopback mode) the route is an explicit 404, never a
// fall-through to the SPA. Adding `client_golang` cost 3.6 MB of binary (22.0
// → 25.6), measured against a 6 MB gate because the binary ships inside a
// downloadable .app. Every Signal that names an event is also counted —
// `Server.report` feeds `tidecomb_events_total{event,library}`, so one call site
// yields a log line, a `library_events` row and a metric, and an event name
// this package does not know is folded into `other` rather than becoming a new
// series.
//
// `tagwrite.WriteSafe` returns the route it took (`in_place`/`copy`) rather
// than letting the caller re-derive it, which feeds
// `tidecomb_tag_write_total{library,route}` — the measure of how much of a library
// sits on storage where an edit rewrites the whole file, and of what
// `always_copy_tag_writes` would cost before switching it on.
// `DeleteLibrary`'s hand-purge list gains a third entry:
// `metrics.ForgetLibrary`, or a deleted library's series is reported for the
// life of the process.
//
// Library inventory is read at scrape time, not kept as gauges
// (`internal/metrics/collector.go` + `internal/server/metricsource.go`): `tidecomb
// scan` is a separate process against the same database, so an in-process
// gauge would be blind to a CLI scan and wrong after every restart. The
// `libraries` row is both the authority and already the cache, so a scrape
// costs `ListLibraries` + `LibraryStats` + `JobRuns` — no join, and never a
// query against `files` — behind a 10s snapshot cache, with mount probes
// memoized for 30s because `os.Stat` on a sick USB enclosure blocks and a
// scrape must not hang on the failure it exists to observe.
//
// A gather error counts `tidecomb_scrape_errors_total` and emits nothing rather than
// failing the scrape. `tidecomb_library_online` is the one to watch: an offline
// library skips its scan silently, which is right for the UI and otherwise
// invisible. Settings > Server (`internal/server/serverinfo.go`, global-admin
// only) is the operator-facing half: which exec'd tools are present, their
// versions, and what stops working without each — the panel that turns
// "kid3-cli not found" into "ratings cannot be saved on video" — plus
// maintenance health from `job_runs`, the resolved log path with a tail viewer
// (`GET /api/server-log`, refused while impersonating, since the log spans
// every library), and whether `/metrics` is served.
//
// It is read-only with one deliberate exception: everything else here is a
// flag-decided deployment fact, so the page names the flag rather than
// offering a switch that would let the dashboard widen what a compose file
// declares — except mDNS advertising (`announce_enabled`), which follows
// `metrics_enabled`'s narrow-only rule (a setting may narrow what the flags
// permit, never widen it) and so is safe to expose as a real switch. See
// package discovery.
package metrics
