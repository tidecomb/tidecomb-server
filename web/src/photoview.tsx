import {
  forwardRef,
  useCallback,
  useEffect,
  useImperativeHandle,
  useMemo,
  useRef,
  useState,
} from "react";
import { api, inspectGain, viewTier, type MediaFile } from "./api";
import { useBusyRetry } from "./busyretry";

// PhotoView is the photo half of the media view: a zoom/pan viewport, a
// navigator minimap, and the Inspect action that trades bytes for pixels.
//
// It is rendered UNKEYED, inside .media-frame and outside anything keyed by
// file.id. That is not a style preference: .media-frame is the fullscreen
// target, and the browser exits fullscreen the moment its element leaves the
// document, so a key here would drop fullscreen on every queue step — the
// exact bug that made auto-advance fall out of fullscreen before
// 2026-08-09. Per-file state is therefore reset by tagging it with the id it
// belongs to, never by remounting. Tagging rather than an effect also
// survives a cached image whose onLoad fires before the reset effect runs.

export interface PhotoViewHandle {
  /** Zoom about the viewport centre. */
  zoomBy(factor: number): void;
  /** Pan by a fraction of the viewport, positive = show content further right/down. */
  panBy(dxFrac: number, dyFrac: number): void;
  /** Back to fit. */
  reset(): void;
}

type Geom = { scale: number; tx: number; ty: number };
type Size = { w: number; h: number };

const ZERO: Size = { w: 0, h: 0 };

// --- pure geometry -------------------------------------------------------
// Kept at module scope and free of React so they are the two pieces a
// frontend test runner could cover the day one exists.

/** fitScale is the scale at which the image exactly fits inside the box. */
export function fitScale(box: Size, nat: Size): number {
  if (!box.w || !box.h || !nat.w || !nat.h) return 1;
  return Math.min(box.w / nat.w, box.h / nat.h);
}

/**
 * clampGeom keeps the picture sensible: scale inside [min,max], and the image
 * either centred (when it is smaller than the box) or pinned so no empty gap
 * can appear at an edge. Applying it after every mutation is what lets zoom
 * and pan stay ignorant of each other.
 */
export function clampGeom(
  g: Geom,
  box: Size,
  nat: Size,
  min: number,
  max: number
): Geom {
  const scale = Math.min(max, Math.max(min, g.scale));
  const w = nat.w * scale;
  const h = nat.h * scale;
  const tx = w <= box.w ? (box.w - w) / 2 : Math.min(0, Math.max(box.w - w, g.tx));
  const ty = h <= box.h ? (box.h - h) / 2 : Math.min(0, Math.max(box.h - h, g.ty));
  return { scale, tx, ty };
}

/**
 * zoomAt scales to `scale` while keeping the image point currently under
 * (cx, cy) — viewport coordinates — in the same place on screen. This is what
 * makes wheel zoom track the cursor instead of the centre.
 */
export function zoomAt(g: Geom, scale: number, cx: number, cy: number): Geom {
  const px = (cx - g.tx) / g.scale;
  const py = (cy - g.ty) / g.scale;
  return { scale, tx: cx - px * scale, ty: cy - py * scale };
}

/** The zoom ceiling: whichever is deeper, this many times the loaded pixels' 1:1 ... */
const MAX_NATIVE_ZOOM = 4;
/** ... or this many times fit. */
const MAX_FIT_ZOOM = 8;

/** longEdge of a size, the rotation-invariant measure of resolution. */
function longEdge(s: Size): number {
  return Math.max(s.w, s.h);
}

// --- component -----------------------------------------------------------

type Props = {
  file: MediaFile;
  /** False when the library is offline: no bytes are fetchable. */
  mounted: boolean;
  /** The base render decoded — arms the slideshow's dwell timer. */
  onLoad: () => void;
  /** The base render failed — must also arm it, or the slideshow stalls here forever. */
  onError: () => void;
  /** Zoomed off fit. The queue uses it to pause auto-advance and to hand the arrows over. */
  onZoomChange: (zoomed: boolean) => void;
};

export const PhotoView = forwardRef<PhotoViewHandle, Props>(function PhotoView(
  { file, mounted, onLoad, onError, onZoomChange },
  ref
) {
  const boxRef = useRef<HTMLDivElement>(null);
  const [box, setBox] = useState<Size>(ZERO);
  // Per-file state carries the id it describes, so a stale value is simply
  // not used rather than having to be cleared in time. See the note above.
  const [base, setBase] = useState({ id: "", w: 0, h: 0 });
  const [full, setFull] = useState<{ id: string; src: string; w: number; h: number }>({
    id: "",
    src: "",
    w: 0,
    h: 0,
  });
  const [geomState, setGeomState] = useState<{ id: string; g: Geom } | null>(null);
  const [failed, setFailed] = useState("");

  // One tier per session: it follows the display, so it never changes and a
  // fullscreen toggle costs no second fetch.
  const tier = useMemo(() => viewTier(), []);

  const nat: Size = base.id === file.id ? { w: base.w, h: base.h } : ZERO;
  const fullNat: Size = full.id === file.id ? { w: full.w, h: full.h } : ZERO;
  const fullSrc = full.id === file.id ? full.src : "";
  const geom = geomState?.id === file.id ? geomState.g : null;

  const fit = useMemo(() => fitScale(box, nat), [box, nat]);
  // Zoom depth follows the pixels actually loaded: 1:1 of the base render
  // until Inspect lands, then 1:1 of what it delivered. The ceiling is the
  // larger of 4x those pixels and 8x fit. Twice native alone was too
  // shallow: a photo that is small for the screen (fit near or above 1:1)
  // stopped one ＋ click in, and an enlarged pixel is still worth seeing
  // when the point is to read a detail.
  const nativeScale = fullNat.w ? longEdge(fullNat) / longEdge(nat) : 1;
  const maxScale = Math.max(nativeScale * MAX_NATIVE_ZOOM, fit * MAX_FIT_ZOOM);
  const zoomed = !!geom && geom.scale > fit * 1.02;
  const atMax = !!geom && geom.scale >= maxScale * 0.999;

  // The live mirror lets the handlers and the non-passive wheel listener stay
  // stable across renders while still reading current values — the same
  // pattern queue.ts and player.tsx use.
  const live = useRef({ box, nat, fit, maxScale, geom });
  live.current = { box, nat, fit, maxScale, geom };

  const setGeom = useCallback(
    (next: (g: Geom) => Geom) => {
      const { box: b, nat: n, fit: f, maxScale: mx, geom: g } = live.current;
      if (!g || !n.w || !b.w) return;
      setGeomState({ id: file.id, g: clampGeom(next(g), b, n, f, mx) });
    },
    [file.id]
  );

  // Report zoom state up so the queue can pause auto-advance and yield the
  // arrow keys while the viewer is inspecting.
  useEffect(() => onZoomChange(zoomed), [zoomed, onZoomChange]);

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
  }, []);

  // Establish the geometry once both sizes are known, and follow the box
  // afterwards: a viewer sitting at fit stays at fit through a fullscreen
  // toggle, while a zoomed one keeps its magnification and is re-clamped.
  const prevFit = useRef(0);
  useEffect(() => {
    if (!nat.w || !box.w) return;
    const wasAtFit = Math.abs((geom?.scale ?? 0) - prevFit.current) < 1e-6;
    prevFit.current = fit;
    setGeomState({
      id: file.id,
      g:
        !geom || wasAtFit
          ? clampGeom({ scale: fit, tx: 0, ty: 0 }, box, nat, fit, maxScale)
          : clampGeom(geom, box, nat, fit, maxScale),
    });
    // geom is deliberately not a dependency: this reacts to the *inputs*
    // changing, and including the value it writes would loop.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [file.id, nat.w, nat.h, box.w, box.h, fit, maxScale]);

  // --- gestures ----------------------------------------------------------

  const zoomAbout = useCallback(
    (factor: number, cx: number, cy: number) => {
      setGeom((g) => zoomAt(g, g.scale * factor, cx, cy));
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
      e.preventDefault();
      const r = el.getBoundingClientRect();
      // A trackpad pinch arrives as a wheel event with ctrlKey set, and wants
      // a much larger response per unit of delta than a scroll wheel.
      const factor = Math.exp(-e.deltaY * (e.ctrlKey ? 0.01 : 0.002));
      zoomAbout(factor, e.clientX - r.left, e.clientY - r.top);
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, [zoomAbout]);

  // Active pointers, so one finger pans and two pinch. There is no other
  // multitouch code in web/src to borrow from.
  const pointers = useRef(new Map<number, { x: number; y: number }>());
  const pinch = useRef<{ dist: number; cx: number; cy: number } | null>(null);

  // Widened past PointerEvent so the double-click handler, which React types
  // as a MouseEvent, can share it.
  const localPoint = (e: {
    clientX: number;
    clientY: number;
    currentTarget: Element;
  }) => {
    const r = e.currentTarget.getBoundingClientRect();
    return { x: e.clientX - r.left, y: e.clientY - r.top };
  };

  const onPointerDown = (e: React.PointerEvent) => {
    if (!nat.w) return;
    // The controls overlaid on the photo (zoom column, Inspect, minimap)
    // are children of this element, so their presses bubble here. Once
    // zoomed, capturing the pointer for a pan retargets the release to the
    // viewport and the button's click never fires — which is why ＋ worked
    // exactly once: the first press came while still at fit.
    if ((e.target as Element).closest("button, .photo-minimap")) return;
    pointers.current.set(e.pointerId, localPoint(e));
    if (pointers.current.size === 2) pinch.current = pinchState();
    else if (pointers.current.size === 1 && zoomed) {
      e.currentTarget.setPointerCapture(e.pointerId);
    }
  };

  const pinchState = () => {
    const [a, b] = [...pointers.current.values()];
    if (!a || !b) return null;
    return {
      dist: Math.hypot(a.x - b.x, a.y - b.y),
      cx: (a.x + b.x) / 2,
      cy: (a.y + b.y) / 2,
    };
  };

  const onPointerMove = (e: React.PointerEvent) => {
    const prev = pointers.current.get(e.pointerId);
    if (!prev) return;
    const now = localPoint(e);
    pointers.current.set(e.pointerId, now);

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
    if (!zoomed) return;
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

  const onDoubleClick = (e: React.MouseEvent<HTMLDivElement>) => {
    if (!nat.w) return;
    const p = localPoint(e);
    const { fit: f, maxScale: mx, geom: g } = live.current;
    if (!g) return;
    const target = g.scale > f * 1.02 ? f : Math.min(mx, Math.max(nativeScale, f * 2));
    setGeom((cur) => zoomAt(cur, target, p.x, p.y));
  };

  useImperativeHandle(
    ref,
    () => ({
      zoomBy(factor) {
        const { box: b } = live.current;
        zoomAbout(factor, b.w / 2, b.h / 2);
      },
      panBy(dxFrac, dyFrac) {
        const { box: b } = live.current;
        setGeom((g) => ({ ...g, tx: g.tx - b.w * dxFrac, ty: g.ty - b.h * dyFrac }));
      },
      reset() {
        setGeom((g) => ({ ...g, scale: live.current.fit }));
      },
    }),
    [zoomAbout, setGeom]
  );

  // --- Inspect -----------------------------------------------------------

  const loadedLong = fullNat.w ? longEdge(fullNat) : longEdge(nat);
  const gain = mounted && nat.w ? inspectGain(file, loadedLong) : undefined;
  const inspecting = !!fullSrc && !fullNat.w && !failed;

  const inspect = () => {
    if (!gain) return;
    setFailed("");
    setFull({ id: file.id, src: api.fullURL(file.id, file.size), w: 0, h: 0 });
    // Jump to 1:1 of what is coming: "zoom original" is the whole intent, so
    // the button both fetches and magnifies.
    setGeom((g) => {
      const target = gain.longEdge / longEdge(live.current.nat);
      const { box: b } = live.current;
      return zoomAt(g, target, b.w / 2, b.h / 2);
    });
  };

  const label = gain
    ? `Inspect — ${gain.megapixels} MP${gain.capped ? " (capped)" : ""}`
    : "";

  const transform = geom
    ? `translate(${geom.tx}px, ${geom.ty}px) scale(${geom.scale})`
    : undefined;

  // Both layers ride out a busy server (503) before calling it a failure;
  // see busyretry.ts. The give-up bodies are the old onError handlers.
  const baseImg = useBusyRetry(api.viewURL(file.id, file.size, tier), () => {
    // Report up regardless: a slideshow that cannot show this photo
    // must still move on to the next one.
    setFailed("Couldn't load this photo");
    onError();
  });
  const fullImg = useBusyRetry(fullSrc, () => {
    setFull({ id: "", src: "", w: 0, h: 0 });
    setFailed("Full resolution unavailable for this photo");
  });

  return (
    <div
      className={"photo-viewport" + (zoomed ? " zoomed" : "")}
      ref={boxRef}
      style={{ touchAction: zoomed ? "none" : "auto" }}
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={endPointer}
      onPointerCancel={endPointer}
      onDoubleClick={onDoubleClick}
    >
      <div
        className="photo-layers"
        style={{ transform, visibility: geom ? "visible" : "hidden" }}
      >
        <img
          className="photo-base"
          src={baseImg.src}
          alt={file.title ?? file.path}
          draggable={false}
          style={nat.w ? { width: nat.w, height: nat.h } : undefined}
          onLoad={(e) => {
            const img = e.currentTarget;
            setBase({ id: file.id, w: img.naturalWidth, h: img.naturalHeight });
            setFailed("");
            onLoad();
          }}
          onError={baseImg.onError}
        />
        {fullSrc && (
          <img
            className="photo-full"
            src={fullImg.src}
            alt=""
            aria-hidden
            draggable={false}
            style={
              nat.w
                ? { width: nat.w, height: nat.h, opacity: fullNat.w ? 1 : 0 }
                : undefined
            }
            onLoad={(e) => {
              const img = e.currentTarget;
              // If the browser disagrees with the server about EXIF
              // orientation the two layers have different aspect ratios.
              // Drop the sharper one rather than show a sideways overlay —
              // the server-rotated base is always right.
              const a = img.naturalWidth / img.naturalHeight;
              const want = nat.w / nat.h;
              if (Math.abs(a - want) > want * 0.02) {
                setFull({ id: "", src: "", w: 0, h: 0 });
                setFailed("Full resolution unavailable for this photo");
                return;
              }
              setFull((f) => ({ ...f, w: img.naturalWidth, h: img.naturalHeight }));
            }}
            onError={fullImg.onError}
          />
        )}
      </div>

      {failed && !fullSrc && <div className="photo-failed">{failed}</div>}

      {nat.w > 0 && (
        <div className="photo-zoom">
          {/* Fit goes first: the column is bottom-anchored, so a button that
              appears only once zoomed grows it upward and leaves ＋/− where
              they were — below them, it pushed ＋ out from under a second
              click. Its icon is a reset arrow, not ⤢, which is the
              fullscreen glyph and was indistinguishable from it. All
              three are drawn, not typed: the full-width ＋ sat off-centre
              in most fonts, and one stroke set keeps them matched. */}
          {zoomed && (
            <button
              className="photo-fit"
              onClick={() => setGeom((g) => ({ ...g, scale: fit }))}
              title="Fit (0)"
              aria-label="Fit"
            >
              <ZoomIcon d="M3 6h7.25a3.5 3.5 0 0 1 0 7H6.5M6.5 2.5 3 6l3.5 3.5" />
            </button>
          )}
          <button
            onClick={() => zoomAbout(1.4, box.w / 2, box.h / 2)}
            disabled={atMax}
            title={atMax ? "Maximum zoom" : "Zoom in (+)"}
            aria-label="Zoom in"
          >
            <ZoomIcon d="M8 3v10M3 8h10" />
          </button>
          <button
            onClick={() => zoomAbout(1 / 1.4, box.w / 2, box.h / 2)}
            disabled={!zoomed}
            title="Zoom out (−)"
            aria-label="Zoom out"
          >
            <ZoomIcon d="M3 8h10" />
          </button>
        </div>
      )}

      {gain && !fullSrc && (
        <button className="photo-inspect" onClick={inspect} title={label}>
          ⌕
        </button>
      )}
      {inspecting && <div className="photo-inspecting">Loading full resolution…</div>}

      {zoomed && geom && nat.w > 0 && (
        <Minimap file={file} geom={geom} box={box} nat={nat} onCentre={(fx, fy) => {
          setGeom((g) => ({
            ...g,
            tx: live.current.box.w / 2 - fx * live.current.nat.w * g.scale,
            ty: live.current.box.h / 2 - fy * live.current.nat.h * g.scale,
          }));
        }} />
      )}
    </div>
  );
});

// Minimap shows where the viewport sits in the whole picture, and recentres
// on click or drag. It uses the 160px thumbnail the grid has already warmed,
// which is server-rotated and so matches the base layer's orientation for
// free. Unlike ScrubBar — whose shape this borrows — it commits continuously
// rather than on release: a seek arms a stall check and moves the playhead,
// while a pan is one transform update and costs nothing.
function Minimap({
  file,
  geom,
  box,
  nat,
  onCentre,
}: {
  file: MediaFile;
  geom: Geom;
  box: Size;
  nat: Size;
  onCentre: (fx: number, fy: number) => void;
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

  const long = 160;
  const size =
    nat.w >= nat.h
      ? { width: long, height: Math.round((long * nat.h) / nat.w) }
      : { width: Math.round((long * nat.w) / nat.h), height: long };

  // Every handler stops propagation: the minimap sits inside the viewport,
  // whose own pointerdown re-captured the pointer for an image pan — so a
  // drag here moved the picture with the pointer, the opposite of moving
  // the frame over it. A double-click would likewise have zoomed to fit.
  return (
    <div
      className="photo-minimap"
      style={size}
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
      onDoubleClick={(e) => e.stopPropagation()}
    >
      <img src={api.thumbURL(file.id, file.size, undefined, 160)} alt="" aria-hidden draggable={false} />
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
