import { useEffect, useRef, useState } from "react";
import { api, preciseTime, MediaFile, SessionInfo, ThumbnailCrop, mediaVersion } from "./api";
import { useVideoRecovery } from "./playback";
import {
  EditorTransport,
  FINE_SECONDS,
  FRAME_SECONDS,
  MINUTE_SECONDS,
  ScrubBar,
  SKIP_SECONDS,
  useVolume,
} from "./player";
import { fileKind, InfoIcon } from "./components";
import { ShortcutsHelp } from "./shortcutshelp";
import { THUMBNAIL_PICKER_SHORTCUTS } from "./shortcuts";

// Seek steps are the editors' shared ones (player.tsx): ←/→ 20s,
// shift+←/→ 1 min, `,`/`.` 1s, `[`/`]` 0.1s. Exact frame stepping is not
// achievable against an HTML <video> (no frame-accurate seek API, and the
// stream may be an HLS transcode), so 0.1s is the closest a pick gets;
// Preview shows the server's real frame.

// centeredCrop is the default 4:3 box, sized against the frame's own
// aspect ratio (not assumed to be anything in particular) and centred.
// This is the decision the whole item hangs on: today's web grid already
// centre-crops every thumbnail to 4:3 for display, so this default is
// pixel-identical to what is shown today — dragging is a pure override,
// never a silent change to files nobody touched.
export function centeredCrop(aspect: number): ThumbnailCrop {
  const TARGET = 4 / 3;
  if (aspect > TARGET) {
    // Wider than 4:3: crop the sides, keep the full height.
    const w = TARGET / aspect;
    return { x: (1 - w) / 2, y: 0, w, h: 1 };
  }
  // Taller than (or exactly) 4:3: crop top/bottom, keep the full width.
  const h = aspect / TARGET;
  return { x: 0, y: (1 - h) / 2, w: 1, h };
}

// Zoom is a "+"/"−" button pair, not resize handles — the crop box's 4:3
// aspect must never distort, and a uniform scale of both w and h trivially
// can't. "+" (zoom in) shrinks the box toward a tighter crop; "−" (zoom
// out) grows it back toward `centeredCrop`'s own default, which is also
// the ceiling: the box can never exceed the largest 4:3 box the frame
// allows. Ported verbatim on the Apple client (`ThumbnailPickerView.zoomedCrop`).
const ZOOM_STEP = 1.4;
// A UX floor (a box smaller than this is awkward to see or drag) — NOT a
// resolution floor. The resolution floor is the separate, warn-only
// `willUpscale` check below, since the server upscales rather than reject.
const MIN_ZOOM_FACTOR = 0.25;

function clampNum(v: number, lo: number, hi: number): number {
  return Math.min(hi, Math.max(lo, v));
}

// zoomedCrop scales `crop` by `factor` around its OWN current center (not
// the frame's), then clamps. `def` (centeredCrop's own output) is both the
// factor-1.0 reference and the ceiling. w/h are always derived from one
// shared factor, never independently, so the 4:3 pixel aspect can't drift
// after repeated clicks.
export function zoomedCrop(crop: ThumbnailCrop, factor: number, def: ThumbnailCrop): ThumbnailCrop {
  const currentFactor = crop.w / def.w;
  const nextFactor = clampNum(currentFactor * factor, MIN_ZOOM_FACTOR, 1);
  const w = def.w * nextFactor;
  const h = def.h * nextFactor;
  const cx = crop.x + crop.w / 2;
  const cy = crop.y + crop.h / 2;
  return { w, h, x: clampNum(cx - w / 2, 0, 1 - w), y: clampNum(cy - h / 2, 0, 1 - h) };
}

// ContentRect is a <video>'s actually-displayed picture, in pixels
// relative to the element's own client box.
export interface ContentRect {
  left: number;
  top: number;
  width: number;
  height: number;
}

// videoContentRect accounts for object-fit: contain letterboxing: the
// crop overlay now lives directly on the <video> element (see the
// item's decision to overlay the live player rather than a separately
// fetched still), and a video's client box can be pillarboxed/letterboxed
// whenever its own aspect ratio doesn't exactly match the box CSS gives
// it. Positioning the overlay against the element's bare clientWidth/
// clientHeight would drift off the actual picture by the bar width.
export function videoContentRect(el: HTMLVideoElement): ContentRect {
  const vw = el.videoWidth;
  const vh = el.videoHeight;
  const cw = el.clientWidth;
  const ch = el.clientHeight;
  if (!vw || !vh || !cw || !ch) return { left: 0, top: 0, width: cw, height: ch };
  const scale = Math.min(cw / vw, ch / vh);
  const width = vw * scale;
  const height = vh * scale;
  return { left: (cw - width) / 2, top: (ch - height) / 2, width, height };
}

// ThumbnailPicker is a full-page frame-and-crop authoring view for a
// video's embedded cover art: scrub to a frame, drag a 4:3 box, preview
// the exact result, save. Modelled on ChapterEditor closely enough to
// read as its sibling — same transport, same back-link shape.
//
// The crop box lives directly on the main <video> — not a separately
// fetched still underneath it — so positioning it costs no round trip
// and needs no scrolling to compare against a duplicate of what is
// already on screen. The tradeoff that buys: the browser's own playback
// is not always trustworthy for picking a frame (under the HLS transcode
// fallback it is seeking a re-encoded copy with its own keyframes, which
// can land a frame or two from what the server actually grabs — most
// visible right around a cut), so nothing is saved sight-unseen. Once
// paused, "Preview…" renders the *real* frame — the server's own
// extraction, the exact bytes a save would embed, from
// GET .../thumbnail/preview — and only from that confirmation does Save
// become reachable. Positioning is fast and round-trip-free; committing
// is a deliberate, confirmed, single-purpose action, which is also what
// rules out a double save the way the chapter editor's plain "click
// Save twice" once could.
export function ThumbnailPicker({
  id,
  libTypes,
  libWritable,
  libMounted,
  session,
  onBack,
  backHref = `#/file/${id}`,
  onSaved,
}: {
  id: string;
  libTypes: Record<string, string>;
  libWritable: Record<string, boolean>;
  libMounted: Record<string, boolean>;
  session: SessionInfo;
  onBack: () => void;
  // Where "Back to details" points. Defaults to the plain file route; a
  // collection-scoped route overrides it so the file detail keeps its
  // collection context.
  backHref?: string;
  // Reports the server's refreshed record after a save, so the caller can
  // patch it into whatever list it's already holding (the grid/list results
  // array in App.tsx) — this is a top-level route, not a child of
  // FileDetail, so nothing else does this automatically. Without it the
  // grid shows the old thumbnail until a full reload, even though the
  // cache-busting `v=` token itself is working fine.
  onSaved?: (updated: MediaFile) => void;
}) {
  const [file, setFile] = useState<MediaFile>();
  const [error, setError] = useState("");
  const [duration, setDuration] = useState(0);
  const [currentTime, setCurrentTime] = useState(0);
  const [paused, setPaused] = useState(true);
  // Bumped on every successful save. A save rewrites the file's bytes under
  // the same id and URL, so the <video> is given a new key and a versioned
  // src: a fresh element, and a URL the browser's media cache has no stale
  // byte ranges of. (A bare .load() on the old element left it unable to
  // seek, so a second pick needed a tab reload.)
  const [streamRev, setStreamRev] = useState(0);
  const videoRef = useRef<HTMLVideoElement>(null);
  const vol = useVolume(videoRef);
  const recovery = useVideoRecovery();

  // previewTime is the offset a Preview/Save uses — updated on a settled
  // seek (a skip button, or the scrub bar's pointer-up) or on pause,
  // never on every timeupdate during playback. Once paused this always
  // equals currentTime; kept as its own snapshot rather than reusing
  // currentTime directly so a save can never write a moment that was
  // only ever passed through, not actually looked at.
  const [previewTime, setPreviewTime] = useState(0);
  // The frame's own aspect ratio, learned from the <video> at
  // loadedmetadata — not assumed from the file record, so the default
  // crop is measured against the exact frame being cropped.
  const [frameAspect, setFrameAspect] = useState<number | null>(null);
  // The frame's true native pixel width, also from loadedmetadata —
  // el.videoWidth, never file.width/height (coded, pre-rotation; the same
  // trap finding 7 already named server-side). Read only for the
  // resolution-loss warning below; the crop box's own position/size never
  // touches this.
  const [nativeWidth, setNativeWidth] = useState<number | null>(null);
  // Position/size of the crop box, once known. Repositioned by dragging and
  // resized (uniformly, 4:3 preserved) by the zoom buttons — see
  // zoomedCrop.
  const [crop, setCrop] = useState<ThumbnailCrop | null>(null);
  // "Use the full frame" escape hatch: the cover is what every external
  // tool (Plex, Finder, VLC) sees, and a 4:3 crop of a 16:9 frame is a
  // real editorial choice, not always the right one.
  const [fullFrame, setFullFrame] = useState(false);
  // Unlike the chapter editor's snapshot-diff, a plain flag is enough
  // here: there is no list structure to compare, just "has the user done
  // anything since load or the last save".
  const [dirty, setDirty] = useState(false);

  // The video's own displayed picture, in pixels relative to the wrap —
  // see videoContentRect. Recomputed whenever it could have changed;
  // starts at zero size so nothing renders before the first real
  // measurement.
  const [rect, setRect] = useState<ContentRect>({ left: 0, top: 0, width: 0, height: 0 });
  const wrapRef = useRef<HTMLDivElement>(null);

  const recomputeRect = () => {
    const v = videoRef.current;
    if (v) setRect(videoContentRect(v));
  };

  // A window resize changes the video's own rendered box (width:100% of
  // a page that just got narrower or wider); a ResizeObserver on the
  // element itself additionally catches container-driven resizes a bare
  // window listener would miss (a sidebar toggle, for instance).
  useEffect(() => {
    window.addEventListener("resize", recomputeRect);
    return () => window.removeEventListener("resize", recomputeRect);
  }, []);
  useEffect(() => {
    const v = videoRef.current;
    if (!v || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(recomputeRect);
    ro.observe(v);
    return () => ro.disconnect();
  }, [file?.id, streamRev]);

  // Whether the confirm-and-save panel is open, and whether a save is in
  // flight inside it. Kept separate from `dirty`/`paused` so the button
  // that opens it can be disabled purely on those, with no risk of a
  // stray click re-opening it mid-save.
  const [previewOpen, setPreviewOpen] = useState(false);
  // The shortcuts dialog (ⓘ, or ?); the key effect goes quiet while open.
  const [showKeys, setShowKeys] = useState(false);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    api
      .file(id)
      .then((f) => {
        setFile(f);
        setDuration(f.duration ?? 0);
      })
      .catch((e) => setError(String(e.message ?? e)));
  }, [id]);

  // Fill in the default centred crop the moment the frame's aspect ratio
  // is known, but only once: a later re-measure must not stomp a
  // position the user already dragged.
  useEffect(() => {
    if (frameAspect == null || crop) return;
    setCrop(centeredCrop(frameAspect));
  }, [frameAspect, crop]);

  // Every seek goes through recovery.seek, never `v.currentTime = t` —
  // see playback.ts. previewTime is updated in lockstep: a button or bar
  // seek is a single discrete action (the bar itself defers onSeek to
  // pointer-up, never firing mid-drag).
  const seekTo = (t: number) => {
    const v = videoRef.current;
    if (!v) return;
    const clamped = Math.max(0, t);
    recovery.seek(v, clamped);
    setCurrentTime(clamped);
    setPreviewTime(clamped);
    setDirty(true);
  };
  const skip = (delta: number) => {
    const v = videoRef.current;
    if (v) seekTo(recovery.position(v) + delta);
  };

  // Live scrubbing of the video underneath, same as player.tsx's
  // Player.handleScrub — always direct-play here, no fallback mode to
  // check. Deliberately does NOT touch previewTime/dirty: those drive
  // `<img src={api.thumbnailPreviewURL(...)}>`, an uncached, unthrottled
  // per-request ffmpeg render (see handleThumbnailPreview server-side) —
  // firing that once per animation frame during a drag would flood it.
  // previewTime keeps updating only on settle (seekTo above, or onPause
  // below), exactly as before; only the live <video> picture moves
  // continuously during the drag itself.
  const wasPlayingRef = useRef(false);
  const handleScrubStart = () => {
    const v = videoRef.current;
    wasPlayingRef.current = !!v && !v.paused;
    v?.pause();
  };
  const handleScrub = (t: number) => {
    const v = videoRef.current;
    if (v) v.currentTime = Math.max(0, t);
  };
  const handleScrubEnd = () => {
    if (wasPlayingRef.current) void videoRef.current?.play();
    wasPlayingRef.current = false;
  };

  const togglePlay = () => {
    const v = videoRef.current;
    if (v) v.paused ? void v.play() : v.pause();
  };

  // Keyboard shortcuts (ignored while typing in a field, or while the
  // confirm panel owns the keyboard — same guard InlineRating
  // established for a modal over a player):
  //   space        play/pause
  //   ←/→          seek ∓20s     shift+←/→  jump ∓1 min
  //   ,/.          seek ∓1s      [/]        seek ∓0.1s
  //   m            mute          ?          the shortcuts dialog
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (previewOpen || showKeys) return;
      const el = e.target as HTMLElement | null;
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) return;
      if (e.key === "?") {
        e.preventDefault();
        setShowKeys(true);
      } else if (e.key === " ") {
        e.preventDefault();
        e.stopPropagation();
        togglePlay();
      } else if (e.key === "ArrowLeft") {
        e.preventDefault();
        skip(e.shiftKey ? -MINUTE_SECONDS : -SKIP_SECONDS);
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        skip(e.shiftKey ? MINUTE_SECONDS : SKIP_SECONDS);
      } else if (e.key === ",") {
        e.preventDefault();
        skip(-FINE_SECONDS);
      } else if (e.key === ".") {
        e.preventDefault();
        skip(FINE_SECONDS);
      } else if (e.key === "[") {
        e.preventDefault();
        skip(-FRAME_SECONDS);
      } else if (e.key === "]") {
        e.preventDefault();
        skip(FRAME_SECONDS);
      } else if (e.key === "m") {
        e.preventDefault();
        vol.toggleMute();
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [previewOpen, showKeys]);

  // Escape dismisses the confirm panel, same convention every other
  // modal in the app uses.
  useEffect(() => {
    if (!previewOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !saving) setPreviewOpen(false);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [previewOpen, saving]);

  // Dragging the crop box: fracAt turns a pointer position into a
  // fraction of the video's own displayed picture (rect, not the
  // element's bare box) — the same coordinate space the crop rect is
  // stored in. dragOffset is the pointer's offset from the box's
  // top-left at pointerdown, so a move sets the box's new position
  // directly instead of accumulating per-move deltas.
  const contentRef = useRef<HTMLDivElement>(null);
  const dragOffset = useRef<{ dx: number; dy: number } | null>(null);

  const fracAt = (clientX: number, clientY: number) => {
    const el = contentRef.current;
    if (!el) return { fx: 0, fy: 0 };
    const r = el.getBoundingClientRect();
    return {
      fx: r.width > 0 ? (clientX - r.left) / r.width : 0,
      fy: r.height > 0 ? (clientY - r.top) / r.height : 0,
    };
  };
  const onCropPointerDown = (e: React.PointerEvent) => {
    if (!crop) return;
    e.currentTarget.setPointerCapture(e.pointerId);
    const { fx, fy } = fracAt(e.clientX, e.clientY);
    dragOffset.current = { dx: fx - crop.x, dy: fy - crop.y };
  };
  const onCropPointerMove = (e: React.PointerEvent) => {
    if (!crop || !dragOffset.current) return;
    const { fx, fy } = fracAt(e.clientX, e.clientY);
    const x = Math.min(1 - crop.w, Math.max(0, fx - dragOffset.current.dx));
    const y = Math.min(1 - crop.h, Math.max(0, fy - dragOffset.current.dy));
    setCrop({ ...crop, x, y });
    setDirty(true);
  };
  const onCropPointerUp = () => {
    dragOffset.current = null;
  };

  const confirmSave = async () => {
    if (!file) return;
    setSaving(true);
    setError("");
    try {
      const updated = await api.updateThumbnail(id, {
        time: previewTime,
        crop: fullFrame || !crop ? undefined : crop,
      });
      setFile(updated);
      // The save just remuxed the file (new bytes, new size): remount the
      // <video> (see streamRev). recovery's recoverOnLoadedMetadata, wired
      // to onLoadedMetadata below, restores the paused playhead once the
      // new element's metadata is ready, so the picker resumes where
      // Preview left it.
      setStreamRev((n) => n + 1);
      setDuration(updated.duration ?? duration);
      setDirty(false);
      setPreviewOpen(false);
      onSaved?.(updated);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  if (error && !file) return <div className="empty">{error}</div>;
  if (!file) return <div className="empty">Loading…</div>;

  // A video-file feature, same as chapters — a mixed library also holds
  // stills, so this reads the file's own kind, never the library's.
  const isVideo = fileKind(file, libTypes) === "video";
  const canEdit =
    isVideo && (session.admin || session.roles?.[file.library] === "admin");
  const writable = libWritable[file.library];
  const mounted = libMounted[file.library] !== false;
  const activeCrop = fullFrame || !crop ? undefined : crop;
  const defaultCrop = frameAspect != null ? centeredCrop(frameAspect) : null;
  const zoomFactor = crop && defaultCrop ? crop.w / defaultCrop.w : 1;
  const atMaxZoom = zoomFactor >= 1 - 1e-6;
  const atMinZoom = zoomFactor <= MIN_ZOOM_FACTOR + 1e-6;
  // internal/thumbembed.go's maxEdge — the long edge every embed is scaled
  // to, upscaling if the crop is smaller. Warn only; the save still
  // succeeds either way.
  const SERVER_MAX_EDGE = 640;
  const willUpscale =
    !fullFrame && !!crop && nativeWidth != null && crop.w * nativeWidth < SERVER_MAX_EDGE;

  const zoomIn = () => {
    if (crop && defaultCrop) {
      setCrop(zoomedCrop(crop, 1 / ZOOM_STEP, defaultCrop));
      setDirty(true);
    }
  };
  const zoomOut = () => {
    if (crop && defaultCrop) {
      setCrop(zoomedCrop(crop, ZOOM_STEP, defaultCrop));
      setDirty(true);
    }
  };

  return (
    <div className="chapter-editor thumbnail-picker">
      {/* Pinned like the detail page's header (.detail-sticky) so Back
          and Save stay reachable when scrolled down. */}
      <div className="detail-sticky">
        <a className="back" href={backHref} onClick={onBack}>
          ← Back to details
        </a>
        <div className="detail-head">
          <h2>Pick Thumbnail — {file.title ?? file.path.split("/").pop()}</h2>
          <label className="thumb-fullframe-toggle">
            <input
              type="checkbox"
              checked={fullFrame}
              onChange={(e) => {
                setFullFrame(e.target.checked);
                setDirty(true);
              }}
            />
            Use full frame (no crop)
          </label>
          {!fullFrame && crop && (
            <div className="thumb-zoom">
              <button
                className="raw-btn"
                onClick={zoomIn}
                disabled={atMinZoom}
                title="Zoom in (tighter crop)"
              >
                +
              </button>
              <button
                className="raw-btn"
                onClick={zoomOut}
                disabled={atMaxZoom}
                title="Zoom out (show more of the frame)"
              >
                −
              </button>
            </div>
          )}
          <button
            className="raw-btn primary"
            onClick={() => setPreviewOpen(true)}
            disabled={!paused || !dirty || !canEdit || !writable}
            title={
              !canEdit
                ? "Thumbnail picking requires video library write access"
                : !mounted
                  ? "Library is offline — the file is not available; reconnect the source to edit"
                  : !writable
                    ? "Library is not writable by the server"
                    : !paused
                      ? "Pause the video to preview and save"
                      : !dirty
                        ? "Nothing to save yet"
                        : undefined
            }
          >
            Preview…
          </button>
        </div>
      </div>
      {error && <div className="empty">{error}</div>}
      {!isVideo && <div className="empty">A thumbnail can only be picked for video files.</div>}
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. The video
          can't be loaded and a thumbnail can't be saved. Reconnect the source
          to pick one.
        </div>
      )}

      <div className="thumb-video-wrap" ref={wrapRef}>
        <video
          key={streamRev}
          ref={videoRef}
          className="chapter-video"
          src={api.streamURL(file.id, mediaVersion(file)) + (streamRev ? `&r=${streamRev}` : "")}
          poster={api.thumbURL(file.id, mediaVersion(file))}
          preload="metadata"
          // Firefox shows its own Picture-in-Picture toggle on hover over
          // any <video>, unprompted — no button here offers it, so on an
          // editing surface it is pure interference (it can sit right
          // where the crop box needs to be dragged). This is the
          // standards-track way to suppress it; unlike the main player
          // (player.tsx), there is no requestPictureInPicture() feature
          // here to lose by setting it.
          disablePictureInPicture
          onPlay={() => setPaused(false)}
          onPause={(e) => {
            setPaused(true);
            // Settling on pause is the other half of the "on pause/seek
            // settle" rule: currentTime here is where playback actually
            // stopped, which can differ slightly from the last requested
            // seekTo target.
            setPreviewTime(e.currentTarget.currentTime);
            setDirty(true);
            recomputeRect();
          }}
          onTimeUpdate={(e) => {
            setCurrentTime(e.currentTarget.currentTime);
            recovery.noteTime(e.currentTarget.currentTime);
          }}
          onLoadStart={recovery.onLoadStart}
          onLoadedMetadata={(e) => {
            const v = e.currentTarget;
            setDuration(v.duration || file.duration || 0);
            if (v.videoWidth > 0 && v.videoHeight > 0) {
              setFrameAspect(v.videoWidth / v.videoHeight);
              setNativeWidth(v.videoWidth);
            }
            recomputeRect();
            // The <video> only mounts once the file has loaded, by which
            // time useVolume's effect has already run against a null ref.
            vol.apply();
            recovery.recoverOnLoadedMetadata(v);
          }}
        />
        {/* Sized in pixels to the video's own displayed picture (rect),
            never its bare element box — see videoContentRect. Itself
            pointer-events:none so clicks on the video outside the box
            reach nothing but the video (there is no click-to-play here
            any more; the box needs the click surface, and play/pause
            already has a button and space). Only the box re-enables
            pointer events for dragging. */}
        <div
          className="thumb-video-content"
          ref={contentRef}
          style={{ left: rect.left, top: rect.top, width: rect.width, height: rect.height }}
        >
          {!fullFrame && crop && (
            <div
              className={"thumb-crop-box" + (willUpscale ? " thumb-crop-box-warn" : "")}
              style={{
                left: `${crop.x * 100}%`,
                top: `${crop.y * 100}%`,
                width: `${crop.w * 100}%`,
                height: `${crop.h * 100}%`,
              }}
              onPointerDown={onCropPointerDown}
              onPointerMove={onCropPointerMove}
              onPointerUp={onCropPointerUp}
              onPointerCancel={onCropPointerUp}
            >
              {/* The Apple client's tile is square, not 4:3 (see the
                  item's finding 4), so no single stored aspect is "what
                  you get" everywhere. This guide is the honest answer:
                  keep the subject inside it and both clients show it
                  correctly. */}
              <div
                className="thumb-safe-square"
                title="Stays visible on the Apple app's square grid tile"
              />
            </div>
          )}
        </div>
      </div>

      <ScrubBar
        duration={duration}
        currentTime={currentTime}
        alwaysShowHandle
        onSeek={seekTo}
        onScrubStart={handleScrubStart}
        onScrub={handleScrub}
        onScrubEnd={handleScrubEnd}
      />

      {/* The editors' shared transport (player.tsx), laid out like the
          media view's: time and Go to left, steps either side of play,
          volume right. No waveform here: sound doesn't help pick a frame. */}
      <EditorTransport
        paused={paused}
        onTogglePlay={togglePlay}
        onSkip={skip}
        currentTime={currentTime}
        duration={duration}
        onGoto={seekTo}
        vol={vol}
      />

      {/* Two lines and an ⓘ, as in the other editors: the key list lives
          in the dialog (THUMBNAIL_PICKER_SHORTCUTS). Preview is the answer
          to the player's frame drifting from the real one (no frame-
          accurate seek in a browser, and a possible transcode), so it is
          what the second line points at. */}
      <div className="chapter-edit-hint">
        Drag the box on the video to reposition it. The dashed square is what
        stays visible on the Apple app's square tile.
        <br />
        Pause, then <b>Preview…</b> to see and save the exact frame the server
        will embed.
        <button
          className="icon-btn chapter-hint-keys"
          aria-label="Keyboard shortcuts"
          title="Keyboard shortcuts (?)"
          onClick={() => setShowKeys(true)}
        >
          <InfoIcon />
        </button>
      </div>
      {willUpscale && (
        <div className="thumb-zoom-warning">
          This crop is smaller than {SERVER_MAX_EDGE}px on its long edge — the
          saved thumbnail will be softly upscaled.
        </div>
      )}

      {previewOpen && (
        <div
          className="modal-overlay"
          onClick={() => !saving && setPreviewOpen(false)}
        >
          <div className="modal thumb-preview-modal" onClick={(e) => e.stopPropagation()}>
            <div className="modal-header">
              <span className="modal-title">Save this thumbnail?</span>
              <div className="modal-actions">
                <button className="raw-btn primary" onClick={confirmSave} disabled={saving}>
                  {saving ? "Saving…" : "Save"}
                </button>
                <button
                  className="modal-close"
                  onClick={() => setPreviewOpen(false)}
                  disabled={saving}
                  aria-label="Close"
                >
                  ✕
                </button>
              </div>
            </div>
            {error && <div className="empty">{error}</div>}
            <div className="thumb-preview-panel">
              {/* The server's own render of exactly this time+crop —
                  never a snapshot of the <video> above — so what is
                  shown here is provably what a save would embed. */}
              <img
                src={api.thumbnailPreviewURL(id, previewTime, activeCrop)}
                alt="Frame that will be embedded"
              />
            </div>
            <div className="thumb-preview-hint">
              This is the server's own render at {preciseTime(previewTime)} —
              the exact bytes a save embeds, not a copy of the player.
            </div>
          </div>
        </div>
      )}
      {showKeys && (
        <ShortcutsHelp
          title="Thumbnail picker shortcuts"
          groups={THUMBNAIL_PICKER_SHORTCUTS}
          onClose={() => setShowKeys(false)}
        />
      )}
    </div>
  );
}
