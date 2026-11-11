// Library activity graphs: the dashboard half of the daily rollup.
//
// The server keeps one row per library per day (library_daily, written on the
// maintenance tick and at shutdown) and serves the window at
// GET /api/libraries/{id}/activity. This renders it as the two questions the
// rollup was built to answer — is this library being used, and is it growing.
//
// Two rules run through everything here:
//
//  1. Counters and gauges are different animals and never share an axis.
//     bytes_sent/writes/events are a day's *increase*, so summing a range is
//     the meaningful aggregate. files/bytes/trash_bytes are that day's *last
//     sample*, so a first-to-last delta means something and a sum means
//     nothing.
//
//  2. A day with no row is not a zero. For a counter it is ("nothing was
//     served that day"); for a gauge it is "never sampled", because the
//     server was off — and plotting that as zero draws a cliff to an empty
//     library on a day nothing happened to it. Counters fill with 0, gauges
//     fill with null and the line breaks. That is the whole of fill().
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, DailyRow, Library, LibraryActivity, formatSize } from "./api";

// The window presets. Fixed regardless of how much history exists: asking for
// a year on a five-day-old install renders five days plus the "History begins"
// line, which is the honest answer rather than a hidden control.
const RANGES = [7, 30, 90, 365];

// One day on a chart's x axis. null is "never sampled" (a gauge on a day the
// server was down); 0 is "none happened" (a counter on the same day).
export interface Point {
  day: string;
  value: number | null;
}

interface Series {
  name: string;
  points: Point[];
  // "accent" is the subject, "dim" is context. This is the emphasis form —
  // one hue plus gray — rather than two hues, because size is the story and
  // trash is the aside.
  tone: "accent" | "dim";
}

// ---- dates ------------------------------------------------------------

// parseDay reads the local calendar date the rollup stores. Deliberately not
// new Date("2026-08-15"), which is parsed as UTC and lands on the previous
// day west of Greenwich — the exact confusion the table's local-date key
// exists to avoid.
const parseDay = (d: string) => new Date(d + "T00:00:00");

const pad2 = (n: number) => String(n).padStart(2, "0");

const dayKey = (d: Date) =>
  `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;

function addDays(d: Date, n: number): Date {
  const out = new Date(d);
  out.setDate(out.getDate() + n);
  return out;
}

const shortDay = (day: string) =>
  parseDay(day).toLocaleDateString(undefined, { day: "numeric", month: "short" });

const longDay = (day: string) =>
  parseDay(day).toLocaleDateString(undefined, {
    weekday: "short",
    day: "numeric",
    month: "short",
    year: "numeric",
  });

// axisDays returns the calendar days the panels plot, oldest first.
//
// The window starts at the later of (today - range) and the first recorded
// day: before that first row this library was not keeping totals at all, and
// zero-filling the stretch before it would claim months of silence that
// nobody ever observed.
function axisDays(rows: DailyRow[], range: number, today: Date): string[] {
  const end = dayKey(today);
  let start = dayKey(addDays(today, -(range - 1)));
  if (rows.length > 0 && rows[0].day > start) start = rows[0].day;
  if (start > end) return [];
  const out: string[] = [];
  for (let cur = parseDay(start); dayKey(cur) <= end; cur = addDays(cur, 1)) {
    out.push(dayKey(cur));
  }
  return out;
}

// fill materializes one column against the axis. `missing` carries the whole
// counter/gauge distinction: 0 for a counter, null for a gauge.
function fill(
  axis: string[],
  byDay: Map<string, DailyRow>,
  pick: (r: DailyRow) => number,
  missing: 0 | null
): Point[] {
  return axis.map((day) => {
    const row = byDay.get(day);
    return { day, value: row ? pick(row) : missing };
  });
}

// ---- scales and labels ------------------------------------------------

// niceTicks rounds the y axis to three clean values over [0, top]. Bytes step
// in binary units so a label lands on 2 GiB rather than 2.147 GB.
function niceTicks(max: number, bytes: boolean): { ticks: number[]; top: number } {
  if (!(max > 0)) return { ticks: [0], top: 1 };
  const base = bytes ? 1024 : 10;
  let unit = 1;
  while (max / unit >= base) unit *= base;
  // Every mantissa here halves cleanly, so the midpoint tick is always a
  // round number too.
  const mant = bytes
    ? [1, 1.5, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48, 64, 96, 128, 192, 256, 384,
       512, 768, 1024]
    : [2, 4, 6, 10];
  const m = mant.find((s) => s >= max / unit - 1e-9) ?? mant[mant.length - 1];
  const top = m * unit;
  return { ticks: [0, top / 2, top], top };
}

// xTickIndexes labels both ends plus enough interior days to fill the width,
// so labels thin out as the window widens rather than colliding.
function xTickIndexes(n: number, width: number): number[] {
  if (n <= 1) return n === 1 ? [0] : [];
  const want = Math.max(2, Math.min(n, Math.floor(width / 110)));
  const out: number[] = [];
  for (let k = 0; k < want; k++) {
    out.push(Math.round((k * (n - 1)) / (want - 1)));
  }
  return Array.from(new Set(out));
}

// byteLabel drops formatSize's trailing ".0" — an axis reading "6 GiB" is
// quieter than "6.0 GiB", and the tooltip carries the precise figure.
function byteLabel(v: number): string {
  return formatSize(Math.round(v)).replace(/\.0 /, " ");
}

const countLabel = (v: number) => Math.round(v).toLocaleString();

// barPath draws a column with a rounded cap and a square baseline: the data
// end is the end that gets the radius.
function barPath(x: number, y: number, w: number, h: number, r: number): string {
  const rr = Math.min(r, w / 2, h);
  if (rr <= 0) return `M${x} ${y}h${w}v${h}h${-w}Z`;
  return (
    `M${x} ${y + h}V${y + rr}a${rr} ${rr} 0 0 1 ${rr} ${-rr}` +
    `h${w - 2 * rr}a${rr} ${rr} 0 0 1 ${rr} ${rr}V${y + h}Z`
  );
}

// linePath starts a fresh subpath after every gap, so a day the server was
// down reads as a break rather than a dive to an empty library.
function linePath(
  points: Point[],
  xAt: (i: number) => number,
  yAt: (v: number) => number
): string {
  let d = "";
  let pen = false;
  points.forEach((p, i) => {
    if (p.value === null) {
      pen = false;
      return;
    }
    d += `${pen ? "L" : "M"}${xAt(i).toFixed(1)} ${yAt(p.value).toFixed(1)}`;
    pen = true;
  });
  return d;
}

// ---- the plot ---------------------------------------------------------

interface PlotProps {
  title: string;
  subtitle?: string;
  axis: string[];
  series: Series[];
  bytes: boolean;
  ariaSummary: string;
  height?: number;
  kind?: "columns" | "line";
  loading?: boolean;
}

const PAD = { top: 10, right: 16, bottom: 20, left: 60 };

// Half the tooltip's widest realistic content, used to keep it inside the
// plot. A measured width would be exact and would also mean a layout read on
// every pointer move.
const TIP_HALF = 80;

function Plot({
  title,
  subtitle,
  axis,
  series,
  bytes,
  ariaSummary,
  height = 150,
  kind = "columns",
  loading,
}: PlotProps) {
  const wrapRef = useRef<HTMLDivElement>(null);
  const [w, setW] = useState(0);
  const [at, setAt] = useState<number | null>(null);

  // Width comes from the element, height is fixed: a viewBox that stretched
  // would scale strokes and text non-uniformly with the window.
  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setW(el.clientWidth));
    ro.observe(el);
    setW(el.clientWidth);
    return () => ro.disconnect();
  }, []);

  const n = axis.length;
  const plotW = Math.max(1, w - PAD.left - PAD.right);
  const plotH = Math.max(1, height - PAD.top - PAD.bottom);
  const band = plotW / Math.max(1, n);
  const xAt = (i: number) => PAD.left + band * i + band / 2;

  const maxV = series.reduce(
    (m, s) => s.points.reduce((mm, p) => Math.max(mm, p.value ?? 0), m),
    0
  );
  const { ticks, top } = niceTicks(maxV, bytes);
  const yAt = (v: number) => PAD.top + plotH * (1 - v / top);
  const label = bytes ? byteLabel : countLabel;

  const move = (e: React.PointerEvent<SVGRectElement>) => {
    const box = e.currentTarget.getBoundingClientRect();
    const i = Math.floor((e.clientX - box.left) / band);
    setAt(Math.max(0, Math.min(n - 1, i)));
  };
  const key = (e: React.KeyboardEvent<SVGSVGElement>) => {
    const step =
      e.key === "ArrowLeft" ? -1 : e.key === "ArrowRight" ? 1 : 0;
    if (step === 0) {
      if (e.key === "Home") setAt(0);
      else if (e.key === "End") setAt(n - 1);
      else return;
    } else {
      setAt((prev) =>
        Math.max(0, Math.min(n - 1, (prev === null ? (step > 0 ? -1 : n) : prev) + step))
      );
    }
    e.preventDefault();
  };

  const xTicks = xTickIndexes(n, plotW);

  return (
    <div className={`chart${loading ? " chart-loading" : ""}`} ref={wrapRef}>
      <h4>{title}</h4>
      {subtitle && <p className="chart-sub">{subtitle}</p>}
      {series.length > 1 && (
        <p className="chart-legend">
          {series.map((s) => (
            <span key={s.name}>
              <svg className="legend-key" width="14" height="8" aria-hidden="true">
                <line
                  className={s.tone === "dim" ? "line line-dim" : "line"}
                  x1="1"
                  y1="4"
                  x2="13"
                  y2="4"
                />
              </svg>
              {s.name}
            </span>
          ))}
        </p>
      )}
      {w > 0 && n > 0 && (
        <svg
          width={w}
          height={height}
          role="img"
          aria-label={ariaSummary}
          tabIndex={0}
          onKeyDown={key}
          onBlur={() => setAt(null)}
        >
          {ticks.map((t) => (
            <g key={t}>
              <line
                className={t === 0 ? "axis-line" : "grid"}
                x1={PAD.left}
                y1={yAt(t)}
                x2={w - PAD.right}
                y2={yAt(t)}
              />
              <text
                className="axis-text"
                x={PAD.left - 8}
                y={yAt(t)}
                textAnchor="end"
                dominantBaseline="middle"
              >
                {label(t)}
              </text>
            </g>
          ))}

          {kind === "columns" &&
            series[0].points.map((p, i) => {
              const v = p.value ?? 0;
              if (v <= 0) return null;
              const gap = band >= 6 ? 2 : band >= 3 ? 1 : 0;
              const bw = Math.min(24, Math.max(1, band - gap));
              // A day that served a single byte still gets a visible mark;
              // rounding it away would read as a day that served nothing.
              const h = Math.max(1, yAt(0) - yAt(v));
              return (
                <path
                  key={p.day}
                  className="bar"
                  d={barPath(xAt(i) - bw / 2, yAt(0) - h, bw, h, bw >= 8 ? 4 : 0)}
                />
              );
            })}

          {kind === "line" &&
            series.map((s) => (
              <g key={s.name}>
                <path
                  className={s.tone === "dim" ? "line line-dim" : "line"}
                  d={linePath(s.points, xAt, yAt)}
                />
                {/* A day whose neighbours were both never sampled strokes no
                    line at all — the shape a server that ran once in a week
                    produces — so it gets a dot of its own. */}
                {s.points.map((p, i) =>
                  p.value !== null &&
                  (s.points[i - 1]?.value ?? null) === null &&
                  (s.points[i + 1]?.value ?? null) === null ? (
                    <circle
                      key={p.day}
                      className={s.tone === "dim" ? "dot dot-dim" : "dot"}
                      cx={xAt(i)}
                      cy={yAt(p.value)}
                      r="2.5"
                    />
                  ) : null
                )}
              </g>
            ))}

          {kind === "line" &&
            (() => {
              const s = series[0];
              const i = lastSampled(s.points);
              if (i < 0) return null;
              const v = s.points[i].value as number;
              return (
                <g>
                  <circle className="dot" cx={xAt(i)} cy={yAt(v)} r="4" />
                  {/* One direct label, on the series the chart is about; the
                      rest of the values live in the tooltip and the table. */}
                  <text
                    className="end-label"
                    x={w - PAD.right}
                    y={Math.max(PAD.top + 9, yAt(v) - 10)}
                    textAnchor="end"
                  >
                    {label(v)}
                  </text>
                </g>
              );
            })()}

          {at !== null && at < n && (
            <line
              className="crosshair"
              x1={xAt(at)}
              y1={PAD.top}
              x2={xAt(at)}
              y2={yAt(0)}
            />
          )}

          {xTicks.map((i) => (
            <text
              key={i}
              className="axis-text"
              x={
                i === 0
                  ? PAD.left
                  : i === n - 1
                  ? w - PAD.right
                  : xAt(i)
              }
              y={height - 6}
              textAnchor={i === 0 ? "start" : i === n - 1 ? "end" : "middle"}
            >
              {shortDay(axis[i])}
            </text>
          ))}

          <rect
            className="hit"
            x={PAD.left}
            y={PAD.top}
            width={plotW}
            height={plotH}
            onPointerMove={move}
            onPointerLeave={() => setAt(null)}
          />
        </svg>
      )}
      {at !== null && at < n && (
        <div
          className="chart-tip"
          style={{
            // Centred on the day, but held far enough from either edge that
            // the tooltip cannot spill out of the panel and give the page a
            // horizontal scrollbar.
            left:
              w > 2 * TIP_HALF
                ? Math.max(TIP_HALF, Math.min(w - TIP_HALF, xAt(at)))
                : w / 2,
          }}
        >
          {series.map((s) => {
            const v = s.points[at]?.value ?? null;
            return (
              <div className="tip-row" key={s.name}>
                <svg className="legend-key" width="12" height="8" aria-hidden="true">
                  <line
                    className={s.tone === "dim" ? "line line-dim" : "line"}
                    x1="1"
                    y1="4"
                    x2="11"
                    y2="4"
                  />
                </svg>
                <span className="tip-value">
                  {v === null ? "not recorded" : label(v)}
                </span>
                <span className="tip-name">{s.name}</span>
              </div>
            );
          })}
          <div className="tip-day">{longDay(axis[at])}</div>
        </div>
      )}
    </div>
  );
}

function lastSampled(points: Point[]): number {
  for (let i = points.length - 1; i >= 0; i--) if (points[i].value !== null) return i;
  return -1;
}

function firstSampled(points: Point[]): number {
  for (let i = 0; i < points.length; i++) if (points[i].value !== null) return i;
  return -1;
}

// ---- tiles ------------------------------------------------------------

function StatTile({
  label,
  value,
  note,
  warn,
}: {
  label: string;
  value: string;
  note?: string;
  warn?: boolean;
}) {
  return (
    <div className="activity-tile">
      <div className="tile-label">{label}</div>
      <div className={warn ? "tile-value warn" : "tile-value"}>{value}</div>
      {note && <div className="tile-note">{note}</div>}
    </div>
  );
}

// ---- the section ------------------------------------------------------

export function ActivitySection({
  lib,
  canManage,
}: {
  lib: Library;
  canManage: boolean;
}) {
  const [range, setRange] = useState(30);
  const [data, setData] = useState<LibraryActivity | null>(null);
  const [loading, setLoading] = useState(false);
  const [openCharts, setOpenCharts] = useState(true);
  const [openTable, setOpenTable] = useState(false);

  const libID = lib.id;
  const load = useCallback(async () => {
    setLoading(true);
    try {
      return await api.libraryActivity(libID, range);
    } finally {
      setLoading(false);
    }
  }, [libID, range]);

  // Fetched on mount rather than on expand, unlike Diagnostics and Trash:
  // those are usually-empty lists, this is a summary that is always relevant
  // and whose headline numbers need the data to say anything at all. A month
  // is a few kilobytes of JSON.
  useEffect(() => {
    let live = true;
    load()
      .then((d) => live && setData(d))
      // A viewer who typed the URL gets a 403, and an error banner would be
      // the wrong reading of it: it means there is nothing here to show, so
      // the section simply does not appear. Same reasoning as the trash
      // listing above.
      .catch(() => live && setData(null));
    return () => {
      live = false;
    };
  }, [load]);

  const shaped = useMemo(() => {
    const rows = data?.days ?? [];
    const byDay = new Map(rows.map((r) => [r.day, r]));
    const axis = axisDays(rows, range, new Date());
    const inWindow = axis.length > 0 ? rows.filter((r) => r.day >= axis[0]) : [];
    const sum = (pick: (r: DailyRow) => number) =>
      inWindow.reduce((t, r) => t + pick(r), 0);
    const size = fill(axis, byDay, (r) => r.bytes, null);
    const trash = fill(axis, byDay, (r) => r.trash_bytes, null);
    return {
      axis,
      byDay,
      served: fill(axis, byDay, (r) => r.bytes_sent, 0),
      received: fill(axis, byDay, (r) => r.bytes_recv ?? 0, 0),
      size,
      trash,
      totalServed: sum((r) => r.bytes_sent),
      totalReceived: sum((r) => r.bytes_recv ?? 0),
      totalUploads: sum((r) => r.uploads ?? 0),
      totalWrites: sum((r) => r.writes),
      totalEvents: sum((r) => r.events),
      // A gauge permits exactly one summary over a window: first to last.
      sizeNow: lastSampled(size) < 0 ? null : size[lastSampled(size)].value,
      sizeThen: firstSampled(size) < 0 ? null : size[firstSampled(size)].value,
      first: rows.length > 0 ? rows[0].day : "",
    };
  }, [data, range]);

  if (!data) return null;

  const { axis } = shaped;
  const windowStart = dayKey(addDays(new Date(), -(range - 1)));
  const clipped = shaped.first !== "" && shaped.first > windowStart;
  const peak = shaped.served.reduce(
    (m, p) => ((p.value ?? 0) > (m.value ?? 0) ? p : m),
    { day: "", value: 0 } as Point
  );
  const peakRecv = shaped.received.reduce(
    (m, p) => ((p.value ?? 0) > (m.value ?? 0) ? p : m),
    { day: "", value: 0 } as Point
  );

  const controls = (
    <div className="activity-controls">
      <label>
        Range{" "}
        <select
          value={range}
          onChange={(e) => setRange(Number(e.target.value))}
        >
          {RANGES.map((d) => (
            <option key={d} value={d}>
              {d === 365 ? "Last year" : `Last ${d} days`}
            </option>
          ))}
        </select>
      </label>
    </div>
  );

  return (
    <div className="columns-config activity">
      <h3>Activity</h3>
      <p className="hint">
        Daily totals for this library, kept on this server and nowhere else.
        Nothing here is per-file or per-user — the deepest it goes is the
        library.
      </p>

      {!data.recording ? (
        <p className="hint">
          Activity totals are switched off for this library, so there is
          nothing to graph.{" "}
          {canManage
            ? "Switch Activity totals back on under Schedule above to start keeping them"
            : "An admin can switch them on under this library's schedule settings"}
          {" "}— history begins then; the days before were never stored.
        </p>
      ) : axis.length === 0 ? (
        <p className="hint">
          Nothing recorded yet. A first day appears within a few minutes of the
          server running — totals are written on the maintenance tick, so an
          idle server records one row a day and nothing more.
        </p>
      ) : (
        <>
          {controls}
          {clipped && (
            <p className="hint">
              History begins {shortDay(shaped.first)}{" "}
              {parseDay(shaped.first).getFullYear()} — {axis.length}{" "}
              {axis.length === 1 ? "day" : "days"} so far.
            </p>
          )}

          <div className="activity-tiles">
            <StatTile label="Served" value={byteLabel(shaped.totalServed)} />
            <StatTile
              label="Received"
              value={byteLabel(shaped.totalReceived)}
              note={
                shaped.totalUploads > 0
                  ? `${countLabel(shaped.totalUploads)} file${
                      shaped.totalUploads === 1 ? "" : "s"
                    } uploaded`
                  : undefined
              }
            />
            <StatTile
              label="Edits"
              value={shaped.totalWrites > 0 ? countLabel(shaped.totalWrites) : "None"}
              note={shaped.totalWrites > 0 ? "tag writes" : undefined}
            />
            <StatTile
              label="Problems"
              value={shaped.totalEvents > 0 ? countLabel(shaped.totalEvents) : "None"}
              warn={shaped.totalEvents > 0}
              note={shaped.totalEvents > 0 ? "see Diagnostics below" : undefined}
            />
            <StatTile
              label="Size"
              value={shaped.sizeNow === null ? "—" : byteLabel(shaped.sizeNow)}
              note={
                shaped.sizeNow !== null && shaped.sizeThen !== null
                  ? `${shaped.sizeNow - shaped.sizeThen >= 0 ? "+" : "−"}${byteLabel(
                      Math.abs(shaped.sizeNow - shaped.sizeThen)
                    )} over the window`
                  : undefined
              }
            />
          </div>

          <p className="hint">
            {axis.length < 2 ? (
              "One day of history so far. The graphs start at the second day."
            ) : (
              <>
                <button
                  type="button"
                  className="linklike"
                  onClick={() => setOpenCharts((v) => !v)}
                >
                  {openCharts ? "Hide graphs" : "Show graphs"}
                </button>{" "}
                ·{" "}
                <button
                  type="button"
                  className="linklike"
                  onClick={() => setOpenTable((v) => !v)}
                >
                  {openTable ? "Hide numbers" : "Show numbers"}
                </button>
              </>
            )}
          </p>

          {openCharts && axis.length >= 2 && (
            <>
              {/* A counter panel whose window total is zero is not drawn: a
                  flat line of zeros is chrome pretending to be information,
                  and the tile already says "0 B". */}
              {shaped.totalServed > 0 && (
                <Plot
                  title="Bytes served"
                  subtitle={`${byteLabel(shaped.totalServed)} over ${
                    axis.length
                  } days · busiest ${shortDay(peak.day)}, ${byteLabel(
                    peak.value ?? 0
                  )}`}
                  axis={axis}
                  series={[{ name: "Served", points: shaped.served, tone: "accent" }]}
                  bytes
                  loading={loading}
                  ariaSummary={`Bytes served per day, ${shortDay(axis[0])} to ${shortDay(
                    axis[axis.length - 1]
                  )}. ${byteLabel(shaped.totalServed)} in total.`}
                />
              )}
              {/* Its own panel rather than a second series on the one above.
                  The two-series form here is deliberately emphasis — one hue
                  plus gray, subject and aside — and served/received are
                  peers, so drawing them that way would claim a relationship
                  the chart language does not mean. Both panels share the
                  "zero over the window is not drawn" rule, so a server
                  nobody uploads to never sees this one. */}
              {shaped.totalReceived > 0 && (
                <Plot
                  title="Bytes received"
                  subtitle={`${byteLabel(shaped.totalReceived)} uploaded over ${
                    axis.length
                  } days · busiest ${shortDay(peakRecv.day)}, ${byteLabel(
                    peakRecv.value ?? 0
                  )}`}
                  axis={axis}
                  series={[{ name: "Received", points: shaped.received, tone: "accent" }]}
                  bytes
                  loading={loading}
                  ariaSummary={`Bytes received from clients per day, ${shortDay(
                    axis[0]
                  )} to ${shortDay(axis[axis.length - 1])}. ${byteLabel(
                    shaped.totalReceived
                  )} in total.`}
                />
              )}
              {lastSampled(shaped.size) >= 0 && (
                <Plot
                  title="Library size"
                  subtitle="Indexed files at each day's last sample. Trash is separate — it is never indexed."
                  axis={axis}
                  kind="line"
                  series={[
                    { name: "Indexed", points: shaped.size, tone: "accent" },
                    // Trash only earns a second line once there is some: an
                    // invisible series pinned to the axis is a legend entry
                    // doing no work. When a 200 GB delete lands, it shows.
                    ...(shaped.trash.some((p) => (p.value ?? 0) > 0)
                      ? [{ name: "Trash", points: shaped.trash, tone: "dim" as const }]
                      : []),
                  ]}
                  bytes
                  loading={loading}
                  ariaSummary={`Library size per day, ${shortDay(axis[0])} to ${shortDay(
                    axis[axis.length - 1]
                  )}. Currently ${
                    shaped.sizeNow === null ? "unknown" : byteLabel(shaped.sizeNow)
                  }.`}
                />
              )}
            </>
          )}

          {openTable && (
            <table className="activity-table">
              <thead>
                <tr>
                  <th>Day</th>
                  <th className="num">Served</th>
                  <th className="num">Received</th>
                  <th className="num">Edits</th>
                  <th className="num">Problems</th>
                  <th className="num">Files</th>
                  <th className="num">Size</th>
                  <th className="num">Trash</th>
                </tr>
              </thead>
              <tbody>
                {[...axis].reverse().map((day) => {
                  const r = shaped.byDay.get(day);
                  return (
                    <tr key={day}>
                      <td>{shortDay(day)}</td>
                      <td className="num">{r ? byteLabel(r.bytes_sent) : "0 B"}</td>
                      <td className="num">{r ? byteLabel(r.bytes_recv ?? 0) : "0 B"}</td>
                      <td className="num">{r ? countLabel(r.writes) : "0"}</td>
                      <td className="num">{r ? countLabel(r.events) : "0"}</td>
                      <td className="num dim">
                        {r ? countLabel(r.files) : "not recorded"}
                      </td>
                      <td className="num dim">
                        {r ? byteLabel(r.bytes) : "not recorded"}
                      </td>
                      <td className="num dim">
                        {r ? byteLabel(r.trash_bytes) : "not recorded"}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </>
      )}
    </div>
  );
}
