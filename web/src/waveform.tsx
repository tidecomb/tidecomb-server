// Timeline: the one waveform component (canvas + the ScrubBar under it),
// built once and dropped into both the video cutter and the subtitle editor
// (enhance-subtitles item, stage 4's own opening decision — build the
// canvas once rather than leaving the cutter's lane (finding 12) as its
// own follow-up, since both surfaces size it from their container and
// share the identical column-width rule).
//
// Canvas, not an image or SVG, for the reason map.tsx already is
// (finding 8): resize-aware, DPR-correct, and able to wear the current
// theme's colors, which a canvas can only do by reading them back with
// getComputedStyle — it cannot participate in the CSS cascade the way an
// SVG mark wearing `fill: var(--accent)` can.
//
// Loaded on request: the lane starts as a thin "Click to load audio
// waveform" strip and fetches nothing until clicked, every visit (not
// remembered). A render decodes the whole file's audio on the server and
// is only sometimes useful (finding a cue's or chapter's edge by ear), so
// it is an explicit action rather than something every editor open pays
// for. The scrub bar below it works the same either way.
//
// No spinner while data is pending or never arrives — [[no-loading-
// indicators-wait-instead]], the same posture the cutter's keyframe lane
// already takes (finding 7's own "no spinner" story): the lane just stays
// an empty track. One exception: a lane that loaded itself (autoLoad) says
// so, in words and not an animation, while it is pending and if it turns out
// unavailable. A viewer who clicked to load knows what they asked for and is
// waiting on it; one who did nothing is left wondering why the lane is empty.
//
// Zoom (TC-0136): Timeline, below, wraps
// the waveform canvas *and* the ScrubBar under it, and zooms the two
// together — a Shotcut-style slider with a magnifier button either side,
// no horizontal scrollbar. Both bars show one window of the file, which
// follows the playhead, keeping it centred until the file's start or end
// stops the scrolling; page arrows either side of the bars step it a
// screen at a time. At 1× the window is the whole file and both bars are
// exactly what they were before zoom existed. A first cut zoomed only
// the waveform and left the scrub bar whole-file as an "overview" — the
// playhead then stopped lining up between the two, and it was not
// obvious that only the audio had zoomed, which is why the two bars now
// share one window and live in one component.
import { useEffect, useRef, useState } from "react";
import { api, preciseTime, WaveformStatus } from "./api";
import { ScrubBar, ScrubBarProps, useScrubDrag } from "./player";

// WAVEFORM_BUCKETS is the peak count requested from the server — its
// maximum (internal/server/waveform.go maxWaveformBuckets), not its 2000
// default. One dense fetch, downsampled per pixel column below, rather
// than a second fetch on first zoom: each bucket count is its own cache
// entry and its own whole-file decode, and the decode is the server's
// cost — the bucket count is not (the bucketer is O(buckets) memory).
// 20000 bytes base64 is ~27 KB on the wire.
const WAVEFORM_BUCKETS = 20000;

// ZOOM_CAP bounds the magnification even when the lane is narrow enough
// that peaks-per-pixel would allow more; past this a bucket spans several
// columns and the picture is blocks, not a waveform.
const ZOOM_CAP = 32;

// FIT_MIN_PX is the least distance, in pixels, a fitted span's two edges
// are given (see the fit prop).
const FIT_MIN_PX = 160;

const zoomOutIcon = (
  <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
    <g fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round">
      <circle cx="6.5" cy="6.5" r="4.5" />
      <path d="M10 10 L14 14" />
      <path d="M4.5 6.5 H8.5" />
    </g>
  </svg>
);

const zoomInIcon = (
  <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
    <g fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round">
      <circle cx="6.5" cy="6.5" r="4.5" />
      <path d="M10 10 L14 14" />
      <path d="M4.5 6.5 H8.5" />
      <path d="M6.5 4.5 V8.5" />
    </g>
  </svg>
);

const prevIcon = (
  <svg width="12" height="16" viewBox="0 0 12 16" aria-hidden="true">
    <path d="M8.5 2.5 L3 8 L8.5 13.5" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" />
  </svg>
);

const nextIcon = (
  <svg width="12" height="16" viewBox="0 0 12 16" aria-hidden="true">
    <path d="M3.5 2.5 L9 8 L3.5 13.5" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" />
  </svg>
);

export function Timeline({
  id,
  duration,
  currentTime,
  onSeek,
  onScrubStart,
  onScrub,
  onScrubEnd,
  laneClassName,
  scrub,
  autoLoad = false,
  maxZoom,
  fit,
}: {
  id: string;
  duration: number;
  currentTime: number;
  onSeek: (t: number) => void;
  // Live-scrub hooks, identical contract to ScrubBar's own — see
  // useScrubDrag. Optional; a caller that only needs click/drag-to-seek
  // passes none of them. Handed to both bars, so dragging either scrubs
  // the same way.
  onScrubStart?: () => void;
  onScrub?: (t: number) => void;
  onScrubEnd?: () => void;
  // Composed onto the lane div alongside the base "waveform-lane" class,
  // so a caller controls the lane's height/margin purely through its own
  // CSS (the cutter's .cutter-waveform-lane, the editor's own taller
  // lane) rather than this component hardcoding either.
  laneClassName?: string;
  // Fetch the waveform on mount instead of waiting for the "Click to load"
  // strip. Off by default: a render decodes the whole file's audio, which
  // the cutter and chapter editor leave to an explicit click. The subtitle
  // editor opts in because timing a cue by ear is its job, and so does the
  // audio cutter, whose files are short enough that the render is quick.
  // A lane that loads itself labels its wait ("Loading waveform…") and its
  // failure ("Waveform unavailable"), since nothing the viewer did explains
  // an empty lane; a click-to-load lane stays unlabelled.
  autoLoad?: boolean;
  // A higher magnification ceiling than ZOOM_CAP, with the peaks-per-column
  // limit lifted: past that the waveform turns to blocks, but the bar under
  // it keeps its precision, which is what retiming an edge needs on a long
  // file. Default: the waveform-bound ZOOM_CAP, as every other caller.
  maxZoom?: number;
  // Zoom so this span fills a good part of the window, whenever `seq`
  // changes (a counter, so asking for the same span again re-fits after the
  // viewer has zoomed elsewhere). Nothing else moves the zoom.
  fit?: { start: number; end: number; seq: number };
  // What the ScrubBar beneath the lane shows besides the playhead — the
  // cutter's keyframe ticks and kept range, the subtitle editor's cue
  // handles. Passed straight through; the time, seek/scrub handlers and
  // the window are this component's to supply.
  scrub: Omit<
    ScrubBarProps,
    "duration" | "currentTime" | "onSeek" | "onScrubStart" | "onScrub" | "onScrubEnd" | "window"
  >;
}) {
  const wrapRef = useRef<HTMLDivElement>(null);
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const [size, setSize] = useState({ w: 0, h: 0 });
  const [status, setStatus] = useState<WaveformStatus>({ state: "pending" });
  // Which file the viewer asked to load, rather than a boolean, so moving
  // to another file is unloaded again without a reset effect (which would
  // run after the fetch effect had already seen the stale `true`).
  const [requestedId, setRequestedId] = useState<string | null>(null);
  const requested = autoLoad || requestedId === id;

  // Zoom is kept as log2 so the slider is linear in "doublings" and the
  // buttons step by exactly ×2 / ÷2. Not persisted: every open starts at
  // 1×, the whole-file baseline — a remembered zoom carried onto a
  // different file would hide most of its track without warning.
  const [zoomLog, setZoomLog] = useState(0);

  // Full zoom is one bucket per column: past that there is no more detail
  // in the data to show. Unknown (1×, control disabled) until the peaks
  // and the lane's width are both known.
  // While the render is still running (or never arrives) the lane is a flat
  // line, but zoom still has work to do: the scrub bar zooms with it, and
  // retiming a handle needs that window. So until the peaks land, size the
  // range from the count that was asked for; it settles to the real count
  // (which is "up to" that many) when they do.
  const bucketCount = status.state === "ready" ? status.peaks.length : requested ? WAVEFORM_BUCKETS : 0;
  const maxZoomLog =
    size.w > 0 && bucketCount > 0
      ? Math.log2(maxZoom ?? Math.min(ZOOM_CAP, Math.max(1, bucketCount / size.w)))
      : 0;
  const zl = Math.min(zoomLog, maxZoomLog);
  const zoom = 2 ** zl;
  const zoomed = zl > 0;

  // The visible window, shared by both bars. Following: centred on the
  // playhead, clamped so it never runs past the file's ends — which is
  // what stops the scrolling at a start/end barrier and lets the playhead
  // walk to the edge there. Latched while a drag is in progress on either
  // bar: if the window kept following (dragTime, or currentTime as the
  // editors' live scrub moves the video), a pointer right of centre would
  // shift the window right, re-map the pointer to a later time, shift
  // again — a runaway scroll. So from pointer-down to release the window
  // is frozen and the drag moves the playhead (or a cue edge) within it;
  // the committed seek then re-centres. The latch sits on the wrapper
  // around both bars (see the pointer handlers on .timeline-lanes) rather
  // than on each bar's own handlers, so the ScrubBar needs no knowledge
  // of it.
  const draggingRef = useRef(false);
  const viewRef = useRef({ start: 0, end: 0 });
  if (!draggingRef.current) {
    const span = duration > 0 ? duration / zoom : 0;
    const start = Math.min(Math.max(0, currentTime - span / 2), Math.max(0, duration - span));
    viewRef.current = { start, end: start + span };
  }
  const view = viewRef.current;

  // The same click/drag-to-seek gesture ScrubBar uses, reusing its exact
  // arithmetic (stage 4's own note) rather than a second copy of it —
  // timeAt is unused here (no draggable handles on this surface) and is
  // destructured out only so it doesn't leak into the DOM prop spread
  // below. `window` is what maps the lane's width onto the visible span
  // rather than the whole file.
  const { dragTime, timeAt: _timeAt, ...dragHandlers } = useScrubDrag(wrapRef, duration, {
    onSeek,
    onScrubStart,
    onScrub,
    onScrubEnd,
    window: view,
  });

  // Poll at the server's own Retry-After (1s) while a render is running
  // (finding 13's cross-reference: "the same one-second poll interval the
  // waveform's own 202 uses" — that comment was written about this
  // client before this client existed). 200 fills the lane, 202 keeps
  // polling, 404/503 degrade to "no lane" for good: unavailable for this
  // request means unavailable for the next one too, the same posture the
  // cutter's keyframe poll already takes.
  useEffect(() => {
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    setStatus({ state: "pending" });
    if (!requested) return;
    const poll = () => {
      api
        .waveform(id, WAVEFORM_BUCKETS)
        .then((s) => {
          if (cancelled) return;
          setStatus(s);
          if (s.state === "pending") timer = setTimeout(poll, 1000);
        })
        .catch(() => {
          if (!cancelled) setStatus({ state: "unavailable" });
        });
    };
    poll();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [id, requested]);

  // Track the container's own size. Not sized once: the subtitle editor's
  // draggable dividers resize this lane live, and a canvas sized at mount
  // would go blurry and stale the moment they move (stage 4's own
  // warning) — the same ResizeObserver map.tsx uses for the same reason.
  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setSize({ w: el.clientWidth, h: el.clientHeight }));
    ro.observe(el);
    setSize({ w: el.clientWidth, h: el.clientHeight });
    return () => ro.disconnect();
    // The lane (and so wrapRef) only exists once the waveform is requested.
  }, [requested]);

  // Draw: background track, the peak envelope mirrored top/bottom around
  // the vertical center (the conventional waveform look), and the playhead
  // itself. Every bar is drawn in the accent colour, before and after the
  // playhead alike: an earlier cut dimmed what had not played yet, which
  // read as a progress meter (or a recording) and made exactly the part
  // being searched hard to see — this lane's job is finding peaks and
  // quiet gaps to seek to, and the scrub bar below already shows progress.
  // The playhead line is drawn in the text colour so it stands out on
  // accent bars in either theme. Everything is positioned
  // through the visible window, so at 1× it is the whole file and zoomed
  // it is the slice around the playhead.
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas || size.w === 0 || size.h === 0) return;
    const dpr = window.devicePixelRatio || 1;
    canvas.width = size.w * dpr;
    canvas.height = size.h * dpr;
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);

    const style = getComputedStyle(canvas);
    const bg = style.getPropertyValue("--bg-hover") || "#232730";
    const unplayed = style.getPropertyValue("--border") || "#2c313c";
    const accent = style.getPropertyValue("--accent") || "#4f9cf9";
    const playhead = style.getPropertyValue("--text") || "#e6e6e6";

    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, size.w, size.h);

    const mid = size.h / 2;
    const span = view.end - view.start;
    const shown = dragTime ?? currentTime;
    const playedX =
      span > 0 ? Math.min(size.w, Math.max(0, ((Math.min(shown, duration) - view.start) / span) * size.w)) : 0;

    if (status.state === "ready" && status.peaks.length > 0 && span > 0) {
      // One bar per CSS-pixel column, its height the loudest bucket that
      // falls in that column: at 1× many buckets per column, at full zoom
      // one. O(buckets) per draw either way.
      const peaks = status.peaks;
      const n = peaks.length;
      const w = Math.floor(size.w);
      for (let x = 0; x < w; x++) {
        const t0 = view.start + (x / w) * span;
        const t1 = view.start + ((x + 1) / w) * span;
        const b0 = Math.min(n - 1, Math.max(0, Math.floor((t0 / duration) * n)));
        const b1 = Math.min(n, Math.max(b0 + 1, Math.ceil((t1 / duration) * n)));
        let peak = 0;
        for (let b = b0; b < b1; b++) if (peaks[b] > peak) peak = peaks[b];
        const h = Math.max(1, (peak / 255) * mid);
        ctx.fillStyle = accent;
        ctx.fillRect(x, mid - h, 1, h * 2);
      }
    } else {
      // No data yet, or none ever arrived: a flat center line, not a
      // spinner and not an error — an empty lane is the honest picture.
      ctx.fillStyle = unplayed;
      ctx.fillRect(0, mid - 0.5, size.w, 1);
    }

    ctx.fillStyle = playhead;
    ctx.fillRect(Math.min(size.w - 2, Math.max(0, playedX - 1)), 0, 2, size.h);
  });

  // Fit: the span takes a third of the lane, and never fewer than
  // FIT_MIN_PX pixels, so its two edges are far enough apart to see and
  // grab, and both stay in view as the playhead (the window's centre)
  // crosses it. A lane too narrow for a third gets the pixel floor; the
  // zoom ceiling still wins for a cue too short to reach it.
  const fitSeq = fit?.seq;
  useEffect(() => {
    if (!fit || duration <= 0 || size.w <= 0 || maxZoomLog <= 0) return;
    const spanPx = Math.min(size.w, Math.max(FIT_MIN_PX, size.w / 3));
    const windowSpan = Math.max(0.5, fit.end - fit.start) * (size.w / spanPx);
    const want = duration / windowSpan;
    setZoomLog(Math.min(maxZoomLog, Math.max(0, Math.log2(want))));
    // Only a new request re-fits, not every render or a later resize.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [fitSeq]);

  const zoomTo = (v: number) => setZoomLog(Math.min(maxZoomLog, Math.max(0, v)));

  // Paging seeks the playhead by one window's width. The window is
  // always centred on the playhead, so that advances the content by
  // exactly one screen per click, paused or playing — one rule for where
  // the view is, and a deterministic coarse step rather than the
  // hold-at-the-edge auto-scroll other editors use, whose rate is the
  // thing that makes precise navigation hard. Zooming out is how you
  // "return to normal".
  const span = view.end - view.start;
  const pagePrev = () => onSeek(Math.max(0, currentTime - span));
  const pageNext = () => onSeek(Math.min(duration, currentTime + span));

  const scrubHandlers = { onSeek, onScrubStart, onScrub, onScrubEnd };

  return (
    <div className={"timeline" + (zoomed ? " zoomed" : "")}>
      {/* Zoom needs peaks to zoom into, so the row waits for the load. */}
      {requested && (
        <div className="waveform-zoom">
          {/* The window's edges, so the scale is legible when the lane no
              longer starts at 0:00 — hidden rather than absent at 1× so
              zooming doesn't reflow the lane. Millisecond precision, the
              editors' own readout (preciseTime), because at full zoom a
              column is well under a second. */}
          <span className={"waveform-zoom-edge" + (zoomed ? "" : " is-hidden")}>{preciseTime(view.start)}</span>
          <button
            type="button"
            className="waveform-zoom-btn"
            title="Zoom out"
            aria-label="Zoom out"
            disabled={zl <= 0}
            onClick={() => zoomTo(zl - 1)}
          >
            {zoomOutIcon}
          </button>
          <input
            type="range"
            className="waveform-zoom-slider"
            aria-label="Timeline zoom"
            title={`Timeline zoom (${zoom.toFixed(zoom < 10 ? 1 : 0)}×)`}
            min={0}
            max={maxZoomLog}
            step={0.05}
            value={zl}
            disabled={maxZoomLog <= 0}
            onChange={(e) => zoomTo(Number(e.target.value))}
          />
          <button
            type="button"
            className="waveform-zoom-btn"
            title="Zoom in"
            aria-label="Zoom in"
            disabled={zl >= maxZoomLog}
            onClick={() => zoomTo(zl + 1)}
          >
            {zoomInIcon}
          </button>
          <span className={"waveform-zoom-edge" + (zoomed ? "" : " is-hidden")}>{preciseTime(view.end)}</span>
        </div>
      )}
      {/* The page arrows exist only while zoomed: at 1× the bars stay
          exactly as wide as the video above them, lined up with it, and
          there is nothing to page. Tall and narrow, spanning both bars. */}
      {zoomed && (
        <button
          type="button"
          className="timeline-page"
          title="Previous screen — one window's width earlier"
          aria-label="Previous screen"
          disabled={currentTime <= 0}
          onClick={pagePrev}
        >
          {prevIcon}
        </button>
      )}
      {/* The latch (see draggingRef above). Capture phase on the way
          down, so a cue handle's own stopPropagation still counts; bubble
          phase on the way up, so it runs after the bar's handler has
          committed its seek. Pointer capture on the bars keeps the up
          event routed through here even when released outside them. The
          duration guard mirrors the hook's own: it ignores a press with
          no duration, so latching there would freeze the window until
          the next click. */}
      <div
        className="timeline-lanes"
        onPointerDownCapture={() => {
          if (duration > 0) draggingRef.current = true;
        }}
        onPointerUp={() => {
          draggingRef.current = false;
        }}
        onPointerCancel={() => {
          draggingRef.current = false;
        }}
      >
        {requested ? (
          <div
            ref={wrapRef}
            className={"waveform-lane" + (laneClassName ? " " + laneClassName : "")}
            title="Click or drag to seek"
            {...dragHandlers}
          >
            <canvas ref={canvasRef} />
            {autoLoad && status.state !== "ready" && (
              <span className="waveform-status" role="status">
                {status.state === "pending" ? "Loading waveform…" : "Waveform unavailable"}
              </span>
            )}
          </div>
        ) : (
          // A plain button, not the lane: a click here loads, never seeks.
          <button type="button" className="waveform-load" onClick={() => setRequestedId(id)}>
            Click to load audio waveform
          </button>
        )}
        <ScrubBar {...scrub} {...scrubHandlers} duration={duration} currentTime={currentTime} window={view} />
      </div>
      {zoomed && (
        <button
          type="button"
          className="timeline-page"
          title="Next screen — one window's width later"
          aria-label="Next screen"
          disabled={duration <= 0 || currentTime >= duration}
          onClick={pageNext}
        >
          {nextIcon}
        </button>
      )}
    </div>
  );
}
