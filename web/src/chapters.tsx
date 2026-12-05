import { useEffect, useMemo, useRef, useState } from "react";
import { api, chapterTime, MediaFile, preciseTime, SessionInfo } from "./api";
import { useVideoRecovery } from "./playback";
import { activeChapterIndex, ScrubBar, useVolume, VolumeControl } from "./player";
import { EditorTitlebar, fileKind } from "./components";
import { usePaneWidth } from "./panewidth";

// Seek increments match the detail player: ←/→ skip 20s, shift+←/→ jump
// 1 min. (The editor deliberately does not skip by chapter.)
const SKIP_SECONDS = 20;
const MINUTE_SECONDS = 60;
// Placing a mark is the one job here, and chapters are stored to the
// millisecond (internal/chapterwrite writes a 1/1000s timebase), so the
// editor gets a fine step the player has no use for. `,`/`.` follow the
// frame-stepping convention from video editors.
const FINE_SECONDS = 1;

// EditChapter is one row in the editor: a start offset (seconds, set from
// the playhead) and an editable title.
interface EditChapter {
  start: number;
  title: string;
}

function toEditChapters(file: MediaFile): EditChapter[] {
  return (file.chapters ?? [])
    .map((c) => ({ start: c.start, title: c.title ?? "" }))
    .sort((a, b) => a.start - b.start);
}

// The chapter pane's width is the viewer's to set (the divider between the
// columns, usePaneWidth). Chapter titles are short, so it defaults
// narrower than the subtitle editor's cue pane and the video gets the rest.
const PANE = { storageKey: "tc-chapters-pane-w", defaultW: 480, minW: 300 };

const LOCKED_TIP =
  "Can't be removed: a video's first chapter must start at 0:00. It doesn't need a title; leave it blank or name it (e.g. Intro).";

// withZeroChapter returns the list sorted, with an untitled chapter at 0:00
// prepended when the first one starts later: MP4 cannot represent a gap
// before the first chapter and would move that chapter to 0:00 itself.
function withZeroChapter(list: EditChapter[]): EditChapter[] {
  const sorted = [...list].sort((a, b) => a.start - b.start);
  if (sorted.length === 0 || sorted[0].start < 0.001) return sorted;
  return [{ start: 0, title: "" }, ...sorted];
}

// ChapterEditor is a full-page chapter authoring view for a video: a
// large player + timeline, and a list of chapters that can be added
// (press "c" at the playhead), named, reordered-by-time, and removed.
// Save remuxes the chapters into the file (server-side) and re-syncs to
// the re-read record, so the displayed state matches what is stored.
// MP4 anchors the first chapter at 0:00 (a first mark at 10s is silently
// moved to 0 by the muxer), so the editor owns that chapter: addChapter
// and save create an untitled 0:00 chapter when none exists, and it
// cannot be removed while other chapters remain.
export function ChapterEditor({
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
  // patch it into whatever list it's already holding — see
  // ThumbnailPicker's identical prop for why this is needed on a top-level
  // route rather than a FileDetail child.
  onSaved?: (updated: MediaFile) => void;
}) {
  const [file, setFile] = useState<MediaFile>();
  const [error, setError] = useState("");
  const [chapters, setChapters] = useState<EditChapter[]>([]);
  // savedChapters is the chapter list as last loaded or successfully
  // persisted — synced only at those two points. `dirty` below compares
  // live `chapters` against it to gate the Save button, instead of a
  // hand-toggled boolean that can drift out of sync with real edits (see
  // settings.tsx's `stored`/`dirty` pattern).
  const [savedChapters, setSavedChapters] = useState<EditChapter[]>([]);
  const [duration, setDuration] = useState(0);
  const [currentTime, setCurrentTime] = useState(0);
  const [saving, setSaving] = useState(false);
  const [paused, setPaused] = useState(true);
  const videoRef = useRef<HTMLVideoElement>(null);
  const vol = useVolume(videoRef);
  const recovery = useVideoRecovery();
  const { bodyRef, bodyStyle, dividerProps } = usePaneWidth(PANE);

  useEffect(() => {
    api
      .file(id)
      .then((f) => {
        setFile(f);
        const loaded = toEditChapters(f);
        setChapters(loaded);
        setSavedChapters(loaded);
        setDuration(f.duration ?? 0);
      })
      .catch((e) => setError(String(e.message ?? e)));
  }, [id]);

  // Every seek goes through recovery.seek, never `v.currentTime = t`:
  // playback.ts measures relative skips from the last *requested*
  // position. Setting currentTime here as well keeps the bar from
  // snapping back for the frame before the first timeupdate.
  const seekTo = (t: number) => {
    const v = videoRef.current;
    if (!v) return;
    recovery.seek(v, t);
    setCurrentTime(Math.max(0, t));
  };
  const skip = (delta: number) => {
    const v = videoRef.current;
    if (v) seekTo(recovery.position(v) + delta);
  };

  // Live scrubbing (see player.tsx's Player.handleScrub for the full
  // reasoning): this editor's video is always direct-play — there is no
  // HLS/MSE fallback here, unlike Player — so unlike there, no mode check
  // is needed before pausing and live-seeking during a drag. Placing a
  // chapter mark by eye is exactly the case where seeing the frame move
  // under the pointer matters most.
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

  // addChapter inserts a chapter at the current playhead (kept sorted,
  // empty title). Duplicate exact starts are ignored. The 0:00 chapter
  // the container requires is added alongside the first real one.
  const addChapter = () => {
    const at = videoRef.current?.currentTime ?? currentTime;
    setChapters((prev) => {
      if (prev.some((c) => Math.abs(c.start - at) < 0.001)) return prev;
      return withZeroChapter([...prev, { start: at, title: "" }]);
    });
  };

  const togglePlay = () => {
    const v = videoRef.current;
    if (v) v.paused ? void v.play() : v.pause();
  };

  // Keyboard shortcuts (ignored while typing in a field):
  //   c            add a chapter at the playhead
  //   space        play/pause
  //   ←/→          seek ∓20s     shift+←/→  jump ∓1 min
  //
  // Bound in the capture phase so "c" and space fire before the focused
  // element sees them: a focused button would otherwise eat space. Both
  // preventDefault + stopPropagation, to guarantee exactly one action
  // regardless of what has focus.
  //
  // The video no longer carries native controls, so the arrows are no
  // longer cancelling a competing ±5s native seek — preventDefault now
  // only stops the page scrolling. stopPropagation still stays off them:
  // there is no second handler to protect against, and swallowing keys in
  // capture is a habit worth not forming.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement | null;
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) return;
      if (e.key === "c" || e.key === "C") {
        e.preventDefault();
        e.stopPropagation();
        addChapter();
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
      } else if (e.key === "m") {
        e.preventDefault();
        vol.toggleMute();
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, []);

  const removeChapter = (i: number) => {
    if (i === 0 && chapters.length > 1) return; // 0:00 is required by MP4
    setChapters((prev) => prev.filter((_, idx) => idx !== i));
  };
  const setTitle = (i: number, title: string) => {
    setChapters((prev) => prev.map((c, idx) => (idx === i ? { ...c, title } : c)));
  };

  // Shared with the player rather than recomputed: this file used to keep
  // its own copy of the same rule, and of the click-to-seek arithmetic
  // that is now inside ScrubBar.
  const activeIndex = useMemo(
    () => activeChapterIndex(chapters, currentTime),
    [chapters, currentTime]
  );

  // dirty compares the live edit state to the last-persisted/loaded
  // snapshot. Both sides are produced by the same toEditChapters mapping
  // at the two points they're synced, so this needs no float tolerance —
  // see the comment on `savedChapters` above.
  const dirty = JSON.stringify(chapters) !== JSON.stringify(savedChapters);

  const save = async () => {
    if (!file) return;
    setSaving(true);
    setError("");
    try {
      const updated = await api.updateChapters(
        id,
        withZeroChapter(chapters).map((c) => ({ start: c.start, title: c.title || undefined }))
      );
      setFile(updated);
      // Same remux-changes-the-bytes hazard ThumbnailPicker's confirmSave
      // documents — src is a pure function of the unchanged file.id, so
      // <video> never learns the file underneath it just changed. .load()
      // forces a reload; recovery.recoverOnLoadedMetadata (already wired to
      // onLoadedMetadata below) restores the paused playhead once ready.
      videoRef.current?.load();
      const synced = toEditChapters(updated);
      setChapters(synced);
      setSavedChapters(synced);
      setDuration(updated.duration ?? duration);
      onSaved?.(updated);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  if (error && !file) return <div className="empty">{error}</div>;
  if (!file) return <div className="empty">Loading…</div>;

  // Chapters are a video-file feature; a mixed library also holds
  // stills, so this reads the file's own kind.
  const isVideo = fileKind(file, libTypes) === "video";
  const canEdit =
    isVideo && (session.admin || session.roles?.[file.library] === "admin");
  const writable = libWritable[file.library];
  const mounted = libMounted[file.library] !== false;

  return (
    <div className="chapter-editor editor-wide">
      <EditorTitlebar backHref={backHref} onBack={onBack} name={file.title ?? file.path.split("/").pop() ?? ""}>
        <button
          className="raw-btn primary"
          onClick={save}
          disabled={saving || !dirty || !canEdit || !writable}
          title={
            !canEdit
              ? "Chapter editing requires video library write access"
              : !mounted
                ? "Library is offline — the file is not available; reconnect the source to edit"
                : !writable
                  ? "Library is not writable by the server"
                  : undefined
          }
        >
          {saving ? "Saving…" : !dirty ? "Saved" : "Save"}
        </button>
      </EditorTitlebar>
      {error && <div className="empty">{error}</div>}
      {!isVideo && <div className="empty">Chapters can only be edited for video files.</div>}
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. The video
          can't be loaded and chapters can't be saved. Reconnect the source to
          edit chapters.
        </div>
      )}

      {/* Two panes, as in the subtitle editor: the video and its transport
          on the left, the chapter list on the right, with a draggable
          divider between them (panewidth.ts). */}
      <div className="editor-split" ref={bodyRef} style={bodyStyle}>
        <div className="editor-split-left">
          <div className="editor-video-pane">
            <video
              ref={videoRef}
              className="chapter-video"
              src={api.streamURL(file.id)}
              poster={api.thumbURL(file.id, file.size)}
              preload="metadata"
              // Firefox shows its own Picture-in-Picture toggle on hover over
              // any <video>, unprompted — no button here offers it, so on an
              // editing surface it is pure interference. Standards-track way to
              // suppress it; unlike the main player (player.tsx), there is no
              // requestPictureInPicture() feature here to lose by setting it.
              disablePictureInPicture
              onClick={togglePlay}
              onPlay={() => setPaused(false)}
              onPause={() => setPaused(true)}
              onTimeUpdate={(e) => {
                setCurrentTime(e.currentTarget.currentTime);
                recovery.noteTime(e.currentTarget.currentTime);
              }}
              onLoadStart={recovery.onLoadStart}
              onLoadedMetadata={(e) => {
                setDuration(e.currentTarget.duration || file.duration || 0);
                // The <video> only mounts once the file has loaded, by which
                // time useVolume's effect has already run against a null ref.
                vol.apply();
                recovery.recoverOnLoadedMetadata(e.currentTarget);
              }}
            />
          </div>

          {/* The same bar the player uses, so a chapter mark lands exactly
              where the viewer will later see it. The video carries no native
              controls, so this is the only scrubber — and the editor needs a
              playhead readout more than anywhere else, since placing a mark
              is the whole job. */}
          <ScrubBar
            duration={duration}
            currentTime={currentTime}
            chapters={chapters.map((c) => ({ start: c.start, title: c.title || undefined }))}
            activeIndex={activeIndex}
            alwaysShowHandle
            onSeek={seekTo}
            onScrubStart={handleScrubStart}
            onScrub={handleScrub}
            onScrubEnd={handleScrubEnd}
          />

          <div className="player-controls">
            <button onClick={togglePlay} title={paused ? "Play (space)" : "Pause (space)"}>
              {paused ? "▶" : "⏸"}
            </button>
            <button onClick={() => skip(-SKIP_SECONDS)} title={`Back ${SKIP_SECONDS}s (←)`}>
              ⟲ {SKIP_SECONDS}s
            </button>
            {/* The fine step. Nudging a mark a second either way is most of
                what placing one involves, and the readout beside it is
                millisecond-precise so the result is actually visible. */}
            <button onClick={() => skip(-FINE_SECONDS)} title="Back 1s (,)">
              ⟲ {FINE_SECONDS}s
            </button>
            <button onClick={() => skip(FINE_SECONDS)} title="Forward 1s (.)">
              {FINE_SECONDS}s ⟳
            </button>
            <button onClick={() => skip(SKIP_SECONDS)} title={`Forward ${SKIP_SECONDS}s (→)`}>
              {SKIP_SECONDS}s ⟳
            </button>
            <span className="player-time">
              <span className="pt-now">{preciseTime(currentTime)}</span>
              <span className="pt-sep">/</span>
              <span className="pt-total">{chapterTime(duration)}</span>
            </span>
            <VolumeControl {...vol} />
          </div>

          <div className="chapter-edit-hint">
            Press <kbd>c</kbd> to add a chapter at the current position
            {duration > 0 && ` (${preciseTime(currentTime)})`}. <kbd>←</kbd>/<kbd>→</kbd> seek ±
            {SKIP_SECONDS}s, <kbd>,</kbd>/<kbd>.</kbd> ±{FINE_SECONDS}s,{" "}
            <kbd>shift</kbd>+<kbd>←</kbd>/<kbd>→</kbd> ±1&nbsp;min, <kbd>space</kbd> play/pause,{" "}
            <kbd>m</kbd> mute. Marks are stored to the millisecond. The first chapter
            always starts at 0:00 and is added for you.
          </div>
        </div>
        <div
          className="editor-split-divider"
          title="Drag to resize the chapter pane (double-click to reset)"
          {...dividerProps}
        />
        <div className="editor-split-right">
          {/* The add button lives with the list it adds to, as "+ Add cue"
              does in the subtitle editor, rather than in the transport row. */}
          <div className="subtitle-right-head">
            <span className="muted">Chapters ({chapters.length})</span>
            <button className="raw-btn" onClick={addChapter} title="Add a chapter at the current position (c)">
              + Add chapter
            </button>
          </div>
          {chapters.length === 0 ? (
            <div className="empty">No chapters yet — press <kbd>c</kbd> or "+ Add chapter" to mark the playhead.</div>
          ) : (
            <ol className="chapter-edit-list">
              {chapters.map((c, i) => (
                <li key={i} className={i === activeIndex ? "active" : ""}>
                  {/* Precise here too: rounded to the second, two marks a
                      few hundred ms apart would read as the same time. */}
                  <button className="ch-goto" onClick={() => seekTo(c.start)} title="Jump to this time">
                    {preciseTime(c.start)}
                  </button>
                  <input
                    className="ch-title-input"
                    type="text"
                    value={c.title}
                    placeholder={i === 0 && c.start < 0.001 ? "(untitled, title optional)" : "(untitled)"}
                    onChange={(e) => setTitle(i, e.target.value)}
                  />
                  <button
                    onClick={() => removeChapter(i)}
                    className={i === 0 && chapters.length > 1 ? "ch-remove locked" : "ch-remove"}
                    aria-disabled={i === 0 && chapters.length > 1}
                    aria-label={
                      i === 0 && chapters.length > 1 ? LOCKED_TIP : "Remove chapter"
                    }
                    // Locked rows use a CSS tooltip (data-tip): the native title
                    // waits ~3s in Chromium and cannot be shortened.
                    data-tip={i === 0 && chapters.length > 1 ? LOCKED_TIP : undefined}
                    title={i === 0 && chapters.length > 1 ? undefined : "Remove chapter"}
                  >
                    ×
                  </button>
                </li>
              ))}
            </ol>
          )}
        </div>
      </div>
    </div>
  );
}
