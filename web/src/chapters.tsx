import { useEffect, useMemo, useRef, useState } from "react";
import { api, Library, MediaFile, preciseTime, SessionInfo, mediaVersion } from "./api";
import { useVideoRecovery } from "./playback";
import {
  activeChapterIndex,
  ChapterThumb,
  EditorTransport,
  FINE_SECONDS,
  FRAME_SECONDS,
  MINUTE_SECONDS,
  SKIP_SECONDS,
  useVolume,
} from "./player";
import { EditorTitlebar, fileKind, InfoIcon } from "./components";
import { Timeline } from "./waveform";
import { ShortcutsHelp } from "./shortcutshelp";
import { CHAPTER_EDITOR_SHORTCUTS } from "./shortcuts";
import { usePaneWidth } from "./panewidth";
import { chapterThumbSource, chapterThumbTime } from "./chapterthumbs";

// Seek steps are the editors' shared ones (player.tsx): ←/→ 20s,
// shift+←/→ 1 min, `,`/`.` 1s, `[`/`]` 0.1s. Chapters are stored to the
// millisecond (internal/chapterwrite writes a 1/1000s timebase), so the
// fine steps and Go to are what placing a mark precisely takes. (The
// editor deliberately does not skip by chapter.)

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
  libs,
  libTypes,
  libWritable,
  libMounted,
  session,
  onBack,
  backHref = `#/file/${id}`,
  onSaved,
}: {
  id: string;
  libs: Library[];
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
  // The version the rows' pictures are asked for with, fixed when the file is
  // loaded and deliberately not the freshest record: a save rewrites the file
  // but not its frames, and a new version would have every picture on screen
  // rendered again after each save.
  const [thumbVersion, setThumbVersion] = useState("");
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
  // Bumped on every successful save: the remux rewrites the file under the
  // same id and URL, so the <video> is remounted with a versioned src (a
  // fresh element, and a URL the media cache holds no stale ranges of).
  // A bare .load() left the player unable to seek, and its reset to 0
  // fired a timeupdate that overwrote the recovery target, so the playhead
  // went back to the start after every save.
  const [streamRev, setStreamRev] = useState(0);
  const videoRef = useRef<HTMLVideoElement>(null);
  const vol = useVolume(videoRef);
  const recovery = useVideoRecovery();
  const { bodyRef, bodyStyle, dividerProps } = usePaneWidth(PANE);
  // The shortcuts dialog (ⓘ, or ?). Mirrored in a ref because the key
  // effect below is registered once and must go quiet while it is open.
  const [showKeys, setShowKeys] = useState(false);
  const showKeysRef = useRef(false);
  showKeysRef.current = showKeys;
  // A chapter just added gets its title focused, so naming it is typing,
  // not reaching for the mouse: addChapter records where it put the mark,
  // and the effect below focuses that row once it has rendered.
  const focusAt = useRef<number | null>(null);
  const inputRefs = useRef<(HTMLInputElement | null)[]>([]);

  useEffect(() => {
    api
      .file(id)
      .then((f) => {
        setFile(f);
        setThumbVersion(mediaVersion(f));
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
    focusAt.current = at;
    setChapters((prev) => {
      if (prev.some((c) => Math.abs(c.start - at) < 0.001)) return prev;
      return withZeroChapter([...prev, { start: at, title: "" }]);
    });
  };

  // Focus the title of the chapter addChapter just placed (or of the one
  // already at that time, when the press was a duplicate).
  useEffect(() => {
    const at = focusAt.current;
    if (at === null) return;
    focusAt.current = null;
    const i = chapters.findIndex((c) => Math.abs(c.start - at) < 0.001);
    inputRefs.current[i]?.focus();
  }, [chapters]);

  const togglePlay = () => {
    const v = videoRef.current;
    if (v) v.paused ? void v.play() : v.pause();
  };

  // Keyboard shortcuts (ignored while typing in a field):
  //   c            add a chapter at the playhead (and focus its title)
  //   ?            the shortcuts dialog
  //   space        play/pause
  //   ←/→          seek ∓20s     shift+←/→  jump ∓1 min
  //   ,/.          ∓1s           [/]        ∓0.1s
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
      if (showKeysRef.current) return; // the dialog owns the keyboard
      const el = e.target as HTMLElement | null;
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) return;
      if (e.key === "?") {
        e.preventDefault();
        setShowKeys(true);
      } else if (e.key === "c" || e.key === "C") {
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
      // documents: remount the <video> (see streamRev).
      // recovery.recoverOnLoadedMetadata restores the paused playhead once
      // the new element's metadata is ready.
      setStreamRev((n) => n + 1);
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
  const thumbs = chapterThumbSource(
    file,
    isVideo,
    mounted,
    libs.find((l) => l.id === file.library),
  );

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
              key={streamRev}
              ref={videoRef}
              className="chapter-video"
              src={api.streamURL(file.id, mediaVersion(file)) + (streamRev ? `&r=${streamRev}` : "")}
              poster={api.thumbURL(file.id, mediaVersion(file))}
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

          {/* The waveform (loaded on request) over the same scrub bar the
              player uses, the pair the subtitle editor and cutter share
              (waveform.tsx, Timeline), so a chapter mark lands exactly
              where the viewer will later see it, and a quiet gap or a
              change of sound can be found by eye. The video carries no
              native controls, so this is the only scrubber. */}
          <Timeline
            id={file.id}
            duration={duration}
            currentTime={currentTime}
            laneClassName="chapter-waveform"
            onSeek={seekTo}
            onScrubStart={handleScrubStart}
            onScrub={handleScrub}
            onScrubEnd={handleScrubEnd}
            scrub={{
              chapters: chapters.map((c) => ({ start: c.start, title: c.title || undefined })),
              activeIndex,
              alwaysShowHandle: true,
            }}
          />

          {/* The media view's transport layout (player.tsx): time and Go to
              left, steps either side of play, volume right. Nudging a mark
              by 1s or 0.1s is most of what placing one involves, and the
              readout is millisecond-precise so the result is visible. */}
          <EditorTransport
            paused={paused}
            onTogglePlay={togglePlay}
            onSkip={skip}
            currentTime={currentTime}
            duration={duration}
            onGoto={seekTo}
            vol={vol}
          />

          {/* Two lines and an ⓘ: the full key list lives in the dialog
              (CHAPTER_EDITOR_SHORTCUTS), not spelled out here. */}
          <div className="chapter-edit-hint">
            Marks are stored to the millisecond. The first chapter always starts at
            0:00 and is added for you.
            <br />
            Press <kbd>c</kbd> to add a chapter at the current position.
            <button
              className="icon-btn chapter-hint-keys"
              aria-label="Keyboard shortcuts"
              title="Keyboard shortcuts (?)"
              onClick={() => setShowKeys(true)}
            >
              <InfoIcon />
            </button>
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
            <ol className={thumbs ? "chapter-edit-list with-thumbs" : "chapter-edit-list"}>
              {chapters.map((c, i) => (
                // Keyed by time, so adding or removing a mark leaves the
                // other rows' loaded pictures in place. The index is only
                // for a file that already has two chapters at one time.
                <li
                  key={c.start === chapters[i - 1]?.start ? `${c.start}#${i}` : c.start}
                  className={i === activeIndex ? "active" : ""}
                >
                  {/* From the marks as they stand here, not as saved. A mark
                      is placed once and never dragged, so there is no run of
                      changes to wait out before asking. */}
                  {thumbs && (
                    <ChapterThumb
                      id={file.id}
                      version={thumbVersion}
                      t={chapterThumbTime(chapters, i, thumbs.offset, file.duration)}
                    />
                  )}
                  <div className="ch-fields">
                    {/* Precise here too: rounded to the second, two marks a
                        few hundred ms apart would read as the same time. */}
                    <button className="ch-goto" onClick={() => seekTo(c.start)} title="Jump to this time">
                      {preciseTime(c.start)}
                    </button>
                    <input
                      ref={(el) => {
                        inputRefs.current[i] = el;
                      }}
                      className="ch-title-input"
                      type="text"
                      value={c.title}
                      placeholder={i === 0 && c.start < 0.001 ? "(untitled, title optional)" : "(untitled)"}
                      onChange={(e) => setTitle(i, e.target.value)}
                      // Enter, Tab or Esc finishes the title and hands the
                      // keyboard back to the page, so c adds the next
                      // chapter straight away. Shift+Tab still moves focus.
                      onKeyDown={(e) => {
                        if (e.key === "Enter" || e.key === "Escape" || (e.key === "Tab" && !e.shiftKey)) {
                          e.preventDefault();
                          e.currentTarget.blur();
                        }
                      }}
                    />
                  </div>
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
      {showKeys && (
        <ShortcutsHelp
          title="Chapter editor shortcuts"
          groups={CHAPTER_EDITOR_SHORTCUTS}
          onClose={() => setShowKeys(false)}
        />
      )}
    </div>
  );
}
