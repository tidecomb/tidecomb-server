import { forwardRef, useCallback, useEffect, useImperativeHandle, useMemo, useRef, useState } from "react";
import { api, inspectGain, mediaVersion, viewTier, type MediaFile } from "./api";
import { useBusyRetry } from "./busyretry";
import { Minimap, ZERO, ZoomControls, localPoint, useZoomPan, zoomAt, type Size } from "./zoom";

// PhotoView is the photo half of the media view: a zoom/pan viewport, a
// navigator minimap, and the Inspect action that trades bytes for pixels.
//
// It is rendered UNKEYED, inside .media-frame and outside anything keyed by
// file.id. That is not a style preference: .media-frame is the fullscreen
// target, and the browser exits fullscreen the moment its element leaves the
// document, so a key here would drop fullscreen on every queue step — the
// exact bug that made auto-advance fall out of fullscreen before
// 2026-08-09. Per-file state is therefore reset by tagging it with the
// picture it belongs to (file id and `turn`), never by remounting. Tagging
// rather than an effect also survives a cached image whose onLoad fires
// before the reset effect runs.

export interface PhotoViewHandle {
  /** Zoom about the viewport centre. */
  zoomBy(factor: number): void;
  /** Pan by a fraction of the viewport, positive = show content further right/down. */
  panBy(dxFrac: number, dyFrac: number): void;
  /** Back to fit. */
  reset(): void;
}

/** longEdge of a size, the rotation-invariant measure of resolution. */
function longEdge(s: Size): number {
  return Math.max(s.w, s.h);
}

// --- component -----------------------------------------------------------

type Props = {
  file: MediaFile;
  /**
   * Bumped by the owner when the file on screen was rotated, which starts
   * the view over (natural size, full-resolution layer, zoom). Not tied to
   * the record's version: a rating changes that too, and must not cost the
   * viewer their zoom.
   */
  turn: number;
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
  { file, turn, mounted, onLoad, onError, onZoomChange },
  ref
) {
  const boxRef = useRef<HTMLDivElement>(null);
  // Per-file state carries the picture it describes, so a stale value is
  // simply not used rather than having to be cleared in time. See the note
  // above.
  const picture = `${file.id}:${turn}`;
  const version = mediaVersion(file);
  const [base, setBase] = useState({ of: "", w: 0, h: 0 });
  const [full, setFull] = useState<{ of: string; src: string; w: number; h: number }>({
    of: "",
    src: "",
    w: 0,
    h: 0,
  });
  const [failure, setFailure] = useState({ of: "", text: "" });
  const failed = failure.of === picture ? failure.text : "";
  const setFailed = (text: string) => setFailure({ of: picture, text });

  // One tier per session: it follows the display, so it never changes and a
  // fullscreen toggle costs no second fetch.
  const tier = useMemo(() => viewTier(), []);

  const nat: Size = base.of === picture ? { w: base.w, h: base.h } : ZERO;
  const fullNat: Size = full.of === picture ? { w: full.w, h: full.h } : ZERO;
  const fullSrc = full.of === picture ? full.src : "";

  // Zoom depth follows the pixels actually loaded: 1:1 of the base render
  // until Inspect lands, then 1:1 of what it delivered. Twice that is the
  // ceiling — past it there is nothing left to resolve, and the scaled
  // layer is already ~4x the screen's pixels in each dimension. A
  // 4x-native ceiling was tried and reverted: at the top of it the
  // overlaid controls stopped painting, consistent with the compositor
  // running out of room for a layer that large.
  const nativeScale = fullNat.w ? longEdge(fullNat) / longEdge(nat) : 1;
  const ceiling = useCallback((f: number) => Math.max(nativeScale, f) * 2, [nativeScale]);
  const z = useZoomPan({ id: picture, boxRef, nat, ceiling, wheelAtFit: true });
  const { box, geom, zoomed, atMax, live, setGeom } = z;

  // Report zoom state up so the queue can pause auto-advance and yield the
  // arrow keys while the viewer is inspecting.
  useEffect(() => onZoomChange(zoomed), [zoomed, onZoomChange]);

  const onDoubleClick = (e: React.MouseEvent<HTMLDivElement>) => {
    if (!nat.w) return;
    const p = localPoint(e);
    const { fit: f, maxScale: mx, geom: g } = live.current;
    if (!g) return;
    const target = g.scale > f * 1.02 ? f : Math.min(mx, Math.max(nativeScale, f * 2));
    setGeom((cur) => zoomAt(cur, target, p.x, p.y));
  };

  useImperativeHandle(ref, () => ({ zoomBy: z.zoomBy, panBy: z.panBy, reset: z.reset }), [
    z.zoomBy,
    z.panBy,
    z.reset,
  ]);

  // --- Inspect -----------------------------------------------------------

  const loadedLong = fullNat.w ? longEdge(fullNat) : longEdge(nat);
  const gain = mounted && nat.w ? inspectGain(file, loadedLong) : undefined;
  const inspecting = !!fullSrc && !fullNat.w && !failed;

  const inspect = () => {
    if (!gain) return;
    setFailed("");
    setFull({ of: picture, src: api.fullURL(file.id, version), w: 0, h: 0 });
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
  const baseImg = useBusyRetry(api.viewURL(file.id, version, tier), () => {
    // Report up regardless: a slideshow that cannot show this photo
    // must still move on to the next one.
    setFailed("Couldn't load this photo");
    onError();
  });
  const fullImg = useBusyRetry(fullSrc, () => {
    setFull({ of: "", src: "", w: 0, h: 0 });
    setFailed("Full resolution unavailable for this photo");
  });

  return (
    <div
      className={"photo-viewport" + (zoomed ? " zoomed" : "")}
      ref={boxRef}
      style={{ touchAction: zoomed ? "none" : "auto" }}
      {...z.handlers}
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
            setBase({ of: picture, w: img.naturalWidth, h: img.naturalHeight });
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
                setFull({ of: "", src: "", w: 0, h: 0 });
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
        <ZoomControls zoomed={zoomed} atMax={atMax} onFit={z.reset} onZoom={z.zoomBy} />
      )}

      {gain && !fullSrc && (
        <button className="photo-inspect" onClick={inspect} title={label}>
          ⌕
        </button>
      )}
      {inspecting && <div className="photo-inspecting">Loading full resolution…</div>}

      {zoomed && geom && nat.w > 0 && (
        <Minimap geom={geom} box={box} nat={nat} onCentre={z.centreOn}>
          {/* The 160px thumbnail the grid has already warmed, which is
              server-rotated and so matches the base layer's orientation. */}
          <img src={api.thumbURL(file.id, version, undefined, 160)} alt="" aria-hidden draggable={false} />
        </Minimap>
      )}
    </div>
  );
});
