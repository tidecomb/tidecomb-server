# Metrics

_2026-08-15_

> **These metrics are local only.** Nothing is uploaded, phoned home, or sent to
> a vendor. There is no account and no aggregation service. The counters live in
> the server's memory; `/metrics` serves them over HTTP on your own network,
> only if you turn it on; the daily rollup writes them to the same SQLite file
> everything else lives in, to draw graphs in your own dashboard.
>
> This is worth saying plainly because "metrics" in most software means "we
> collect data about you". Here it means the opposite: numbers about your own
> server that never leave it.

This file is how to use what shipped.

## What is collected, always

The counters increment whether or not you expose them — they are atomic adds in
memory, unreadable from outside the process, and lost on restart. There is
deliberately no switch for that: nothing leaves the process, so there would be
nothing for a switch to protect, and offering one would imply otherwise.

What is optional is where they *go*:

| | Default | Control |
|---|---|---|
| In-process counters | always on | — |
| `GET /metrics` over HTTP | **off** | `--metrics-token`, then the Settings toggle |
| Daily rollup in SQLite | **on** | per-library `usage_stats` |

## Turning on /metrics

Set a scrape credential. **This is what turns the endpoint on** — without it,
`/metrics` returns 404, and setting `--token` alone does not expose it, because
enabling a network surface as a side effect of setting an unrelated credential
is the wrong default.

```sh
tidecomb serve --metrics-token "$(openssl rand -hex 32)"
# or: TIDECOMB_METRICS_TOKEN=… tidecomb serve
```

The token authorizes that one route and nothing else, which is the point of not
reusing the admin `--token`: a scrape config file should not be a key to every
file on the server. The admin token is still accepted, for automation that
already holds it.

Once it is on, **Settings → Server** shows that it is being served, and the
`metrics_enabled` setting can switch it off without a restart. That setting can
only ever *narrow* what the flags permit — there is no value that turns the
endpoint on — so a compose file still fully describes what a deployment can
expose.

### Prometheus

```yaml
scrape_configs:
  - job_name: tidecomb
    static_configs:
      - targets: ["media-server.lan:5831"]
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/tidecomb-token   # the file holds the token, nothing else
```

### By hand

```sh
curl -H "Authorization: Bearer $TIDECOMB_METRICS_TOKEN" http://localhost:8080/metrics
```

### Grafana

[`grafana/tidecomb-dashboard.json`](grafana/tidecomb-dashboard.json) is a ready-made
dashboard for the scrape above: traffic in both directions, request errors and latency,
sign-ins by result, every library's size, files, online and read-write state, scans and
integrity (truncated media, failure events), maintenance jobs, and process health. In
Grafana, **Dashboards > New > Import**, upload the file and pick your Prometheus data source.

It filters on three variables: `Job`, `Server` and `Library`. `Server` is the `deployment`
label, so give each scrape target one; it is also what makes one query draw a line per server:

```yaml
    static_configs:
      - targets: ["media-server.lan:5831"]
        labels: {deployment: home}
      - targets: ["laptop.lan:8080"]
        labels: {deployment: laptop}
```

One scrape job can cover several servers, but `authorization` belongs to the job, so they
then share a scrape token. Without a `deployment` label everything still works; the legends
are just blank. Panels that group by the server's own maintenance-job name use
`exported_job`, which is what Prometheus renames the label to when it collides with its own
`job` (the default); with `honor_labels: true` change those queries to `job`.

Several panels are empty on a new server. A counter does not exist until its first event,
so media, scan and tag-write panels fill in after the first use.

### Per platform

| | How |
|---|---|
| **Docker / compose** | Set `TIDECOMB_METRICS_TOKEN` in the environment. No new port and no `EXPOSE`: the endpoint is on the listener you already publish. |
| **macOS app** | Menu bar > **Advanced Settings…**, add `TIDECOMB_METRICS_TOKEN=…`, save ([details](deploy-macos.md#advanced-settings)). Prometheus reaches it at the Mac's address on port 8080, which needs **Share on Local Network** on. |
| **`task run`** | Already on with the token `dev` — `task metrics` scrapes it, `NAME=tidecomb_http task metrics` filters. |
| **Tests** | Construct the server with `Options{MetricsToken: …}`, or assert against `Registry.Gatherer()` directly, which needs no HTTP and no credential. |

## What is exposed

Prefix `tidecomb_`, seconds and bytes as units, histograms rather than summaries
(summary quantiles cannot be aggregated).

**HTTP** — `tidecomb_http_requests_total{route,method,code}`,
`tidecomb_http_request_duration_seconds{route,method}`, `tidecomb_http_requests_in_flight`.
The `route` label is the matched pattern (`/api/files/{id}`), never the path, so
file ids and asset hashes cannot become labels. On the stream route the duration
is how long a *download* took, not latency.

**Libraries** — `tidecomb_library_files`, `tidecomb_library_bytes`, `tidecomb_library_online`,
`tidecomb_library_writable`, `tidecomb_library_scanning`,
`tidecomb_library_last_scan_timestamp_seconds`, `tidecomb_library_info{type}`,
`tidecomb_library_trash_bytes`, `tidecomb_library_trash_files`,
`tidecomb_library_trash_measured_timestamp_seconds`.

`tidecomb_library_online` is the most valuable one here: an offline library skips its
scan silently, which is right for the dashboard and otherwise invisible.

**Scans** — `tidecomb_scan_runs_total{library,mode,result}`,
`tidecomb_scan_duration_seconds{library}`, `tidecomb_scan_files_total{library,outcome}`,
`tidecomb_scan_extract_failures_total{library}`, `tidecomb_scan_incomplete_total{library}`.

`tidecomb_scan_incomplete_total` is worth an alert of its own. It counts files whose
container declares more bytes than the file holds — truncated media — and
unlike the extraction failures beside it, a file counted here **read back
perfectly**: it is indexed, searchable and half-playable, and only the
container's own arithmetic gives it away. Non-zero on a library that was fine
yesterday means a copy that did not finish or storage that is dropping writes.

Only `mode=verify` sweeps a whole library; the cheaper tiers check the files
they were re-reading anyway, which covers arriving copies and anything that
shrinks after indexing. A file that was *already* truncated when it was first
indexed can only be found by the sweep.

**Jobs** — `tidecomb_job_runs_total{job,result}`, `tidecomb_job_duration_seconds{job}`,
`tidecomb_job_last_success_timestamp_seconds{job,scope}` (read from the database, so
it survives a restart).

**Writes and events** — `tidecomb_events_total{event,library}`,
`tidecomb_tag_write_total{library,route}`, `tidecomb_tag_write_duration_seconds{route}`.

**Media** — `tidecomb_media_bytes_sent_total{library,kind}` (served to clients) and
`tidecomb_media_bytes_received_total{library,kind}` (uploaded into a library).

**Sign-ins** — `tidecomb_login_attempts_total{result}`, where `result` is `ok`,
`bad_credentials` (a wrong username, password or token) or `rate_limited`
(refused by the login rate limit before any password was checked). Never the
username or the client's address. When an address, or one account from an
address, reaches the rate limit, the server also logs one warning naming that
address; it does not log each refused attempt after that.

**Busy** — `tidecomb_work_rejected_total{class}`: requests answered 503 ("busy,
retry shortly") because the thumbnail-render (`render`) or transcode
(`transcode`) budget was full. Clients retry these; a steady rate means the
machine is short of capacity for how it is being used.

Plus `tidecomb_build_info`, `tidecomb_scrape_errors_total`, and the standard `go_*` /
`process_*` collectors.

## Alerts worth having

```promql
# A drive vanished mid-write and damaged a file. Should be zero forever.
increase(tidecomb_events_total{event="write_torn"}[1h]) > 0

# A library nobody is scanning.
time() - tidecomb_library_last_scan_timestamp_seconds > 2 * 86400

# A library that half-mounted, or a path that moved: files purged en masse.
increase(tidecomb_scan_files_total{outcome="purged"}[1h]) > 0.1 * tidecomb_library_files

# Media arriving truncated. Nothing else in the product reports these: the
# files index and half-play, so without this the first symptom is playback
# stopping halfway through, months later.
increase(tidecomb_scan_incomplete_total[1h]) > 0

# Someone is guessing passwords. Worth having on any server reachable from
# the Internet; tune the threshold to how many people sign in.
increase(tidecomb_login_attempts_total{result="bad_credentials"}[15m]) > 20

# The login rate limit is turning someone away.
increase(tidecomb_login_attempts_total{result="rate_limited"}[15m]) > 0

# Maintenance stopped running.
time() - tidecomb_job_last_success_timestamp_seconds{job="session_sweep"} > 7 * 86400
```

## Privacy

**Library is the deepest label.** No file id, path, extension, codec, username,
search term, User-Agent or remote address appears in any series, and a test
enforces that label values come from a fixed set declared in one package.

**But library ids are yours, and they end up in your monitoring system.** They
are bounded and stable, which is the property that makes them safe as a *label*
— it is not a statement that they are private. A library named after something
you would not want on a dashboard, in a scraper's storage, and in whatever
backs that up, should be named something else. There is deliberately no `name`
label, because the free-text name is where people write the revealing thing.

**Nothing about who watched what is recorded anywhere** — not in metrics, not in
events, not in the rollup. That is a deliberate omission rather than a gap.

## The daily rollup

Separately from `/metrics`, the server folds the same counters into one row per
library per day (`library_daily`), so the dashboard can graph a library's
activity without Prometheus and without a metrics store.

- **On by default**, per library, via the `usage_stats` setting. Off means no
  history and deletes what is kept, exactly as `diagnostics = off` does.
- **Kept for two years**, then trimmed by the same weekly job that trims events.
- **Written only when there is something to record**: at most one row per
  library per day when idle (the gauge sample), and nothing at all on later
  ticks that day. It adds no timer — it rides the maintenance tick that runs
  anyway.
- **Read at `GET /api/libraries/{id}/activity?days=30`**, which needs read
  access to that library rather than admin: they are the owner's own numbers.

Two kinds of column — the same distinction Prometheus makes, and using the same
words on purpose:

| Kind | Columns | Holds | Aggregate by |
|---|---|---|---|
| **Counter** | `bytes_sent`, `writes`, `events` | the day's **increase** (what `increase(c[1d])` gives, not a running total) | summing across days |
| **Gauge** | `files`, `bytes`, `trash_bytes` | the day's **last sample** | averaging or max; never summing |

Confusing them is how a graph plots a nonsense sum. A counter column is not
monotonic across days — it starts again at zero each morning — and a gauge
column is a state, so adding up a week of `trash_bytes` produces a number that
means nothing.

**Gauges are sampled once a day even when no counter moved.** Deleting files
changes a library's trash without touching any counter, so a library nobody
streams from would otherwise record nothing on exactly the day its trash grew.
The cost is one row per library per day, written on a scheduler tick that was
running anyway — nothing is woken, and an idle library is still written at most
once a day.

A restart loses at most one tick of unflushed counters (five minutes), and an
ordinary `docker stop` loses nothing — `tidecomb` runs as PID 1, and the shutdown
path flushes before the store closes.

### How it is built

It is fed by `metrics.DrainRollup` (`internal/server/rollup.go`), a drain
rather than a re-read of the Prometheus counters, which removes the
counter-reset trap entirely: there is no "value went backwards" case to detect.
One `ON CONFLICT` upsert expresses both column kinds, since a flush adds to a
counter and replaces a gauge. Prometheus is instantaneous, so a UI built on it
would force a metrics store; this table is why the dashboard needs none.
`DeleteLibrary`'s hand-purge list includes the rollup rows, as its fourth
entry after the one for `metrics.ForgetLibrary`.

The Activity section on the library page graphs it (`web/src/activity.tsx`).
The two column kinds survive into the client or the graph lies: a day with no
row fills with 0 for a counter (nothing happened) and null for a gauge (never
sampled, because the server was off), so the size line breaks rather than
diving to an empty library. That is one argument, `fill(..., missing: 0 | null)`,
and it is the thing not to "simplify".

Trash size is cached on `libraries` (`trash_bytes`, `trash_files`,
`trash_measured`) by a scan and by every delete, trash delete, empty or trash
listing, because the trash is deliberately never indexed and
`trash.List` walks it. It is never measured at scrape or page-load time, and
the walk caps at 50k entries, so a huge trash reports a floor. It is surfaced
on Settings > Server, fullest first.
