// The media players.
//
// The video element deliberately does **not** carry native `controls`. It
// used to, and the result was two scrubbers: the browser's, which
// auto-hides and knows nothing about chapters, and ours, which is the one
// people actually reach for. Native controls are all-or-nothing — there
// is no standard way to switch off a single sub-control — so owning the
// transport is the only way to have exactly one scrub bar, and that bar
// is ScrubBar below.
//
// What that buys, beyond removing the redundancy: every control now lives
// inside the fullscreen element, so nothing is out of reach in
// fullscreen. What it costs: volume, mute, playback rate, picture-in-
// picture and the buffering spinner are ours to provide, and are.
//
// Audio is the exception and keeps native controls — see AudioPlayer.
import {
  forwardRef,
  memo,
  useCallback,
  useEffect,
  useImperativeHandle,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  api,
  Chapter,
  chapterTime,
  hasNoPicture,
  MediaFile,
  parseClock,
  preciseTime,
  SearchParams,
  SubtitleTrack,
  mediaVersion,
} from "./api";
import { useBusyRetry } from "./busyretry";
import { chapterThumbTime } from "./chapterthumbs";
import { useLoadSlot } from "./loadslots";
import type { AudioControl } from "./popup";
import { useHlsFallback } from "./hlsfallback";
import { useVideoRecovery } from "./playback";
import { Minimap, ZERO, ZOOM_STEP, ZoomControls, minimapSize, useZoomPan, type Size } from "./zoom";

// ←/→ skip 20s and shift+←/→ a minute, in the player and every editor
// (exported for them; EditorTransport below adds the editors' finer steps).
export const SKIP_SECONDS = 20;
export const MINUTE_SECONDS = 60;
/** The video zoom ceiling, as a multiple of fit. */
const VIDEO_MAX_ZOOM = 8;
const RATES = [0.5, 0.75, 1, 1.25, 1.5, 2];

// Transport preferences persist client-side, `tc-` prefixed and validated
// on read with a fallback, like the view/grid-size keys in App.tsx.
// Persisting matters more here than it looks: Player is keyed by file id
// and so remounts on every queue step, and a volume that reset itself at
// each item would be unusable.
const VOLUME_KEY = "tc-volume";
const MUTED_KEY = "tc-muted";
const RATE_KEY = "tc-rate";
// Only on/off persists, not which track: most files have at most one, and
// a raw index would not mean the same thing from one file to the next —
// closer to how a real player remembers "captions on" than to remembering
// a specific track number. defaultSubtitleTrack (below) picks the actual
// track fresh on every file, preferring the one this server wrote.
const SUBTITLE_KEY = "tc-subtitles";

function loadVolume(): number {
  const n = Number(localStorage.getItem(VOLUME_KEY));
  return Number.isFinite(n) && n >= 0 && n <= 1 ? n : 1;
}
function loadMuted(): boolean {
  return localStorage.getItem(MUTED_KEY) === "1";
}
function loadRate(): number {
  const n = Number(localStorage.getItem(RATE_KEY));
  return RATES.includes(n) ? n : 1;
}
function loadSubtitlesOn(): boolean {
  return localStorage.getItem(SUBTITLE_KEY) === "1";
}

// defaultSubtitleTrack is the track index to show when subtitles are
// turned on and the viewer has not picked one for this file yet — the
// same preference handleSubtitles applies server-side when ?track= is
// omitted: the track this server wrote, else the first one. Exported for
// the subtitle editor (subtitles.tsx), which needs the identical default
// when it first opens a file with more than one track.
export function defaultSubtitleTrack(subs: SubtitleTrack[]): number {
  return subs.find((t) => t.ours)?.index ?? subs[0]?.index ?? 0;
}

// subtitleLabel names a track for the picker: the language's own display
// name when the browser can resolve it (Intl.DisplayNames may not know
// every ISO 639-2 code whisper writes), falling back to the raw code, and
// finally to a plain ordinal for a track with no language at all.
// Exported for the subtitle editor's own track picker — same vocabulary
// as the player's, so a track reads the same name in both places.
export function subtitleLabel(t: SubtitleTrack, ordinal: number): string {
  // "und" is mov's own code for "not stated" (subwrite.UnknownLanguage) —
  // Intl.DisplayNames resolves it to the ICU-internal "root", which reads
  // as a bug rather than as "no language recorded".
  if (!t.language || t.language === "und") return `Track ${ordinal + 1}`;
  try {
    const name = new Intl.DisplayNames(["en"], { type: "language" }).of(t.language);
    return name && name !== t.language ? name : t.language;
  } catch {
    return t.language;
  }
}

// useVolume owns the volume/mute pair for a media element the caller
// holds, and persists it. Shared with the chapter editor: dropping native
// controls took volume away from both surfaces, and a second copy of
// "slider, mute button, localStorage key" is exactly the kind of fork
// that already had to be undone for the scrub bar.
//
// `apply` exists because the effect alone is not enough: the editor
// mounts its <video> only after the file loads, by which time the effect
// has already run against a null ref. Both call it on loadedmetadata.
export function useVolume(ref: React.RefObject<HTMLMediaElement | null>) {
  const [volume, setVolume] = useState(loadVolume);
  const [muted, setMuted] = useState(loadMuted);

  const apply = useCallback(() => {
    const v = ref.current;
    if (!v) return;
    v.volume = volume;
    v.muted = muted;
  }, [ref, volume, muted]);
  useEffect(apply, [apply]);

  const setLevel = (n: number) => {
    setVolume(n);
    localStorage.setItem(VOLUME_KEY, String(n));
    // Moving the slider off zero is an unmute; leaving it muted would
    // make the control look broken.
    if (n > 0 && muted) {
      setMuted(false);
      localStorage.setItem(MUTED_KEY, "0");
    }
  };
  const toggleMute = () =>
    setMuted((m) => {
      localStorage.setItem(MUTED_KEY, m ? "0" : "1");
      return !m;
    });

  return { volume, muted, setLevel, toggleMute, apply };
}

// VolumeControl is the mute button plus slider, driven by useVolume.
export function VolumeControl({
  volume,
  muted,
  setLevel,
  toggleMute,
}: ReturnType<typeof useVolume>) {
  return (
    <span className="volume">
      <button onClick={toggleMute} title={muted ? "Unmute (m)" : "Mute (m)"}>
        {muted || volume === 0 ? "🔇" : "🔊"}
      </button>
      <input
        type="range"
        min={0}
        max={1}
        step={0.05}
        value={muted ? 0 : volume}
        title="Volume"
        onChange={(e) => setLevel(Number(e.target.value))}
      />
    </span>
  );
}

// The editors' finer seek steps (chapter and subtitle editors,
// EditorTransport below), beside SKIP_SECONDS (←/→): `,`/`.` 1s and
// `[`/`]` 0.1s. A true frame step isn't
// reliable against a browser <video> (no frame-accurate seek, and the HLS
// fallback can drift), so the finest step is a tenth of a second — the
// thumbnail picker's own — and Go to covers an exact typed time.
export const FINE_SECONDS = 1;
export const FRAME_SECONDS = 0.1;

// EditorTransport is the chapter and subtitle editors' control row, laid
// out like the media view's HUD (the same .hud-transport grid): the time on
// the left with a Go to button, the transport centred with the backward
// steps left of play and the forward steps right of it, volume on the
// right. Go to swaps the readout for a field; Enter jumps to the typed time
// (parseClock), Esc or leaving the field cancels, and junk stays open
// marked invalid. While it is focused the editors' key handlers ignore
// the typing, since they skip events aimed at an input.
export function EditorTransport({
  paused,
  onTogglePlay,
  onSkip,
  currentTime,
  duration,
  onGoto,
  vol,
}: {
  paused: boolean;
  onTogglePlay: () => void;
  onSkip: (delta: number) => void;
  currentTime: number;
  duration: number;
  onGoto: (t: number) => void;
  vol: ReturnType<typeof useVolume>;
}) {
  const [gotoText, setGotoText] = useState<string | null>(null);
  const [gotoBad, setGotoBad] = useState(false);
  const openGoto = () => {
    setGotoText(preciseTime(currentTime));
    setGotoBad(false);
  };
  const closeGoto = () => {
    setGotoText(null);
    setGotoBad(false);
  };
  const commitGoto = () => {
    const t = parseClock(gotoText ?? "");
    if (t === null) {
      setGotoBad(true);
      return;
    }
    onGoto(Math.min(Math.max(0, t), duration || t));
    closeGoto();
  };
  const steps = [SKIP_SECONDS, FINE_SECONDS, FRAME_SECONDS];
  const keys: Record<number, [string, string]> = {
    [SKIP_SECONDS]: ["←", "→"],
    [FINE_SECONDS]: [",", "."],
    [FRAME_SECONDS]: ["[", "]"],
  };
  return (
    <div className="player-transport hud-transport editor-transport">
      <div className="hud-left">
        {gotoText === null ? (
          <>
            <span className="player-time">
              <span className="pt-now">{preciseTime(currentTime)}</span>
              <span className="pt-sep">/</span>
              <span className="pt-total">{chapterTime(duration)}</span>
            </span>
            <button className="goto-btn" onClick={openGoto} title="Go to a time (e.g. 1:23.456)">
              Go to
            </button>
          </>
        ) : (
          <input
            className={"goto-input" + (gotoBad ? " invalid" : "")}
            type="text"
            value={gotoText}
            aria-label="Go to time"
            title="m:ss.mmm or h:mm:ss.mmm — Enter to go, Esc to cancel"
            autoFocus
            onFocus={(e) => e.currentTarget.select()}
            onChange={(e) => {
              setGotoText(e.target.value);
              setGotoBad(false);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                commitGoto();
              } else if (e.key === "Escape") {
                e.preventDefault();
                closeGoto();
              }
            }}
            onBlur={closeGoto}
          />
        )}
      </div>
      <div className="hud-center">
        {steps.map((s) => (
          <button key={-s} onClick={() => onSkip(-s)} title={`Back ${s}s (${keys[s][0]})`}>
            ⟲ {s}s
          </button>
        ))}
        <button onClick={onTogglePlay} title={paused ? "Play (space)" : "Pause (space)"}>
          {paused ? "▶" : "⏸"}
        </button>
        {[...steps].reverse().map((s) => (
          <button key={s} onClick={() => onSkip(s)} title={`Forward ${s}s (${keys[s][1]})`}>
            {s}s ⟳
          </button>
        ))}
      </div>
      <div className="hud-right">
        <VolumeControl {...vol} />
      </div>
    </div>
  );
}

// activeChapterIndex is the last chapter starting at or before `t`, and
// -1 before the first one. Shared because three things need to agree on
// which chapter is current: the ticks on the bar, the Chapters tab in the
// media view, and the chapter editor.
export function activeChapterIndex(chapters: Chapter[], t: number): number {
  let idx = -1;
  for (let i = 0; i < chapters.length; i++) {
    if (chapters[i].start <= t + 0.25) idx = i;
    else break;
  }
  return idx;
}

// useFullscreen owns the fullscreen state for an element the *caller*
// holds. That is the whole point: the target must be a node that outlives
// a queue step, and Player is keyed by file id, so a target inside it
// would be torn out of the document on every advance — which makes the
// browser exit fullscreen, and re-entering needs a user gesture that an
// `ended` event does not have. The media view passes its stable
// .media-frame, which also happens to contain the prev/next arrows, so
// they work in fullscreen too.
export function useFullscreen(ref: React.RefObject<HTMLElement | null>) {
  const [isFull, setIsFull] = useState(false);
  useEffect(() => {
    const onChange = () => setIsFull(document.fullscreenElement === ref.current);
    document.addEventListener("fullscreenchange", onChange);
    return () => document.removeEventListener("fullscreenchange", onChange);
  }, [ref]);
  const toggle = useCallback(() => {
    if (document.fullscreenElement) void document.exitFullscreen();
    else void ref.current?.requestFullscreen().catch(() => {});
  }, [ref]);
  return { isFull, toggle };
}

// useScrubDrag is the pointer-driven "click or drag along a horizontal
// bar to seek" gesture, factored out of ScrubBar so a second bar-shaped
// seek surface can share it exactly rather than carrying its own copy of
// the arithmetic — which is precisely what the enhance-subtitles item's
// stage 4 asks for: the waveform (waveform.tsx) "reus[es] ScrubBar's
// timeAt and pointer-capture handling so click and drag behave
// identically on both."
//
// Two tiers, exactly as ScrubBar's own doc comment below describes:
// `dragTime` tracks the pointer on every move for the visible fill/
// handle, unthrottled, and the committed seek (onSeek) fires once on
// release. onScrubStart/onScrub/onScrubEnd are the optional live-seek
// tier, throttled to one call per animation frame; omitting them is free,
// which is what lets callers that only need click/drag-to-seek (the
// chapter editor, the thumbnail-crop picker) pass none of them.
// A press this close to the handle's centre (px) grabs the handle rather
// than seeking to the pointer; a little over the ball's radius.
const GRAB_SLOP_PX = 10;

export function useScrubDrag(
  ref: React.RefObject<HTMLElement | null>,
  duration: number,
  {
    onSeek,
    onScrubStart,
    onScrub,
    onScrubEnd,
    window: view,
  }: {
    onSeek: (t: number) => void;
    onScrubStart?: () => void;
    onScrub?: (t: number) => void;
    onScrubEnd?: () => void;
    // The span of time the bar's width represents, for a surface that
    // shows only part of the file (the zoomed waveform lane). Omitted —
    // every other caller — the bar spans the whole file, 0..duration.
    window?: { start: number; end: number };
  }
) {
  const [dragTime, setDragTime] = useState<number | null>(null);
  const rafRef = useRef<number | null>(null);
  const pendingRef = useRef<number | null>(null);
  const scrubbingRef = useRef(false);
  // How far off the handle's centre the press landed, when it landed on
  // the handle: subtracted from every later position so grabbing the
  // ball never jumps the playhead by the few pixels between the pointer
  // and its centre. Zero for a press anywhere else, which seeks there.
  const grabRef = useRef(0);

  const scheduleScrub = (t: number) => {
    pendingRef.current = t;
    if (rafRef.current !== null) return;
    rafRef.current = requestAnimationFrame(() => {
      rafRef.current = null;
      const p = pendingRef.current;
      pendingRef.current = null;
      if (p !== null) onScrub?.(p);
    });
  };
  const cancelScrub = () => {
    if (rafRef.current !== null) cancelAnimationFrame(rafRef.current);
    rafRef.current = null;
    pendingRef.current = null;
  };
  // A queue step remounts Player (it's keyed by file id) mid-drag; without
  // this an orphaned rAF fires onScrub against whatever replaced it.
  useEffect(() => cancelScrub, []);

  const timeAt = (clientX: number) => {
    const el = ref.current;
    if (!el || duration <= 0) return 0;
    const r = el.getBoundingClientRect();
    const frac = Math.min(1, Math.max(0, (clientX - r.left) / r.width));
    if (view) return view.start + frac * (view.end - view.start);
    return frac * duration;
  };

  return {
    dragTime,
    timeAt,
    onPointerDown: (e: React.PointerEvent) => {
      if (duration <= 0) return;
      // Without this a press is also a mousedown, which starts a text
      // selection; dragging that selection becomes a native drag-and-drop
      // of the transport's text (the ghost "20s 20s 4:54" image) instead
      // of a scrub. Nothing here listens for the click it would cancel —
      // the seek commits on pointerup.
      e.preventDefault();
      e.currentTarget.setPointerCapture(e.pointerId);
      scrubbingRef.current = false;
      grabRef.current = 0;
      const handle = ref.current?.querySelector<HTMLElement>(".scrub-handle");
      if (handle) {
        const h = handle.getBoundingClientRect();
        const off = e.clientX - (h.left + h.width / 2);
        if (Math.abs(off) <= GRAB_SLOP_PX) grabRef.current = off;
      }
      setDragTime(timeAt(e.clientX - grabRef.current));
    },
    onPointerMove: (e: React.PointerEvent) => {
      if (dragTime === null) return;
      const t = timeAt(e.clientX - grabRef.current);
      setDragTime(t);
      if (!scrubbingRef.current) {
        scrubbingRef.current = true;
        onScrubStart?.();
      }
      scheduleScrub(t);
    },
    onPointerUp: (e: React.PointerEvent) => {
      if (dragTime === null) return;
      const t = timeAt(e.clientX - grabRef.current);
      setDragTime(null);
      cancelScrub();
      onSeek(t);
      if (scrubbingRef.current) {
        scrubbingRef.current = false;
        onScrubEnd?.();
      }
    },
    onPointerCancel: () => {
      setDragTime(null);
      cancelScrub();
      if (scrubbingRef.current) {
        scrubbingRef.current = false;
        onScrubEnd?.();
      }
    },
  };
}

// ScrubBar is the one scrub bar: position, chapter ticks, click and drag.
// Shared with the chapter editor, which needs identical dragging and used
// to carry its own copy of the click-to-seek arithmetic.
//
// Two tiers. `dragTime` (the fill/handle you see) tracks the pointer on
// every move, unthrottled — a click or drag always looks instant. The
// actual seek is a separate, optional tier: a plain click still reports
// one seek on release (via onSeek, as always — two reasons, both in
// playback.ts: a seek arms a 1500ms stall check, and `position()`, what
// the ±20s buttons measure from, tracks the last *requested* position, so
// a burst of seeks is both wasteful and a way to end up skipping from
// somewhere the user never chose). A real drag additionally engages
// onScrubStart/onScrub/onScrubEnd, letting a caller (Player, in direct-
// play mode only) live-seek the video as the pointer moves, throttled to
// once per animation frame. These three are no-ops when omitted, so the
// chapter editor and the thumbnail-crop picker — which pass only onSeek —
// are unaffected. Engaging them only on an actual pointer move (not on
// pointerdown) means a plain click never calls them at all.
export type ScrubBarProps = {
  duration: number;
  currentTime: number;
  // Downloaded ranges, as [start, end] pairs — see Player.syncBuffered.
  //
  // Without this the bar showed only the playhead, which on a fast link
  // nobody notices and on a slow one is the difference between "this is
  // broken" and "this is filling, wait". Found on a real slow link: a
  // 4K file spun for ~30s before settling, and the player offered no way
  // to tell that from a failure. It is also the honest picture under the
  // transcode fallback, where the buffer is a few segments produced just
  // ahead of the playhead rather than a long download.
  buffered?: [number, number][];
  chapters?: Chapter[];
  activeIndex?: number;
  // The video cutter's in/out selection — [start, end] in seconds — drawn
  // as a highlighted band distinct from playback progress. Nobody else
  // passes this; a no-op when omitted, same convention as buffered/
  // chapters/activeIndex.
  markRange?: [number, number];
  // Shows the playhead handle at rest, not only on hover/drag. The
  // default (off) is the main player's own deliberate choice — a bar at
  // rest should read as a plain timeline, not a widget — but on an
  // editing surface the whole point is knowing exactly where you are, so
  // the video cutter (and this stage's fix — the handle used to be
  // invisible except while actively hovering, which read as "there's no
  // playhead at all") turns it on. ChapterEditor/ThumbnailPicker opt in
  // too, so the three editors stay in lockstep rather than one being the
  // odd one out.
  alwaysShowHandle?: boolean;
  onSeek: (t: number) => void;
  // Live-scrub hooks — see the class comment above. Optional; a caller
  // that only needs click/drag-to-seek-on-release passes none of them.
  onScrubStart?: () => void;
  onScrub?: (t: number) => void;
  onScrubEnd?: () => void;
  // The subtitle editor's retiming gesture (enhance-subtitles item, stage
  // 4): a selected cue's [start, end], rendered as two draggable handles
  // in addition to markRange's dimming (point the same pair at both props
  // — one mechanism draws the span, the other makes its edges movable,
  // rather than a second span mechanism of its own). Omitted, no handles
  // are drawn; every other caller is unaffected.
  editHandles?: [number, number];
  onEditHandles?: (range: [number, number]) => void;
  // The span of the file this bar's width represents — the zoomed
  // timeline (waveform.tsx) hands both its bars the same window so the
  // playhead lines up on each. Omitted, the bar spans the whole file and
  // every position below is what it always was.
  window?: { start: number; end: number };
};

export function ScrubBar({
  duration,
  currentTime,
  buffered = [],
  chapters = [],
  activeIndex = -1,
  markRange,
  alwaysShowHandle = false,
  onSeek,
  onScrubStart,
  onScrub,
  onScrubEnd,
  editHandles,
  onEditHandles,
  window: view,
}: ScrubBarProps) {
  const barRef = useRef<HTMLDivElement>(null);
  const { dragTime, timeAt, ...dragHandlers } = useScrubDrag(barRef, duration, {
    onSeek,
    onScrubStart,
    onScrub,
    onScrubEnd,
    window: view,
  });

  // Every mark on the bar is placed through this one mapping. A point
  // outside the window is not drawn (the bar has no overflow clip — the
  // handle overhangs it on purpose), a range is clamped to the bar.
  const winStart = view ? view.start : 0;
  const winSpan = view ? view.end - view.start : duration;
  const pos = (t: number) => (winSpan > 0 ? ((t - winStart) / winSpan) * 100 : 0);
  const inView = (t: number) => {
    const p = pos(t);
    return p >= 0 && p <= 100;
  };
  const clampPct = (p: number) => Math.min(100, Math.max(0, p));

  // Dragging one of the two edit handles (start/end). A separate, simpler
  // gesture than the bar's own seek-drag: no live-scrub tier, no
  // committed-vs-live split — the range prop just tracks the pointer
  // directly, since there is nothing to distinguish "in progress" from
  // "settled" the way a seek's onSeek-on-release does. minGap keeps a cue
  // from being dragged to zero width or past its other edge.
  const [draggingHandle, setDraggingHandle] = useState<"start" | "end" | null>(null);
  const minGap = 0.05;
  const onHandleMove = (e: React.PointerEvent) => {
    if (!draggingHandle || !editHandles || !onEditHandles) return;
    const t = timeAt(e.clientX);
    const [s, en] = editHandles;
    if (draggingHandle === "start") onEditHandles([Math.min(t, en - minGap), en]);
    else onEditHandles([s, Math.max(t, s + minGap)]);
  };
  const onHandleUp = (e: React.PointerEvent) => {
    if (!draggingHandle) return;
    e.currentTarget.releasePointerCapture?.(e.pointerId);
    setDraggingHandle(null);
  };

  const shown = dragTime ?? currentTime;
  const pct = duration > 0 ? clampPct(pos(shown)) : 0;

  return (
    <div
      ref={barRef}
      className={
        "chapter-bar" +
        (dragTime !== null ? " dragging" : "") +
        (alwaysShowHandle ? " always-show-handle" : "")
      }
      title="Click or drag to seek"
      {...dragHandlers}
    >
      {/* Behind the fill and the ticks: this is background, not a
          control, and it must never obscure the playhead. */}
      {duration > 0 &&
        buffered.map(([from, to], i) => {
          const l = clampPct(pos(from));
          const r = clampPct(pos(to));
          return r > l ? (
            <div key={i} className="chapter-bar-buffered" style={{ left: `${l}%`, width: `${r - l}%` }} />
          ) : null;
        })}
      <div className="chapter-bar-fill" style={{ width: `${pct}%` }} />
      {/* The video cutter's kept range: rather than tinting the kept
          portion (indistinguishable from the bar's own background at any
          reasonable opacity, and invisible by construction the moment the
          range covers the whole bar — its default state), darken what
          will be *discarded* on either side. High contrast regardless of
          how large or small the kept range is, and it reads correctly
          from the very first render (in=0, out=duration draws no overlay
          at all, matching "nothing cut yet"). */}
      {duration > 0 && markRange && pos(markRange[0]) > 1e-6 && (
        <div className="chapter-bar-trimmed" style={{ left: 0, width: `${clampPct(pos(markRange[0]))}%` }} />
      )}
      {duration > 0 && markRange && pos(markRange[1]) < 100 - 1e-6 && (
        <div
          className="chapter-bar-trimmed"
          style={{
            left: `${clampPct(pos(markRange[1]))}%`,
            width: `${100 - clampPct(pos(markRange[1]))}%`,
          }}
        />
      )}
      {duration > 0 &&
        chapters.map((c, i) =>
          inView(c.start) ? (
            <span
              key={i}
              className={"chapter-tick" + (i === activeIndex ? " active" : "")}
              style={{ left: `${pos(c.start)}%` }}
              title={c.title ?? ""}
            />
          ) : null
        )}
      <span className="scrub-handle" style={{ left: `${pct}%` }} />
      {/* The subtitle editor's two retiming handles — drawn over
          markRange's dimming, which the caller points at the same
          [start, end] pair (see the prop comment above). Each handle
          captures its own pointer, independent of the bar's own seek-
          drag, so grabbing an edge never also fires a seek. */}
      {duration > 0 && editHandles && onEditHandles && (
        <>
          {inView(editHandles[0]) && (
            <span
              className="chapter-bar-handle chapter-bar-handle-start"
              style={{ left: `${pos(editHandles[0])}%` }}
              title="Drag to change the cue's start"
              onPointerDown={(e) => {
                e.stopPropagation();
                e.currentTarget.setPointerCapture(e.pointerId);
                setDraggingHandle("start");
              }}
              onPointerMove={onHandleMove}
              onPointerUp={onHandleUp}
              onPointerCancel={onHandleUp}
            />
          )}
          {inView(editHandles[1]) && (
            <span
              className="chapter-bar-handle chapter-bar-handle-end"
              style={{ left: `${pos(editHandles[1])}%` }}
              title="Drag to change the cue's end"
              onPointerDown={(e) => {
                e.stopPropagation();
                e.currentTarget.setPointerCapture(e.pointerId);
                setDraggingHandle("end");
              }}
              onPointerMove={onHandleMove}
              onPointerUp={onHandleUp}
              onPointerCancel={onHandleUp}
            />
          )}
        </>
      )}
    </div>
  );
}

// PlayerHandle is what an owner outside the player needs to drive it: the
// Chapters tab seeks, and the media element it seeks lives in here.
export interface PlayerHandle {
  seek: (t: number) => void;
  // Where playback is, for an owner about to remount the player.
  position: () => PlayerPosition | undefined;
}

export interface PlayerPosition {
  time: number;
  playing: boolean;
}

export const Player = forwardRef<
  PlayerHandle,
  {
    file: MediaFile;
    // A second player (or a modal) must not react to the same space/arrow
    // press — the guard InlineRating established. Defaults on, so the
    // media view keeps the bindings it has always had.
    keysEnabled?: boolean;
    autoPlay?: boolean;
    // Where to pick up, when this player replaces one of the same file whose
    // bytes changed. Read once, at mount; its `playing` overrides autoPlay.
    resume?: PlayerPosition;
    onEnded?: () => void;
    // Reports the playhead so an owner can track the active chapter.
    // Wire it only when something is actually watching: it fires several
    // times a second, and every listener re-renders with it.
    onTime?: (t: number) => void;
    // Fullscreen is owned by the view, because the element it expands has
    // to outlive this component (see useFullscreen). The button still
    // belongs with the rest of the transport, hence the pair of props.
    isFullscreen?: boolean;
    onToggleFullscreen?: () => void;
  }
>(function Player(
  {
    file,
    keysEnabled = true,
    autoPlay: autoPlayProp = false,
    resume,
    onEnded,
    onTime,
    isFullscreen = false,
    onToggleFullscreen,
  },
  handleRef
) {
  const ref = useRef<HTMLVideoElement>(null);
  const [resumed] = useState(resume);
  const autoPlay = resumed ? resumed.playing : autoPlayProp;
  const resumePending = useRef(!!resumed);

  // --- zoom --------------------------------------------------------------
  // The photo viewer's zoom/pan (zoom.tsx), applied to the <video> element
  // itself. The element keeps its normal layout at fit and letterboxes
  // (object-fit is contain for video), so the zoomable picture is the
  // contain-fitted rect inside the element's box, not the box: fit is then
  // always 1, and clamping keeps the picture, not the black bars, covering
  // the viewport. Player is keyed by file id, so a queue step starts at fit
  // with no extra code.
  const viewportRef = useRef<HTMLDivElement>(null);
  const [vid, setVid] = useState<Size>(ZERO);
  const readVid = (v: HTMLVideoElement) => {
    if (v.videoWidth && v.videoHeight && (v.videoWidth !== vid.w || v.videoHeight !== vid.h)) {
      setVid({ w: v.videoWidth, h: v.videoHeight });
    }
  };
  const natOf = useCallback(
    (box: Size): Size => {
      if (!vid.w || !box.w || !box.h) return ZERO;
      const s = Math.min(box.w / vid.w, box.h / vid.h);
      return { w: vid.w * s, h: vid.h * s };
    },
    [vid.w, vid.h]
  );
  // 8x fit, whatever the source — a phone-camera "8x", so a 1x clip can be
  // magnified like a telephoto one, and a 4K frame on a 1440p screen has
  // room past its own 1:1 (about 2.6x there). Never less than 1:1 of the
  // stream, so a very high-resolution video in a small window can still
  // reach its native pixels. Unlike the photo's ceiling this does not risk
  // a giant raster layer: the compositor scales the decoded frame as a
  // texture rather than repainting it at the zoomed size.
  const zoomCeiling = useCallback(
    (f: number, n: Size) => Math.max(f * VIDEO_MAX_ZOOM, n.w ? vid.w / n.w : 1),
    [vid.w]
  );
  const z = useZoomPan({ id: file.id, boxRef: viewportRef, nat: natOf, ceiling: zoomCeiling, wheelAtFit: false });
  const zoomNat = natOf(z.box);
  const videoTransform =
    z.zoomed && z.geom
      ? (() => {
          // geom places the picture; the element carries the letterbox
          // offset around it, scaled with it.
          const ox = (z.box.w - zoomNat.w) / 2;
          const oy = (z.box.h - zoomNat.h) / 2;
          const g = z.geom;
          return `translate(${g.tx - g.scale * ox}px, ${g.ty - g.scale * oy}px) scale(${g.scale})`;
        })()
      : undefined;
  const minimapRef = useRef<HTMLCanvasElement>(null);

  const chapters = file.chapters ?? [];
  const hasChapters = chapters.length > 0;
  // Bitmap tracks (PGS, VobSub, …) are excluded entirely: the player has
  // no way to render one, and the subtitles endpoint 415s if asked
  // (finding 3). bitmap is the server's own classification, read as-is —
  // never re-derived from codec here.
  const subs = (file.subtitles ?? []).filter((t) => !t.bitmap);
  const hasSubtitles = subs.length > 0;
  // Same persistence as volume/rate: a viewer who has never touched the
  // control gets loadSubtitlesOn's default of off (never a surprise on
  // the first file with a track), but one who has turned captions on
  // keeps them on across files and sessions, the way a real player's
  // "always show captions" setting behaves.
  const [subtitlesOn, setSubtitlesOn] = useState(loadSubtitlesOn);
  const [subtitleTrack, setSubtitleTrack] = useState(() => defaultSubtitleTrack(subs));
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState(file.duration ?? 0);
  const [paused, setPaused] = useState(!autoPlay);
  const [buffering, setBuffering] = useState(false);
  // The downloaded ranges behind the scrub bar. Held as plain pairs
  // rather than the live TimeRanges object, which is a snapshot the
  // browser mutates underneath a render.
  const [buffered, setBuffered] = useState<[number, number][]>([]);
  const [rate, setRate] = useState(loadRate);
  const vol = useVolume(ref);
  // Live-scrub state: whether a direct-mode drag is currently live-seeking
  // (suppresses the buffering spinner), whether playback should resume
  // when it ends, and whether *this* gesture engaged live mode at all —
  // checked by handleScrub/handleScrubEnd instead of re-reading
  // fallback.mode, so a mode change mid-gesture can't strand either flag.
  const [scrubbing, setScrubbing] = useState(false);
  const wasPlayingRef = useRef(false);
  const activeScrubRef = useRef(false);

  // Fixed for this player, which is keyed by file id and rotation: the
  // version moves on every write (a rating included), and a new src restarts playback.
  const [streamURL] = useState(() => api.streamURL(file.id, mediaVersion(file)));

  // The transcode fallback for a file this browser cannot play. It does
  // nothing at all until a failure — no request, no hls.js download — so
  // every browser that direct-plays is unaffected by its presence. There
  // used to be a warning here instead, shown up front whenever the file
  // was HEVC and the browser did not advertise HEVC support; it is gone,
  // because the survey found Firefox on Apple Silicon direct-plays HEVC
  // in hardware, so the warning fired on thousands of files that play,
  // and its advice (switch browsers) is now the wrong answer anyway.
  // Codec identity is not evidence; a failure is.
  const fallback = useHlsFallback({
    videoRef: ref,
    directURL: streamURL,
    playlistURL: api.hlsURL(file.id),
    // No duration means the server has no timeline to segment against and
    // answers 409. Nothing to fall back to, so do not try.
    enabled: (file.duration ?? 0) > 0,
    playing: !paused,
    // What the index says the *file* holds. The check compares that with
    // what this browser actually got — a file that plays silently is a
    // failure no other trigger can see, because it is not a failure to
    // play. Found on an h264 + PCM .MOV in Firefox.
    expectsAudio: !!file.audio_codec,
    // The same comparison for the picture: an MPEG-4 Part 2 file plays
    // its audio with no picture in Firefox and Chromium, and no error.
    expectsVideo: !!file.video_codec,
  });
  // Under MSE the buffer is hls.js's, not the browser's — see the hook.
  const recovery = useVideoRecovery(fallback.mode === "mse");

  const activeIndex = useMemo(
    () => activeChapterIndex(chapters, currentTime),
    [chapters, currentTime]
  );

  // Latest values for the (bound-once) keyboard handler to read without
  // re-binding on every timeupdate.
  const live = useRef({ currentTime, activeIndex });
  live.current = { currentTime, activeIndex };

  // Every seek goes through recovery.seek — never `v.currentTime = t`.
  // playback.ts measures relative skips from the last *requested*
  // position, so a seek that bypasses it leaves the ±20s buttons counting
  // from somewhere the viewer has already left. Updating currentTime here
  // too keeps the bar from snapping back to the old position for the
  // frame before the first timeupdate lands.
  // handleScrub below is the one deliberate exception: a live-scrub's
  // intermediate positions during a drag, never the committed seek. It's
  // fine to bypass recovery there — onTimeUpdate still fires for a raw
  // `currentTime` assignment, so buffered/noteTime track it for free — and
  // the final onSeek() on release re-arms recovery's watchdog regardless.
  // Reading `buffered` is cheap; re-rendering for an unchanged value is
  // not, and this is wired to events that fire several times a second.
  // So the state is only replaced when the ranges actually differ.
  const syncBuffered = (v: HTMLVideoElement) => {
    const next: [number, number][] = [];
    for (let i = 0; i < v.buffered.length; i++) {
      next.push([v.buffered.start(i), v.buffered.end(i)]);
    }
    setBuffered((prev) =>
      prev.length === next.length &&
      prev.every((r, i) => r[0] === next[i][0] && r[1] === next[i][1])
        ? prev
        : next
    );
  };

  const seekTo = (t: number) => {
    const v = ref.current;
    if (!v) return;
    recovery.seek(v, t);
    setCurrentTime(Math.max(0, t));
  };

  // Live scrubbing: only worth it in direct-play mode, where a seek is a
  // cheap range request on the original file. Under the HLS/MSE fallback
  // a seek can make the server restart a live transcode at the new
  // offset, so a per-pointer-move seek there would hammer it — that path
  // keeps today's single-seek-on-release behavior untouched.
  //
  // fallback.mode is checked once, at drag start, into activeScrubRef
  // rather than re-read live in handleScrub/handleScrubEnd: if it flipped
  // mid-gesture (it can't in practice — the fallback's engage effects are
  // all gated on `playing`, and pausing for the drag clears that — but
  // there's no reason to depend on that timing), a conditionally-wired
  // prop could vanish mid-drag and strand onScrubEnd unfired, leaving the
  // video paused forever. Keying off the ref instead makes all three
  // handlers safe to wire unconditionally.
  const handleScrubStart = () => {
    if (fallback.mode !== "direct") return;
    activeScrubRef.current = true;
    const v = ref.current;
    wasPlayingRef.current = !!v && !v.paused;
    v?.pause();
    setScrubbing(true);
  };
  const handleScrub = (t: number) => {
    if (!activeScrubRef.current) return;
    const v = ref.current;
    if (!v) return;
    v.currentTime = Math.max(0, t);
  };
  const handleScrubEnd = () => {
    if (!activeScrubRef.current) return;
    activeScrubRef.current = false;
    setScrubbing(false);
    if (wasPlayingRef.current) void ref.current?.play();
    wasPlayingRef.current = false;
  };

  const skip = (delta: number) => {
    const v = ref.current;
    if (v) seekTo(recovery.position(v) + delta);
  };
  const seekChapter = (i: number) => {
    if (i < 0 || i >= chapters.length) return;
    seekTo(chapters[i].start);
    void ref.current?.play();
  };
  const prevChapter = () => {
    const { currentTime: now, activeIndex: idx } = live.current;
    if (idx < 0) return seekChapter(0);
    // Restart the current chapter if we're more than 3s into it.
    seekChapter(now - chapters[idx].start > 3 ? idx : idx - 1);
  };
  const nextChapter = () => seekChapter(live.current.activeIndex + 1);

  const togglePlay = () => {
    const v = ref.current;
    if (!v) return;
    v.paused ? void v.play() : v.pause();
  };
  // The Chapters tab renders outside this component, so seeking from it
  // has to reach back in. Seek *and* play, which is what clicking a
  // chapter row has always done. No dependency array: useVideoRecovery
  // hands back a fresh object each render, so a memoized handle would
  // seek through a stale one.
  useImperativeHandle(handleRef, () => ({
    seek: (t: number) => {
      seekTo(t);
      void ref.current?.play();
    },
    position: () => {
      const v = ref.current;
      return v ? { time: recovery.position(v), playing: !v.paused && !v.ended } : undefined;
    },
  }));

  // Rate is an element property, not an attribute, so it is applied here
  // rather than in JSX. defaultPlaybackRate too: a reload (which
  // playback.ts can trigger) resets playbackRate to it. Volume is handled
  // the same way inside useVolume.
  useEffect(() => {
    const v = ref.current;
    if (!v) return;
    v.playbackRate = rate;
    v.defaultPlaybackRate = rate;
  }, [rate]);

  // TextTrack.mode is a live element property, not something JSX's <track>
  // props can express (there is no "showing" attribute) — the same reason
  // rate is applied imperatively above rather than in JSX.
  useEffect(() => {
    const v = ref.current;
    if (!v) return;
    for (let i = 0; i < v.textTracks.length; i++) {
      // "hidden" while zoomed: native cues render inside the <video> box,
      // so they would scale with the zoom and slide off-screen with a pan.
      v.textTracks[i].mode =
        subtitlesOn && i === subtitleTrack ? (z.zoomed ? "hidden" : "showing") : "disabled";
    }
  }, [subtitlesOn, subtitleTrack, subs.length, z.zoomed]);

  // The minimap's picture is the current frame, painted into a canvas: when
  // zoom starts, after every seek and pause, and twice a second while
  // playing — enough to follow the action without decoding work of its own.
  useEffect(() => {
    const v = ref.current;
    if (!z.zoomed || !v) return;
    const paint = () => {
      const c = minimapRef.current;
      const ctx = c?.getContext("2d");
      if (!c || !ctx || !v.videoWidth) return;
      try {
        ctx.drawImage(v, 0, 0, c.width, c.height);
      } catch {
        // A frame that cannot be drawn yet (no data) leaves the last one.
      }
    };
    paint();
    const timer = window.setInterval(() => {
      if (!v.paused) paint();
    }, 500);
    v.addEventListener("seeked", paint);
    v.addEventListener("pause", paint);
    return () => {
      window.clearInterval(timer);
      v.removeEventListener("seeked", paint);
      v.removeEventListener("pause", paint);
    };
  }, [z.zoomed]);

  useEffect(() => {
    if (!keysEnabled) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.target instanceof HTMLInputElement || e.target instanceof HTMLTextAreaElement)
        return;
      // Shift+arrows jump by chapter (or ±1 min without chapters). These
      // were originally chosen to avoid fighting the native controls'
      // ±5s arrow seek; that reason is gone with the native controls, but
      // the bindings stay because they are what people learned.
      if (e.key === "ArrowLeft" && e.shiftKey) {
        e.preventDefault();
        hasChapters ? prevChapter() : skip(-MINUTE_SECONDS);
      } else if (e.key === "ArrowRight" && e.shiftKey) {
        e.preventDefault();
        hasChapters ? nextChapter() : skip(MINUTE_SECONDS);
      } else if (e.key === "ArrowLeft") skip(-SKIP_SECONDS);
      else if (e.key === "ArrowRight") skip(SKIP_SECONDS);
      else if (e.key === "[") prevChapter();
      else if (e.key === "]") nextChapter();
      else if (e.key === "m") vol.toggleMute();
      else if (e.key === "c" && hasSubtitles) {
        setSubtitlesOn((on) => {
          localStorage.setItem(SUBTITLE_KEY, on ? "0" : "1");
          return !on;
        });
      } else if (e.key === "f") onToggleFullscreen?.();
      // Zoom in/out. Not 0 for fit, as the photo viewer has: the rating
      // control already owns 0–5 on this page.
      else if (e.key === "+" || e.key === "=") z.zoomBy(ZOOM_STEP);
      else if (e.key === "-" || e.key === "_") z.zoomBy(1 / ZOOM_STEP);
      else if (e.key === " ") {
        e.preventDefault();
        togglePlay();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [keysEnabled]);

  const canPip = typeof document !== "undefined" && document.pictureInPictureEnabled;
  const togglePip = () => {
    const v = ref.current;
    if (!v) return;
    if (document.pictureInPictureElement) void document.exitPictureInPicture();
    else void v.requestPictureInPicture().catch(() => {});
  };

  return (
    <>
      <div className="player-stage">
        {/* The zoom viewport: clips the transformed video, hosts the zoom
            column and minimap, and takes over the click-to-play the video
            used to carry — once zoomed, a pan captures the pointer, so the
            release lands here, and a press that panned must not also
            toggle playback. The HUD stays outside, never transformed. */}
        <div
          ref={viewportRef}
          className={"video-viewport" + (z.zoomed ? " zoomed" : "")}
          style={{ touchAction: z.zoomed ? "none" : undefined }}
          {...z.handlers}
          onClick={(e) => {
            if ((e.target as Element).closest("button, .photo-minimap")) return;
            if (z.wasDrag()) return;
            togglePlay();
          }}
        >
          <video
            ref={ref}
            style={videoTransform ? { transform: videoTransform, transformOrigin: "0 0" } : undefined}
            src={fallback.src}
            poster={hasNoPicture(file) ? undefined : api.thumbURL(file.id, mediaVersion(file))}
            autoPlay={autoPlay}
            preload="metadata"
            // Clicking the picture toggles playback (what the native controls
            // did) — handled on .video-viewport above, so a zoomed pan can
            // be told apart from a click.
            onResize={(e) => readVid(e.currentTarget)}
            onPlay={() => setPaused(false)}
            onPause={() => setPaused(true)}
            onProgress={(e) => {
              fallback.onProgress();
              syncBuffered(e.currentTarget);
            }}
            // progress alone is not enough: the browser evicts from the
            // buffer as playback moves, and a seek rewrites the ranges
            // without downloading anything new.
            onSeeked={(e) => syncBuffered(e.currentTarget)}
            onWaiting={() => setBuffering(true)}
            onPlaying={() => setBuffering(false)}
            onCanPlay={() => setBuffering(false)}
            onTimeUpdate={(e) => {
              setCurrentTime(e.currentTarget.currentTime);
              syncBuffered(e.currentTarget);
              recovery.noteTime(e.currentTarget.currentTime);
              onTime?.(e.currentTarget.currentTime);
            }}
            onLoadStart={recovery.onLoadStart}
            onLoadedMetadata={(e) => {
              readVid(e.currentTarget);
              setDuration(e.currentTarget.duration || file.duration || 0);
              e.currentTarget.playbackRate = rate;
              vol.apply();
              // Order matters: recovery puts the playhead back after the
              // source is swapped for the fallback's, and only then is
              // resuming playback the right thing to do.
              recovery.recoverOnLoadedMetadata(e.currentTarget);
              fallback.onLoadedMetadata(e.currentTarget);
              if (resumePending.current && resumed) {
                resumePending.current = false;
                if (resumed.time > 0) seekTo(resumed.time);
              }
              syncBuffered(e.currentTarget);
            }}
            onEnded={(e) => {
              if (!fallback.onEnded(e.currentTarget)) onEnded?.();
            }}
            // MediaError.code decides what happened and whether a
            // transcode can help; it used to be ignored and every failure
            // was blamed on HEVC.
            onError={(e) => fallback.onError(e.currentTarget)}
          >
            {/* One <track> per persisted subtitle track, independent of
                fallback.src's direct/native-HLS/MSE swap — a <track>'s own
                src is never muxed into the video stream, so it is
                unaffected by which of the three fallback.src is pointing
                at right now. mode is set imperatively above (there is no
                JSX prop for it); default={false} here since the effect is
                the one source of truth. */}
            {subs.map((t, i) => (
              <track
                key={t.index}
                kind="subtitles"
                src={api.subtitlesURL(file.id, t.index, "vtt")}
                srcLang={t.language || "und"}
                label={subtitleLabel(t, i)}
              />
            ))}
          </video>
          {zoomNat.w > 0 && (
            <ZoomControls zoomed={z.zoomed} atMax={z.atMax} onFit={z.reset} onZoom={z.zoomBy} />
          )}
          {z.zoomed && z.geom && zoomNat.w > 0 && (
            <Minimap geom={z.geom} box={z.box} nat={zoomNat} onCentre={z.centreOn}>
              <canvas ref={minimapRef} {...minimapSize(zoomNat)} />
            </Minimap>
          )}
        </div>
        {/* Suppressed mid-scrub: onWaiting/onPlaying fire many times a
            second during a live drag, and none of those blips are a real
            "loading, wait" signal worth flashing — holding the last frame
            is the graceful-degradation story here, same as elsewhere. */}
        {buffering && !scrubbing && <div className="player-spinner" aria-label="Buffering" />}
        {/* The HUD is the whole transport, and it lives inside the stage
            so that fullscreen — requested on the frame around it — keeps
            every control reachable. */}
        <div className="player-hud">
          <ScrubBar
            duration={duration}
            currentTime={currentTime}
            buffered={buffered}
            chapters={chapters}
            activeIndex={activeIndex}
            onSeek={seekTo}
            onScrubStart={handleScrubStart}
            onScrub={handleScrub}
            onScrubEnd={handleScrubEnd}
          />
          {/* Three groups on a 1fr|auto|1fr grid, so the buttons stay
              truly centred whatever the side groups measure: the time on
              the left, the transport in the middle ordered backward-to-
              forward around play (chapter ⏮, −20s, ▶, +20s, chapter ⏭),
              and the settings on the right. */}
          <div className="player-transport hud-transport">
            <div className="hud-left">
              {/* chapterTime, not formatDuration: it renders 0 as "0:00"
                  rather than the empty string, so the playhead does not
                  blank out at the start of a file. */}
              <span className="player-time">
                <span className="pt-now">{chapterTime(currentTime)}</span>
                <span className="pt-sep">/</span>
                <span className="pt-total">{chapterTime(duration)}</span>
              </span>
            </div>
            <div className="hud-center">
              {hasChapters && (
                <button onClick={prevChapter} title="Previous chapter ([ or shift+←)">
                  ⏮
                </button>
              )}
              <button onClick={() => skip(-SKIP_SECONDS)} title={`Back ${SKIP_SECONDS}s (←)`}>
                ⟲ {SKIP_SECONDS}s
              </button>
              <button onClick={togglePlay} title={paused ? "Play (space)" : "Pause (space)"}>
                {paused ? "▶" : "⏸"}
              </button>
              <button onClick={() => skip(SKIP_SECONDS)} title={`Forward ${SKIP_SECONDS}s (→)`}>
                {SKIP_SECONDS}s ⟳
              </button>
              {hasChapters && (
                <button onClick={nextChapter} title="Next chapter (] or shift+→)">
                  ⏭
                </button>
              )}
            </div>
            <div className="hud-right">
              <select
                className="rate-select"
                value={rate}
                title="Playback speed"
                onChange={(e) => {
                  const n = Number(e.target.value);
                  setRate(n);
                  localStorage.setItem(RATE_KEY, String(n));
                }}
              >
                {RATES.map((r) => (
                  <option key={r} value={r}>
                    {r}×
                  </option>
                ))}
              </select>
              {/* Hidden entirely with no tracks — the same posture the
                  chapter buttons above take with hasChapters. A single
                  track is a plain toggle; more than one gets a picker,
                  mirroring rate-select's own markup. */}
              {hasSubtitles && subs.length === 1 && (
                <button
                  className={subtitlesOn ? "primary" : undefined}
                  onClick={() => {
                    const on = !subtitlesOn;
                    setSubtitlesOn(on);
                    localStorage.setItem(SUBTITLE_KEY, on ? "1" : "0");
                  }}
                  title="Subtitles (c)"
                >
                  CC
                </button>
              )}
              {hasSubtitles && subs.length > 1 && (
                <select
                  className="subtitle-select"
                  value={subtitlesOn ? subtitleTrack : "off"}
                  title="Subtitles"
                  onChange={(e) => {
                    const v = e.target.value;
                    const on = v !== "off";
                    setSubtitlesOn(on);
                    localStorage.setItem(SUBTITLE_KEY, on ? "1" : "0");
                    if (on) setSubtitleTrack(Number(v));
                  }}
                >
                  <option value="off">Subtitles off</option>
                  {subs.map((t, i) => (
                    <option key={t.index} value={t.index}>
                      {subtitleLabel(t, i)}
                    </option>
                  ))}
                </select>
              )}
              <VolumeControl {...vol} />
              {canPip && (
                <button onClick={togglePip} title="Picture-in-picture">
                  ⧉
                </button>
              )}
              {onToggleFullscreen && (
                <button onClick={onToggleFullscreen} title="Fullscreen (f)">
                  {isFullscreen ? "⤡" : "⤢"}
                </button>
              )}
            </div>
          </div>
        </div>
      </div>
      {/* An offer, not a warning: the file is playing, it is just losing
          the race with the connection. Nothing happens unless the viewer
          says so — the same measurement that produced this also proves an
          ordinary re-buffer looks identical for its first few seconds,
          which is why the player refuses to decide on its own. */}
      {fallback.offered && (
        <div className="codec-warning player-offer">
          <span>
            This connection is not keeping up with this file, and waiting is
            unlikely to fix it. The server can transcode it to something
            lighter — seeking still works, and the picture is capped at
            1080p.
          </span>
          <span className="player-offer-actions">
            <button onClick={fallback.acceptOffer}>Transcode it</button>
            <button onClick={fallback.dismissOffer}>Keep waiting</button>
          </span>
        </div>
      )}
      {fallback.notice && (
        <div className="codec-warning player-offer">
          <span>{fallback.notice}</span>
          {fallback.dismissNotice && (
            <span className="player-offer-actions">
              <button onClick={fallback.dismissNotice} aria-label="Dismiss" title="Dismiss">✕</button>
            </span>
          )}
        </div>
      )}
    </>
  );
});

// ChapterList is the chapter *list*, which lives in the media view's
// Chapters tab rather than under the player. A list of what is coming is
// not what you opened a player to look at, but it is worth being able to
// reach; the bar in the HUD is what stays permanently visible.
//
// `thumbs` puts a picture beside each row; the caller leaves it out when
// there is nothing to show (the library has them off, or no frame can be
// had), and the rows are then text alone. The list is mounted only while its
// tab is selected, and that is what keeps opening a file from rendering a
// picture per chapter: never mount it hidden.
export function ChapterList({
  chapters,
  activeIndex,
  thumbs,
  onSeek,
}: {
  chapters: Chapter[];
  activeIndex: number;
  thumbs?: { file: MediaFile; offset: number };
  onSeek: (t: number) => void;
}) {
  // Auto-scroll the active chapter into view as playback advances, and
  // when the tab is opened mid-playback — which should land on the
  // chapter being played, not at the top of the list.
  const activeRef = useRef<HTMLLIElement>(null);
  useEffect(() => {
    activeRef.current?.scrollIntoView({ block: "nearest" });
  }, [activeIndex]);

  return (
    <ol className={thumbs ? "chapters with-thumbs" : "chapters"}>
      {chapters.map((c, i) => (
        <li
          key={i}
          ref={i === activeIndex ? activeRef : undefined}
          className={i === activeIndex ? "active" : ""}
          onClick={() => onSeek(c.start)}
        >
          {thumbs && (
            <ChapterThumb
              id={thumbs.file.id}
              version={mediaVersion(thumbs.file)}
              t={chapterThumbTime(chapters, i, thumbs.offset, thumbs.file.duration)}
            />
          )}
          <span className="time">{chapterTime(c.start)}</span>
          <span className="ch-title">{c.title ?? ""}</span>
        </li>
      ))}
    </ol>
  );
}

// ChapterThumb is one row's picture, in a box of a fixed size so rows do not
// move as pictures arrive. Once it has failed for good the box goes too, and
// the row reads as it would without thumbnails. The chapter editor's rows use
// it too. Memoized because the list
// re-renders with the playhead, several times a second.
export const ChapterThumb = memo(function ChapterThumb({
  id,
  version,
  t,
}: {
  id: string;
  version: string;
  t: number | undefined;
}) {
  const src = api.thumbURL(id, version, t, 160);
  const [failed, setFailed] = useState<string>();
  const box = useRef<HTMLSpanElement>(null);
  const slot = useLoadSlot(box, src);
  const img = useBusyRetry(src, () => {
    setFailed(src);
    slot.settled();
  });
  if (t === undefined || failed === src) return null;
  return (
    <span className="ch-thumb" ref={box}>
      {/* loading comes before src: set after it, the fetch has already begun.
          alt is empty because the title beside it says what the row is. */}
      {slot.allowed && (
        <img
          loading="lazy"
          src={img.src}
          srcSet={`${img.src} 1x, ${img.retry(api.thumbURL(id, version, t, 320))} 2x`}
          alt=""
          draggable={false}
          onLoad={slot.settled}
          onError={img.onError}
        />
      )}
    </span>
  );
});

// AudioPlayer deliberately keeps native controls. It has no chapter bar,
// no time readout and no key bindings, so there is no second scrubber to
// be redundant with — the argument that removed them from the video does
// not apply, and removing them here would leave nothing to play with.
//
// ⚠️ **It no longer owns an element.** There is one <audio> for the whole
// app, because audio has to outlive this route, and this component is a
// *view* of it: when the shared session is on this file, the element moves
// here and you get the native controls exactly as before. When something
// else is playing, this shows what the file is and a button to take the
// transport over — the same shape the Apple client's detail screen has,
// and for the same reason.
export function AudioPlayer({
  file,
  audio,
  source,
}: {
  file: MediaFile;
  audio: AudioControl;
  // The queue this page is browsing, copied into the pop-up's session if
  // playback starts from here.
  source?: { params: SearchParams; collection?: string; index: number };
}) {
  // Only a file the scan found embedded artwork in has any (has_cover); for
  // the rest, asking /thumb only earns a 404 in the console. The onError
  // below stays as a backstop for art that has since gone, and is keyed by
  // file so a queue step to the next file starts fresh.
  const [artFailed, setArtFailed] = useState<string>();
  const hasArt = !!file.has_cover && artFailed !== file.id;
  const setHasArt = (ok: boolean) => !ok && setArtFailed(file.id);
  const isMine = audio.session?.file.id === file.id;
  const skip = (delta: number) => audio.seekBy(delta);

  // Claim the idle element so an audio page behaves exactly as it always
  // has: controls present, ready to press. `preview` refuses while
  // something is genuinely playing, which is what stops arriving on a page
  // from stealing the transport.
  useEffect(() => {
    audio.preview(file, source);
    // Only the file matters: re-running on every `source` identity would
    // fight the pop-up for the session on each render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [file.id]);

  // Tell the bar to stand down while this page is the one showing the
  // element — two mounted slots both append it, and the loser ends up with
  // an empty frame.
  useEffect(() => {
    audio.setPageHosts(isMine);
    return () => audio.setPageHosts(false);
  }, [audio, isMine]);

  if (!isMine) {
    return (
      <div className="audio-stack">
        {hasArt && (
          <img
            className="thumb"
            src={api.thumbURL(file.id, mediaVersion(file))}
            alt="cover art"
            onError={() => setHasArt(false)}
          />
        )}
        <div className="player-transport">
          <button onClick={() => audio.play(file, source)}>▶ Play</button>
          <span className="muted">Something else is playing</span>
        </div>
      </div>
    );
  }

  return (
    // One element, not three siblings, so .media-frame.audio can lay the
    // queue arrows out beside the player as a flex row. As loose siblings
    // each would have become a flex item of its own and the transport row
    // would have ended up next to the audio bar rather than under it.
    <div className="audio-stack">
      {hasArt && (
        <img
          className="thumb"
          src={api.thumbURL(file.id, mediaVersion(file))}
          alt="cover art"
          onError={() => setHasArt(false)}
        />
      )}
      {/* The shared element, moved here. */}
      <audio.Slot />
      <div className="player-transport">
        <button onClick={() => skip(-SKIP_SECONDS)}>⟲ {SKIP_SECONDS}s</button>
        <button onClick={() => skip(SKIP_SECONDS)}>{SKIP_SECONDS}s ⟳</button>
      </div>
    </div>
  );
}
