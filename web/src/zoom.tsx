import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";

// zoom.tsx is the zoom/pan machinery shared by the photo viewer (PhotoView)
// and the video player (Player): the pure geometry, the gesture hook, the
// ＋/−/Fit column and the navigator minimap. One copy, because the two
// surfaces are meant to feel identical and a fork would drift — every bug
// fixed here so far (a swallowed ＋ click, a minimap that dragged backwards)
// was a pointer-routing subtlety that would have to be found twice.
//
// The model: a fixed box (the viewport) and a picture of natural size `nat`
// drawn at `scale` with its top-left at (tx, ty) in box coordinates. The
// caller owns what the picture *is* — two <img> layers for a photo, the
// <video> element itself for a video — and applies the transform.

export type Geom = { scale: number; tx: number; ty: number };
export type Size = { w: number; h: number };

export const ZERO: Size = { w: 0, h: 0 };

// --- pure geometry -------------------------------------------------------
// Kept at module scope and free of React so they are the pieces a frontend
// test runner could cover the day one exists.

/** fitScale is the scale at which the picture exactly fits inside the box. */
export function fitScale(box: Size, nat: Size): number {
  if (!box.w || !box.h || !nat.w || !nat.h) return 1;
  return Math.min(box.w / nat.w, box.h / nat.h);
}

/**
 * clampGeom keeps the picture sensible: scale inside [min,max], and the picture
 * either centred (when it is smaller than the box) or pinned so no empty gap
 * can appear at an edge. Applying it after every mutation is what lets zoom
 * and pan stay ignorant of each other.
 */
export function clampGeom(g: Geom, box: Size, nat: Size, min: number, max: number): Geom {
  const scale = Math.min(max, Math.max(min, g.scale));
  const w = nat.w * scale;
  const h = nat.h * scale;
  const tx = w <= box.w ? (box.w - w) / 2 : Math.min(0, Math.max(box.w - w, g.tx));
  const ty = h <= box.h ? (box.h - h) / 2 : Math.min(0, Math.max(box.h - h, g.ty));
  return { scale, tx, ty };
}

/**
 * zoomAt scales to `scale` while keeping the picture point currently under
 * (cx, cy) — box coordinates — in the same place on screen. This is what
 * makes wheel zoom track the cursor instead of the centre.
 */
export function zoomAt(g: Geom, scale: number, cx: number, cy: number): Geom {
  const px = (cx - g.tx) / g.scale;
  const py = (cy - g.ty) / g.scale;
  return { scale, tx: cx - px * scale, ty: cy - py * scale };
}

/** A press that travels further than this (px) is a pan, not a click. */
const DRAG_SLOP_PX = 4;

/** One ＋/− step. */
export const ZOOM_STEP = 1.4;

// --- the hook ------------------------------------------------------------

/**
 * useZoomPan owns the geometry for one viewport. `id` names what is being
 * shown: the state is tagged with it, so a new id starts at fit without the
 * owner remounting (PhotoView is deliberately unkeyed — see its header).
 * `nat` may be a function of the measured box, for a picture whose size
 * depends on it (a letterboxed video's picture rect). `ceiling` turns the
 * current fit scale and picture size into the maximum scale. `wheelAtFit`
 * says whether a plain wheel zooms before anything is zoomed; a trackpad
 * pinch (a wheel event with ctrlKey) always does.
 */
export function useZoomPan({
  id,
  boxRef,
  nat: natIn,
  ceiling,
  wheelAtFit,
}: {
  id: string;
  boxRef: React.RefObject<HTMLDivElement | null>;
  nat: Size | ((box: Size) => Size);
  ceiling: (fit: number, nat: Size) => number;
  wheelAtFit: boolean;
}) {
  const [box, setBox] = useState<Size>(ZERO);
  const [geomState, setGeomState] = useState<{ id: string; g: Geom } | null>(null);

  const nat = typeof natIn === "function" ? natIn(box) : natIn;
  const geom = geomState?.id === id ? geomState.g : null;
  const fit = useMemo(() => fitScale(box, nat), [box, nat]);
  const maxScale = ceiling(fit, nat);
  const zoomed = !!geom && geom.scale > fit * 1.02;
  const atMax = !!geom && geom.scale >= maxScale * 0.999;

  // The live mirror lets the handlers and the non-passive wheel listener stay
  // stable across renders while still reading current values — the same
  // pattern queue.ts and player.tsx use.
  const live = useRef({ box, nat, fit, maxScale, geom, zoomed });
  live.current = { box, nat, fit, maxScale, geom, zoomed };

  const setGeom = useCallback(
    (next: (g: Geom) => Geom) => {
      const { box: b, nat: n, fit: f, maxScale: mx, geom: g } = live.current;
      if (!g || !n.w || !b.w) return;
      setGeomState({ id, g: clampGeom(next(g), b, n, f, mx) });
    },
    [id]
  );

  // The box changes on window resize and, more importantly, on entering or
  // leaving fullscreen.
  useEffect(() => {
    const el = boxRef.current;
    if (!el) return;
    const read = () => setBox({ w: el.clientWidth, h: el.clientHeight });
    read();
    const obs = new ResizeObserver(read);
    obs.observe(el);
    return () => obs.disconnect();
  }, [boxRef]);

  // Establish the geometry once both sizes are known, and follow the box
  // afterwards: a viewer sitting at fit stays at fit through a fullscreen
  // toggle, while a zoomed one keeps its magnification and is re-clamped.
  const prevFit = useRef(0);
  useEffect(() => {
    if (!nat.w || !box.w) return;
    const wasAtFit = Math.abs((geom?.scale ?? 0) - prevFit.current) < 1e-6;
    prevFit.current = fit;
    setGeomState({
      id,
      g:
        !geom || wasAtFit
          ? clampGeom({ scale: fit, tx: 0, ty: 0 }, box, nat, fit, maxScale)
          : clampGeom(geom, box, nat, fit, maxScale),
    });
    // geom is deliberately not a dependency: this reacts to the *inputs*
    // changing, and including the value it writes would loop.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, nat.w, nat.h, box.w, box.h, fit, maxScale]);

  const zoomAbout = useCallback(
    (factor: number, cx: number, cy: number) => {
      setGeom((g) => zoomAt(g, g.scale * factor, cx, cy));
    },
    [setGeom]
  );
  const zoomBy = useCallback(
    (factor: number) => {
      const { box: b } = live.current;
      zoomAbout(factor, b.w / 2, b.h / 2);
    },
    [zoomAbout]
  );
  /** Pan by a fraction of the box, positive = show content further right/down. */
  const panBy = useCallback(
    (dxFrac: number, dyFrac: number) => {
      const { box: b } = live.current;
      setGeom((g) => ({ ...g, tx: g.tx - b.w * dxFrac, ty: g.ty - b.h * dyFrac }));
    },
    [setGeom]
  );
  const reset = useCallback(() => {
    setGeom((g) => ({ ...g, scale: live.current.fit }));
  }, [setGeom]);
  /** Centre the box on a point given as fractions of the picture. */
  const centreOn = useCallback(
    (fx: number, fy: number) => {
      setGeom((g) => ({
        ...g,
        tx: live.current.box.w / 2 - fx * live.current.nat.w * g.scale,
        ty: live.current.box.h / 2 - fy * live.current.nat.h * g.scale,
      }));
    },
    [setGeom]
  );

  // Wheel is bound by hand because React registers its root wheel listener as
  // passive, which makes preventDefault() a silent no-op and lets the page
  // scroll out from under the gesture.
  useEffect(() => {
    const el = boxRef.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => {
      if (!live.current.nat.w) return;
      if (!e.ctrlKey && !wheelAtFit && !live.current.zoomed) return;
      e.preventDefault();
      const r = el.getBoundingClientRect();
      // A trackpad pinch arrives as a wheel event with ctrlKey set, and wants
      // a much larger response per unit of delta than a scroll wheel.
      const factor = Math.exp(-e.deltaY * (e.ctrlKey ? 0.01 : 0.002));
      zoomAbout(factor, e.clientX - r.left, e.clientY - r.top);
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, [boxRef, zoomAbout, wheelAtFit]);

  // Active pointers, so one finger pans and two pinch.
  const pointers = useRef(new Map<number, { x: number; y: number }>());
  const pinch = useRef<{ dist: number; cx: number; cy: number } | null>(null);
  // Distance the current press has travelled, so an owner that also treats
  // a click on the picture as an action (the video's play/pause) can tell
  // a click from the end of a pan.
  const travel = useRef(0);

  const pinchState = () => {
    const [a, b] = [...pointers.current.values()];
    if (!a || !b) return null;
    return {
      dist: Math.hypot(a.x - b.x, a.y - b.y),
      cx: (a.x + b.x) / 2,
      cy: (a.y + b.y) / 2,
    };
  };

  const onPointerDown = (e: React.PointerEvent) => {
    if (!live.current.nat.w) return;
    // The controls overlaid on the picture (zoom column, Inspect, minimap)
    // are children of the viewport, so their presses bubble here. Once
    // zoomed, capturing the pointer for a pan retargets the release to the
    // viewport and the button's click never fires — which is why ＋ worked
    // exactly once: the first press came while still at fit.
    if ((e.target as Element).closest("button, .photo-minimap")) return;
    travel.current = 0;
    pointers.current.set(e.pointerId, localPoint(e));
    if (pointers.current.size === 2) pinch.current = pinchState();
    else if (pointers.current.size === 1 && live.current.zoomed) {
      e.currentTarget.setPointerCapture(e.pointerId);
    }
  };

  const onPointerMove = (e: React.PointerEvent) => {
    const prev = pointers.current.get(e.pointerId);
    if (!prev) return;
    const now = localPoint(e);
    pointers.current.set(e.pointerId, now);
    travel.current += Math.hypot(now.x - prev.x, now.y - prev.y);

    if (pointers.current.size >= 2) {
      const next = pinchState();
      const was = pinch.current;
      if (next && was && was.dist > 0) {
        // Scale about the midpoint, and follow the midpoint's own drift so
        // pinching and dragging are one gesture rather than two modes.
        setGeom((g) => {
          const scaled = zoomAt(g, g.scale * (next.dist / was.dist), was.cx, was.cy);
          return { ...scaled, tx: scaled.tx + (next.cx - was.cx), ty: scaled.ty + (next.cy - was.cy) };
        });
        pinch.current = next;
      }
      return;
    }
    if (!live.current.zoomed) return;
    const dx = now.x - prev.x;
    const dy = now.y - prev.y;
    setGeom((g) => ({ ...g, tx: g.tx + dx, ty: g.ty + dy }));
  };

  const endPointer = (e: React.PointerEvent) => {
    pointers.current.delete(e.pointerId);
    pinch.current = pointers.current.size === 2 ? pinchState() : null;
    if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId);
    }
  };

  /** True when the press that just ended moved far enough to be a pan. */
  const wasDrag = () => travel.current > DRAG_SLOP_PX;

  return {
    box,
    fit,
    maxScale,
    geom,
    zoomed,
    atMax,
    live,
    setGeom,
    zoomAbout,
    zoomBy,
    panBy,
    reset,
    centreOn,
    wasDrag,
    handlers: {
      onPointerDown,
      onPointerMove,
      onPointerUp: endPointer,
      onPointerCancel: endPointer,
    },
  };
}

/** localPoint is a pointer or mouse event's position in its currentTarget's box. */
export function localPoint(e: { clientX: number; clientY: number; currentTarget: Element }) {
  const r = e.currentTarget.getBoundingClientRect();
  return { x: e.clientX - r.left, y: e.clientY - r.top };
}

// --- controls ------------------------------------------------------------

/**
 * ZoomControls is the bottom-left Fit/＋/− column. Fit goes first: the column
 * is bottom-anchored, so a button that appears only once zoomed grows it
 * upward and leaves ＋/− where they were — below them, it pushed ＋ out from
 * under a second click. Its icon is a reset arrow, not ⤢, which is the
 * fullscreen glyph and was indistinguishable from it. All three are drawn,
 * not typed: the full-width ＋ sat off-centre in most fonts, and one stroke
 * set keeps them matched. ＋ greys out at the ceiling and − at fit, so a
 * click that cannot do anything says so.
 */
export function ZoomControls({
  zoomed,
  atMax,
  onFit,
  onZoom,
}: {
  zoomed: boolean;
  atMax: boolean;
  onFit: () => void;
  onZoom: (factor: number) => void;
}) {
  return (
    <div className="photo-zoom">
      {zoomed && (
        <button className="photo-fit" onClick={onFit} title="Fit (0)" aria-label="Fit">
          <ZoomIcon d="M3 6h7.25a3.5 3.5 0 0 1 0 7H6.5M6.5 2.5 3 6l3.5 3.5" />
        </button>
      )}
      <button
        onClick={() => onZoom(ZOOM_STEP)}
        disabled={atMax}
        title={atMax ? "Maximum zoom" : "Zoom in (+)"}
        aria-label="Zoom in"
      >
        <ZoomIcon d="M8 3v10M3 8h10" />
      </button>
      <button
        onClick={() => onZoom(1 / ZOOM_STEP)}
        disabled={!zoomed}
        title="Zoom out (−)"
        aria-label="Zoom out"
      >
        <ZoomIcon d="M3 8h10" />
      </button>
    </div>
  );
}

/** ZoomIcon draws one of the zoom column's 16px stroke icons. */
function ZoomIcon({ d }: { d: string }) {
  return (
    <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
      <path
        d={d}
        fill="none"
        stroke="currentColor"
        strokeWidth="1.75"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** The minimap's long edge, px. */
export const MINIMAP_LONG = 160;

/** minimapSize is the minimap's box for a picture of aspect `nat`. */
export function minimapSize(nat: Size) {
  return nat.w >= nat.h
    ? { width: MINIMAP_LONG, height: Math.round((MINIMAP_LONG * nat.h) / nat.w) }
    : { width: Math.round((MINIMAP_LONG * nat.w) / nat.h), height: MINIMAP_LONG };
}

// Minimap shows where the viewport sits in the whole picture, and recentres
// on click or drag. The picture itself is the caller's child: the photo's
// warmed 160px thumbnail, or a canvas the player paints the current frame
// into. Unlike ScrubBar — whose shape this borrows — it commits continuously
// rather than on release: a seek arms a stall check and moves the playhead,
// while a pan is one transform update and costs nothing.
export function Minimap({
  geom,
  box,
  nat,
  onCentre,
  children,
}: {
  geom: Geom;
  box: Size;
  nat: Size;
  onCentre: (fx: number, fy: number) => void;
  children: ReactNode;
}) {
  const w = nat.w * geom.scale;
  const h = nat.h * geom.scale;
  const clamp01 = (n: number) => Math.min(1, Math.max(0, n));
  const fx = clamp01(-geom.tx / w);
  const fy = clamp01(-geom.ty / h);
  const fw = clamp01(box.w / w);
  const fh = clamp01(box.h / h);

  const track = (e: React.PointerEvent) => {
    const r = e.currentTarget.getBoundingClientRect();
    onCentre(clamp01((e.clientX - r.left) / r.width), clamp01((e.clientY - r.top) / r.height));
  };

  // Every handler stops propagation: the minimap sits inside the viewport,
  // whose own pointerdown re-captured the pointer for a pan — so a drag here
  // moved the picture with the pointer, the opposite of moving the frame
  // over it. A double-click (photo: zoom to fit) or a click (video: play)
  // would likewise have reached the viewport.
  return (
    <div
      className="photo-minimap"
      style={minimapSize(nat)}
      onPointerDown={(e) => {
        e.stopPropagation();
        e.preventDefault();
        e.currentTarget.setPointerCapture(e.pointerId);
        track(e);
      }}
      onPointerMove={(e) => {
        e.stopPropagation();
        if (e.currentTarget.hasPointerCapture?.(e.pointerId)) track(e);
      }}
      onPointerUp={(e) => {
        e.stopPropagation();
        e.currentTarget.releasePointerCapture(e.pointerId);
      }}
      onPointerCancel={(e) => e.stopPropagation()}
      onClick={(e) => e.stopPropagation()}
      onDoubleClick={(e) => e.stopPropagation()}
    >
      {children}
      <div
        className="photo-minimap-rect"
        style={{
          left: `${fx * 100}%`,
          top: `${fy * 100}%`,
          width: `${fw * 100}%`,
          height: `${fh * 100}%`,
        }}
      />
    </div>
  );
}
