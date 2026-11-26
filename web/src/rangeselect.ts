// Range selection for the browse view: sweep the cursor down the select
// gutter to take a run of files, or click one and shift-click another to
// fill everything between. Both gestures share one anchor, and both are
// expressed as the same pure operation over the loaded order — replace the
// selection with a snapshot taken when the gesture began, then set the
// range on top of it. Recomputing from the snapshot on every move is what
// makes dragging *back* revert the rows you left; an incremental toggle
// per row would leave them stuck on.
import { useEffect, useRef, useState } from "react";
import type React from "react";
import type { TableSelection } from "./components";

// applyRange returns `base` with every id between fromId and toId in
// `order` (inclusive, in either direction) set to `on`. An id missing from
// `order` — a stale anchor left over from a previous query — yields a copy
// of `base` unchanged. Never mutates `base`.
export function applyRange(
  base: ReadonlySet<string>,
  order: readonly string[],
  fromId: string,
  toId: string,
  on: boolean,
): Set<string> {
  const ids = new Set(base);
  const a = order.indexOf(fromId);
  const b = order.indexOf(toId);
  if (a < 0 || b < 0) return ids;
  const lo = Math.min(a, b);
  const hi = Math.max(a, b);
  for (let i = lo; i <= hi; i++) {
    if (on) ids.add(order[i]);
    else ids.delete(order[i]);
  }
  return ids;
}

// The row/tile attribute the drag hit-tests against.
export const SEL_ID_ATTR = "data-sel-id";

// How close to the scroll container's edge the pointer must get before a
// drag starts scrolling, and how fast it then goes.
const EDGE_PX = 48;
const EDGE_SPEED = 12; // px per animation frame at the very edge

// scrollParent walks up for the nearest ancestor that actually scrolls
// vertically. In practice that is the browse view's `.content`, but
// finding it by behaviour rather than class keeps this independent of the
// app shell's markup.
function scrollParent(el: HTMLElement | null): HTMLElement | null {
  for (let n = el?.parentElement ?? null; n; n = n.parentElement) {
    const oy = getComputedStyle(n).overflowY;
    if ((oy === "auto" || oy === "scroll") && n.scrollHeight > n.clientHeight) return n;
  }
  return null;
}

// An anchor is a row plus the selection as it stood *after* that row was
// set — the state a following shift-click builds its range on top of.
// Keeping the base (rather than re-reading the live selection) is what
// lets a second, shorter shift-click shrink the range instead of leaving
// the first one's rows stranded.
interface Anchor {
  id: string;
  on: boolean;
  base: Set<string>;
}

interface Drag {
  anchor: string;
  on: boolean;
  base: Set<string>;
  last: string; // row the range currently ends on, to skip redundant work
  scroller: HTMLElement | null;
  y: number; // latest pointer clientY, read by the auto-scroll frame
  raf: number;
}

export interface RangeSelect {
  // True while a sweep is in flight — the views turn this into a class so
  // the grid's hover-only checkboxes stay visible under the cursor.
  dragging: boolean;
  // Props for one row's select gutter (the table's `td.sel`, a tile's
  // `.tile-select`). The gutter is the only place a drag may begin, so a
  // press anywhere else on the row still opens the file.
  gutterProps(id: string): {
    onPointerDown: (e: React.PointerEvent<HTMLElement>) => void;
    onPointerMove: (e: React.PointerEvent<HTMLElement>) => void;
    onPointerUp: (e: React.PointerEvent<HTMLElement>) => void;
    onPointerCancel: (e: React.PointerEvent<HTMLElement>) => void;
  };
  // The checkbox's own onChange. It exists for the keyboard: Space on a
  // focused checkbox toggles the row and anchors a shift-click that
  // follows. A pointer-driven change is ignored here because the gutter's
  // pointerdown already handled it.
  onCheckboxChange(id: string): void;
}

export function useRangeSelect(
  files: readonly { id: string }[],
  selection: TableSelection | undefined,
): RangeSelect {
  const anchorRef = useRef<Anchor | null>(null);
  const dragRef = useRef<Drag | null>(null);
  // Latest pointer X, so an auto-scroll frame can re-hit-test without a
  // pointer event of its own.
  const lastX = useRef(0);
  // The row a pointer gesture has just applied, so the click the browser
  // synthesizes afterwards cannot apply it a second time. This used to
  // read `detail` off the change event — 0 meaning keyboard — but that is
  // not a cross-engine fact: a label-forwarded click (the poster grid
  // wraps its checkbox in one) carries detail 1 in Chromium and Firefox
  // and *0* in WebKit, which is exactly the value keyboard activation
  // uses. Safari's grid therefore toggled every tile straight back off,
  // and nothing in the grid could be selected by clicking. Recording the
  // gesture instead asks no question the engines disagree about.
  const handled = useRef<{ id: string; at: number } | null>(null);
  const [dragging, setDragging] = useState(false);

  // Everything currently selected among the loaded rows. Works in "all"
  // mode too, where it collapses to the loaded page — the same demotion
  // setRange performs.
  const snapshot = (sel: TableSelection) =>
    new Set(files.filter((f) => sel.isSelected(f.id)).map((f) => f.id));

  // Record `id` as the anchor, given the selection before it was set.
  const setAnchor = (base: Set<string>, id: string, on: boolean) => {
    const after = new Set(base);
    if (on) after.add(id);
    else after.delete(id);
    anchorRef.current = { id, on, base: after };
  };

  const stop = () => {
    const d = dragRef.current;
    if (d) cancelAnimationFrame(d.raf);
    dragRef.current = null;
    setDragging(false);
  };

  // One animation frame of edge scrolling. Re-arms itself for as long as
  // the drag lives, so it keeps scrolling while the pointer is held still
  // near the edge.
  const step = () => {
    const d = dragRef.current;
    if (!d) return;
    const s = d.scroller;
    if (s) {
      const r = s.getBoundingClientRect();
      // The browse header (crumbs + search row) is pinned over the top of
      // the scroller and rows scroll *under* it, so the visible top of the
      // list is below r.top by its height. Measured from r.top, a sweep up
      // would have to travel deep into the header before scrolling began.
      // Unset (0) wherever no browse header is mounted.
      const pinned =
        parseFloat(
          getComputedStyle(document.documentElement).getPropertyValue("--browse-bar-h"),
        ) || 0;
      const above = d.y - (r.top + pinned);
      const below = r.bottom - d.y;
      let dy = 0;
      if (above < EDGE_PX) dy = -EDGE_SPEED * (1 - Math.max(above, 0) / EDGE_PX);
      else if (below < EDGE_PX) dy = EDGE_SPEED * (1 - Math.max(below, 0) / EDGE_PX);
      if (dy) {
        s.scrollTop += dy;
        extendTo(d.y);
      }
    }
    d.raf = requestAnimationFrame(step);
  };

  // Extend the in-flight range to whatever row sits under clientY. The hit
  // test is geometric (elementFromPoint), not event-routed, because the
  // pointer is captured by the gutter for the whole drag — and because it
  // is the only thing that works the same under touch.
  const extendTo = (y: number, x?: number) => {
    const d = dragRef.current;
    if (!d || !selection) return;
    const px = x ?? lastX.current;
    lastX.current = px;
    const hit = document
      .elementFromPoint(px, y)
      ?.closest(`[${SEL_ID_ATTR}]`) as HTMLElement | null;
    const id = hit?.getAttribute(SEL_ID_ATTR);
    if (!id || id === d.last) return;
    d.last = id;
    selection.setRange(d.base, d.anchor, id, d.on);
  };

  // Pointer capture guarantees a pointerup on the gutter — unless the
  // gutter unmounts first (a view switch, a new query mid-sweep), which
  // would leave the frame loop re-arming itself forever.
  useEffect(() => () => {
    const d = dragRef.current;
    if (d) cancelAnimationFrame(d.raf);
    dragRef.current = null;
  }, []);

  const onPointerDown = (id: string) => (e: React.PointerEvent<HTMLElement>) => {
    if (!selection || e.button !== 0) return;
    // Suppresses the text-selection drag and the focus steal, and keeps
    // the native checkbox from flipping out of step with the range mid
    // sweep. It does *not* reliably cancel the click that follows — see
    // onCheckboxChange, which is where the double-toggle is actually
    // ruled out.
    e.preventDefault();
    // Claimed before either branch: a shift-click synthesizes a click on
    // the checkbox just as a plain one does, so both must be able to
    // disown it.
    handled.current = { id, at: Date.now() };
    const base = snapshot(selection);

    const prev = anchorRef.current;
    if (e.shiftKey && prev && prev.id !== id) {
      // Extend from the anchor in the direction the anchor itself went, so
      // clicking a row then shift-clicking below selects the run, and
      // unchecking a row then shift-clicking clears it.
      selection.setRange(prev.base, prev.id, id, prev.on);
      return;
    }

    const on = !selection.isSelected(id);
    setAnchor(base, id, on);
    selection.setRange(base, id, id, on);
    lastX.current = e.clientX;
    const d: Drag = {
      anchor: id,
      on,
      base,
      last: id,
      scroller: scrollParent(e.currentTarget),
      y: e.clientY,
      raf: 0,
    };
    dragRef.current = d;
    d.raf = requestAnimationFrame(step);
    setDragging(true);
    e.currentTarget.setPointerCapture(e.pointerId);
  };

  const onPointerMove = (e: React.PointerEvent<HTMLElement>) => {
    const d = dragRef.current;
    if (!d) return;
    d.y = e.clientY;
    extendTo(e.clientY, e.clientX);
  };

  const onPointerUp = (e: React.PointerEvent<HTMLElement>) => {
    if (!dragRef.current) return;
    e.currentTarget.releasePointerCapture?.(e.pointerId);
    stop(); // the anchor survives, for a shift-click that follows
  };

  return {
    dragging,
    onCheckboxChange: (id) => {
      if (!selection) return;
      // Whether preventDefault on pointerdown also suppresses the click it
      // would have produced is browser-dependent, so the gesture is
      // remembered rather than inferred from the event. A change this row's
      // own pointerdown just caused was already applied there, and applying
      // it again would toggle the row back. The window bounds a claim left
      // stale by a sweep that ended over some other row and so produced no
      // click here at all.
      const h = handled.current;
      handled.current = null;
      if (h && h.id === id && Date.now() - h.at < 1000) return;
      const base = snapshot(selection);
      const on = !selection.isSelected(id);
      setAnchor(base, id, on);
      selection.setRange(base, id, id, on);
    },
    gutterProps: (id) => ({
      onPointerDown: onPointerDown(id),
      onPointerMove,
      onPointerUp,
      onPointerCancel: onPointerUp,
    }),
  };
}
