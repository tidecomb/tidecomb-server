import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  formatDuration,
  formatSize,
  Library,
  MediaFile,
  PhotoFormat,
  prettyLabel,
  SessionInfo,
  viewTier,
} from "./api";
import { PhotoView, PhotoViewHandle } from "./photoview";
import { MenuButton, MenuItem, Stars, StarPicker, fileKind } from "./components";
import { AddToCollectionModal } from "./collections";
import { DeleteModal } from "./deletefiles";
import { MoveModal } from "./movefiles";
import { ConvertModal, FORMAT_LABELS } from "./convertfiles";
import { OrganizeModal } from "./organize";
import { RefreshModal } from "./refreshfiles";
import { ValidateModal } from "./validatefiles";
import { RepairModal } from "./repairfile";
import { RESTORE_META_CONFIRM, RestoreMetaModal, RestoreMetaState } from "./restoremeta";
import { MovConvertModal } from "./movconvert";
import { TranscribeModal } from "./transcribe";
import { EncodeApplyModal } from "./encodeapply";
import { GPS_HINT, GPS_PLACEHOLDER, formatCoordinates, parseCoordinates } from "./geo";
import {
  activeChapterIndex,
  AudioPlayer,
  ChapterList,
  Player,
  PlayerHandle,
  useFullscreen,
} from "./player";
import { firstItem, useQueue } from "./queue";
import type { AudioControl } from "./popup";
import { fileHash, PlaySession, reshuffle } from "./routes";

// Metadata fields shown in the detail table, in display order.
const TAG_FIELDS: (keyof MediaFile)[] = [
  "artist",
  "album",
  "album_artist",
  "genre",
  "date",
  "catalog_number",
  "comment",
];

// Auto-advance is off for every kind until asked for: opening a file
// should never start a slideshow, and merging the queue into the detail
// page means an ordinary click from the browse list lands here too.
//
// It is remembered globally rather than per library — it describes how
// you like to work through a queue, not a property of the media. Same
// `tc-` prefix and validate-on-read fallback as the view/grid-size keys.
export const AUTO_KEY = "tc-autoadvance";
const DWELL_KEY = "tc-dwell";
const DWELL_CHOICES = [3, 5, 10, 30];
const DEFAULT_DWELL = 5;
// How long the pointer must sit still before fullscreen chrome fades.
const IDLE_MS = 3000;

export function loadAutoAdvance(): boolean {
  return localStorage.getItem(AUTO_KEY) === "1";
}

function loadDwell(): number {
  const n = Number(localStorage.getItem(DWELL_KEY));
  return DWELL_CHOICES.includes(n) ? n : DEFAULT_DWELL;
}

// The information tabs below the media. Chapters only appears for a file
// that has any, so the active tab is validated against the file rather
// than reset — stepping through a queue should keep the tab you chose.
type TabKey = "details" | "chapters" | "raw";

export function FileDetail({
  audio,
  id,
  libs,
  libTypes,
  libWritable,
  libMounted,
  session,
  play,
  onStep,
  onBack,
  backHref = "#/",
  backLabel = "Back to results",
  chaptersHref,
  thumbnailHref,
  cutHref,
  subtitlesHref,
  onFileUpdated,
  onFileDeleted,
}: {
  // The shared audio session. The detail page does not own an <audio>
  // element any more — there is one for the whole app, and it moves here
  // when this page is the thing showing it.
  audio: AudioControl;
  id: string;
  // The full library list, for the Move destination picker and the
  // per-library structure that gates Organize.
  libs: Library[];
  libTypes: Record<string, string>;
  libWritable: Record<string, boolean>;
  libMounted: Record<string, boolean>;
  session: SessionInfo;
  // The playback session this file is being viewed as part of, if any.
  // Absent for a bare #/file/{id} link, which is then exactly the detail
  // page it has always been: no arrows, no toggles, no position.
  play?: PlaySession;
  // Moving the cursor rewrites the URL (replace, not push) so a reload
  // resumes here and Back leaves the session rather than walking it
  // backwards one history entry per item.
  onStep?: (hash: string) => void;
  onBack: () => void;
  // Where the back link points and what it reads. Defaults return to the
  // browse root; a collection-scoped route overrides both so the link goes
  // back to the originating collection.
  backHref?: string;
  backLabel?: string;
  // Target for the "Edit Chapters" button. Defaults to the plain chapters
  // route; a collection-scoped route overrides it so chapters keeps the
  // collection context on its own back link.
  chaptersHref?: string;
  // Target for the "Pick Thumbnail" button. Same reasoning as
  // chaptersHref, one route sibling over.
  thumbnailHref?: string;
  // Target for the "Cut Video" button. Same reasoning as chaptersHref,
  // the third sibling route over.
  cutHref?: string;
  // Target for the "Edit Subtitles" action. Same reasoning as
  // chaptersHref, the fourth sibling route over.
  subtitlesHref?: string;
  // Propagate a saved edit back to the browse results so the list row
  // reflects the change without a re-fetch (it's otherwise stale until
  // the results are reloaded by switching directory or refreshing).
  onFileUpdated?: (updated: MediaFile) => void;
  // Drop the just-deleted file from the browse results so navigating back
  // doesn't show a phantom row that 404s on click.
  onFileDeleted?: (id: string) => void;
}) {
  const [fetched, setFetched] = useState<MediaFile>();
  // The record a queue step landed on, kept so the media frame never has to
  // unmount while the by-id fetch catches up. See the `file` derivation.
  const [stepped, setStepped] = useState<MediaFile>();
  const [error, setError] = useState("");
  const [showEdit, setShowEdit] = useState(false);
  const [showRename, setShowRename] = useState(false);
  const [showAddColl, setShowAddColl] = useState(false);
  const [showDelete, setShowDelete] = useState(false);
  const [showMove, setShowMove] = useState(false);
  const [showOrganize, setShowOrganize] = useState(false);
  const [showRefresh, setShowRefresh] = useState(false);
  const [showValidate, setShowValidate] = useState(false);
  const [restoreMeta, setRestoreMeta] = useState<RestoreMetaState | null>(null);
  // The two dialogs above in one flag, for the keyboard guards that list
  // every open modal.
  const [showRepair, setShowRepair] = useState(false);
  const metaModal = showValidate || restoreMeta !== null || showRepair;
  const [showMovConvert, setShowMovConvert] = useState(false);
  const [showEncodeApply, setShowEncodeApply] = useState(false);
  const [showTranscribe, setShowTranscribe] = useState(false);
  // The convert target, or null when the modal is closed — the button
  // pressed is what names the format, so there is nothing to choose inside.
  const [convertTo, setConvertTo] = useState<PhotoFormat | null>(null);
  const [tab, setTab] = useState<TabKey>("details");
  const [autoAdvance, setAutoAdvance] = useState(loadAutoAdvance);
  const [dwell, setDwell] = useState(loadDwell);
  // The playhead, lifted only while the Chapters tab is watching it.
  const [playhead, setPlayhead] = useState(0);
  // Which photo has finished decoding, tracked by id rather than as a
  // boolean that something has to remember to reset: a cached image can
  // fire onLoad before the effect clearing the flag runs, which would
  // leave the dwell timer armed for a photo that is already gone.
  const [loadedId, setLoadedId] = useState("");
  // Whether the photo viewer is magnified. It pauses auto-advance (advancing
  // out of a photo someone is inspecting is exactly wrong) and hands the
  // arrow keys over to panning.
  const [photoZoomed, setPhotoZoomed] = useState(false);
  const playerRef = useRef<PlayerHandle>(null);
  const photoRef = useRef<PhotoViewHandle>(null);
  // The fullscreen target is this frame, not anything inside Player.
  // Player is keyed by file id, so a target inside it would be removed
  // from the document on every queue step — and the browser exits
  // fullscreen when its element goes away, which is exactly what made
  // auto-advance drop out of fullscreen at each item. The frame also
  // holds the prev/next arrows, so they work in fullscreen.
  const frameRef = useRef<HTMLDivElement>(null);
  const { isFull, toggle: toggleFullscreen } = useFullscreen(frameRef);
  // Fullscreen is for watching, so the chrome gets out of the way when
  // the mouse stops. Windowed, everything stays put.
  const [idle, setIdle] = useState(false);
  useEffect(() => {
    if (!isFull) {
      setIdle(false);
      return;
    }
    let t = 0;
    const wake = () => {
      setIdle(false);
      window.clearTimeout(t);
      t = window.setTimeout(() => setIdle(true), IDLE_MS);
    };
    wake();
    window.addEventListener("mousemove", wake);
    window.addEventListener("keydown", wake);
    return () => {
      window.clearTimeout(t);
      window.removeEventListener("mousemove", wake);
      window.removeEventListener("keydown", wake);
    };
  }, [isFull]);

  const queue = useQueue(play);
  // An item whose library is unmounted has no fetchable bytes, so a queue
  // steps over it rather than stalling on it.
  const isPlayable = (f: MediaFile) => libMounted[f.library] !== false;

  useEffect(() => {
    setError("");
    api.file(id).then(setFetched).catch((e) => setError(String(e.message ?? e)));
  }, [id]);

  // Which record to render. The fetch by id is authoritative — it is what
  // an edit refreshes — but it lags a step by one round-trip, and the
  // queue's window already holds the very same document. Preferring the
  // window while the fetch is in flight is what keeps stepping from
  // showing the previous file's title and metadata under the new one.
  const windowed = play ? queue.at(play.index) : undefined;
  // The third arm is what keeps fullscreen alive across a queue step. When a
  // step crosses the queue's window with a cold window, neither the by-id
  // fetch nor queue.at() has the record for a moment — and the `Loading…`
  // early return below unmounts .media-frame, which is the fullscreen
  // element, so the browser drops fullscreen mid-slideshow. go() already
  // holds the record it landed on before it rewrites the hash, so it hands
  // it over here rather than throwing it away. A cold direct load still
  // shows `Loading…`, which is right: there is no session to lose.
  const file =
    fetched?.id === id
      ? fetched
      : windowed?.id === id
        ? windowed
        : stepped?.id === id
          ? stepped
          : undefined;
  // Reset the modals when navigating between files. The selected tab
  // deliberately survives: stepping through a queue should not throw you
  // back to Details every time.
  useEffect(() => {
    setShowEdit(false);
    setShowRename(false);
    setShowAddColl(false);
    setShowDelete(false);
    setShowMove(false);
    setShowOrganize(false);
    setConvertTo(null);
  }, [id]);

  // go steps the cursor, resolving the neighbour's id before rewriting
  // the URL so the two can never disagree.
  const go = async (dir: number) => {
    if (!play || !onStep) return;
    const landed = await queue.step(play.index, dir, isPlayable);
    if (!landed) return;
    setStepped(landed.file);
    onStep(
      fileHash({
        id: landed.file.id,
        collection: play.collection,
        session: { ...play, index: landed.index },
      })
    );
  };
  // The timer and key handler below reach `go` through a ref so they can
  // depend on plain values instead of a callback whose identity changes
  // every render — a dwell timer re-armed on each render would never
  // fire. Same reason player.tsx keeps a `live` ref.
  const goRef = useRef(go);
  goRef.current = go;

  // Flipping shuffle re-rolls the ordering and restarts at its first
  // item — the new order is not the one the cursor has loaded, so this
  // resolves against the new params directly rather than through it.
  const setShuffle = async (on: boolean) => {
    if (!play || !onStep) return;
    const next = reshuffle(play, on);
    const first = await firstItem(next, isPlayable);
    if (!first) return;
    setStepped(first.file);
    onStep(
      fileHash({
        id: first.file.id,
        collection: next.collection,
        session: { ...next, index: first.index },
      })
    );
  };

  const setAuto = (on: boolean) => {
    setAutoAdvance(on);
    localStorage.setItem(AUTO_KEY, on ? "1" : "0");
  };
  const setDwellSeconds = (n: number) => {
    setDwell(n);
    localStorage.setItem(DWELL_KEY, String(n));
  };

  // The file's own kind, not its library's type — a mixed library serves
  // photos and videos from the same place, and each renders as itself.
  // Derived before the early returns so the effects below stay
  // unconditional.
  const kind = file ? fileKind(file, libTypes) : "";
  const isPhoto = kind === "photo";
  const inSession = !!play && !!onStep;

  // Photos have no "ended" event to advance on, so they run a dwell
  // timer instead — started from the image's onLoad rather than from
  // mount, so a slow HEIC does not spend its display time decoding.
  useEffect(() => {
    if (!isPhoto || !autoAdvance || !inSession || loadedId !== id) return;
    // A zoomed viewer is reading the photo, not watching a slideshow. Note
    // that un-zooming restarts a whole dwell rather than resuming a partly
    // elapsed one, which is what someone who just finished looking wants.
    if (photoZoomed) return;
    const t = window.setTimeout(() => void goRef.current(1), dwell * 1000);
    return () => window.clearTimeout(t);
  }, [isPhoto, autoAdvance, inSession, loadedId, dwell, id, photoZoomed]);

  // Warm the neighbours' renders so a step paints from cache instead of
  // spending its dwell fetching and decoding. queue.at() is the window
  // lookup that already happened, so this costs no request of its own.
  useEffect(() => {
    if (!isPhoto || !inSession || !play) return;
    for (const j of [play.index + 1, play.index - 1]) {
      const n = queue.at(j);
      if (n && n.type === "photo" && libMounted[n.library] !== false) {
        new Image().src = api.viewURL(n.id, n.size, viewTier());
      }
    }
  }, [isPhoto, inSession, play, queue, libMounted]);

  // ←/→ step the queue for photos, which have no player to collide with,
  // and `f` toggles fullscreen the way it does in the video transport.
  // Video and audio keep the arrows for seeking (Player binds them), so
  // there the queue arrows stay click-only. An open modal owns the
  // keyboard — the guard InlineRating established.
  useEffect(() => {
    if (
      !isPhoto || showEdit || showRename || showAddColl || showDelete ||
      showMove || showOrganize || showRefresh || metaModal || showMovConvert || showEncodeApply || showTranscribe || convertTo
    ) {
      return;
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const el = e.target as HTMLElement | null;
      if (
        el &&
        (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.isContentEditable)
      ) {
        return;
      }
      if (e.key === "f") {
        e.preventDefault();
        toggleFullscreen();
        return;
      }
      if (e.key === "+" || e.key === "=") {
        e.preventDefault();
        photoRef.current?.zoomBy(1.4);
        return;
      }
      if (e.key === "-" || e.key === "_") {
        e.preventDefault();
        photoRef.current?.zoomBy(1 / 1.4);
        return;
      }
      if (e.key === "0") {
        e.preventDefault();
        photoRef.current?.reset();
        return;
      }
      // Arrows step the queue at fit and pan the image while zoomed: to
      // someone who has magnified a photo, "→" means move across it, not
      // "next". Escape is deliberately unbound — in fullscreen the browser
      // owns it — so `0` is the way back to fit.
      const pan: Record<string, [number, number]> = {
        ArrowLeft: [-0.2, 0],
        ArrowRight: [0.2, 0],
        ArrowUp: [0, -0.2],
        ArrowDown: [0, 0.2],
      };
      const step = pan[e.key];
      if (!step) return;
      if (photoZoomed) {
        e.preventDefault();
        photoRef.current?.panBy(step[0], step[1]);
        return;
      }
      if (!inSession) return;
      if (e.key === "ArrowLeft") {
        e.preventDefault();
        void goRef.current(-1);
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        void goRef.current(1);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [isPhoto, inSession, photoZoomed, showEdit, showRename, showAddColl, showDelete,
      showMove, showOrganize, showRefresh, metaModal, showMovConvert, showEncodeApply, showTranscribe, convertTo, toggleFullscreen]);

  if (error) return <div className="empty">{error}</div>;
  if (!file) return <div className="empty">Loading…</div>;

  const isAudio = kind === "audio";
  const isVideo = kind === "video";
  // HEIC/HEIF photos additionally offer a converted-JPEG download, since most
  // browsers and apps can't open the raw Apple format.
  const isHeic = isPhoto && /\.(heic|heif)$/i.test(file.path);
  // Video or audio, either one this server transcribed or one whose
  // subtitle track a user supplied — subwrite.Supported (and so
  // transcribing) covers .m4a/.m4b too, so this is not video-only the way
  // in-player display is. Excludes bitmap-only tracks (finding 3): the
  // download always fetches the default track, and a file whose only
  // track is bitmap has no text form for that request to serve — the
  // player.tsx CC control takes the same hide-entirely posture.
  const hasSubtitles = (file.subtitles ?? []).some((t) => !t.bitmap);
  // Conversion targets for this photo. The format it already is would be a
  // re-encode for nothing, so it is not offered (the server refuses it as
  // already_target in any case).
  const convertTargets: PhotoFormat[] = isPhoto
    ? ([] as PhotoFormat[])
        .concat(isHeic ? [] : ["heic"])
        .concat(/\.jpe?g$/i.test(file.path) ? [] : ["jpeg"])
    : [];
  // Editing requires library write access (admin role / global admin);
  // viewers never see the Edit control. Every kind is editable, by two
  // mechanisms: video and audio through kid3-cli (MP4 ilst tags), photos
  // through exiftool (EXIF/XMP). Photos accept a narrower field set — see
  // PHOTO_FIELDS.
  const canEdit =
    (isVideo || isAudio || isPhoto) &&
    (session.admin || session.roles?.[file.library] === "admin");
  // Even for an authorized editor, a read-only mount disables the action.
  const writable = libWritable[file.library];
  // Offline (unmounted) libraries have no accessible bytes: playback,
  // download, and editing are all unavailable, but the indexed metadata
  // still displays. Unknown library defaults to online.
  const mounted = libMounted[file.library] !== false;
  // The disabled-edit tooltip distinguishes "offline" from the narrower
  // "mounted but read-only" case.
  const disabledEditTitle = mounted
    ? "Library is not writable by the server — mount it read-write and run the container as a user that owns the media files"
    : "Library is offline — the file is not available; reconnect the source to edit";

  // Move/Organize reuse the list-view modals on a single-file selection.
  // Destinations mirror App.moveTargets / duplicates.tsx: a writable,
  // mounted library the caller holds admin on whose type can hold this
  // file's kind (Library.writable is only the mount, so the role is
  // checked here too). Organize is a same-library move, so it just needs
  // this file's own library to carry a structure template.
  const moveTargets = libs.filter(
    (l) =>
      l.mounted &&
      l.writable &&
      (session.admin || session.roles?.[l.id] === "admin") &&
      (l.type === kind || l.type === "mixed"),
  );
  const libHasStructure = !!libs.find((l) => l.id === file.library)?.structure;

  const tech: [string, string][] = [
    ["Track", file.track ? String(file.track) : ""],
    ["Duration", formatDuration(file.duration)],
    ["Resolution", file.width ? `${file.width}×${file.height}` : ""],
    ["Video", file.video_codec ?? ""],
    ["Audio", file.audio_codec ?? ""],
    ["Bitrate", file.bitrate ? `${Math.round(file.bitrate / 1000)} kb/s` : ""],
    ["Sample rate", file.sample_rate ? `${file.sample_rate / 1000} kHz` : ""],
    ["Channels", file.channels ? String(file.channels) : ""],
    ["Camera", file.camera ?? ""],
    ["Size", formatSize(file.size)],
    ["Library", file.library],
    ["Path", file.path],
  ];

  const chapters = file.chapters ?? [];
  const shuffled = play?.params.sort === "random";
  const atStart = !play || play.index === 0;
  const atEnd = !play || (queue.total > 0 && play.index >= queue.total - 1);

  // Chapters only exists for a file that has any, so stepping from a
  // chaptered file to a plain one falls back to Details without
  // forgetting which tab was chosen.
  const tabs: { key: TabKey; label: string }[] = [
    { key: "details", label: "Details" },
    ...(chapters.length > 0
      ? [{ key: "chapters" as TabKey, label: `Chapters (${chapters.length})` }]
      : []),
    { key: "raw", label: "Raw" },
  ];
  const activeTab = tabs.some((t) => t.key === tab) ? tab : "details";

  // The session controls ride at the head of the player's own control
  // row, so playback and queue actions stay one row rather than two.
  const sessionBar =
    inSession && play ? (
      <span className="session-bar">
        {queue.total > 0 && (
          <span className="muted session-pos">
            {play.index + 1} of {queue.total}
          </span>
        )}
        <label
          className="session-toggle"
          title="Re-rolls the order and starts again from its first item"
        >
          <input
            type="checkbox"
            checked={shuffled}
            onChange={(e) => void setShuffle(e.target.checked)}
          />
          Shuffle
        </label>
        <label
          className="session-toggle"
          title={
            isPhoto
              ? "Advance to the next photo on a timer"
              : "Advance to the next item when this one ends"
          }
        >
          <input
            type="checkbox"
            checked={autoAdvance}
            onChange={(e) => setAuto(e.target.checked)}
          />
          Auto-advance
        </label>
        {isPhoto && autoAdvance && (
          <select
            value={dwell}
            onChange={(e) => setDwellSeconds(Number(e.target.value))}
            title="How long each photo is shown"
          >
            {DWELL_CHOICES.map((n) => (
              <option key={n} value={n}>
                {n}s
              </option>
            ))}
          </select>
        )}
      </span>
    ) : undefined;

  // Prev/next flank the media itself, in the same place for every kind,
  // so skipping never means hunting for the control. They live inside
  // .media-frame, which is the fullscreen target, so they work in
  // fullscreen too — fading with the rest of the chrome when the pointer
  // goes idle.
  const arrows = inSession ? (
    <>
      <button
        className="media-nav prev"
        disabled={atStart}
        onClick={() => void go(-1)}
        aria-label="Previous"
        title={isPhoto ? "Previous (←)" : "Previous"}
      >
        ‹
      </button>
      <button
        className="media-nav next"
        disabled={atEnd}
        onClick={() => void go(1)}
        aria-label="Next"
        title={isPhoto ? "Next (→)" : "Next"}
      >
        ›
      </button>
    </>
  ) : undefined;

  // Auto-advance only governs stepping to the *next* item when the current
  // one ends — it has no say over whether the item you're *on* autoplays.
  const onEnded = inSession && autoAdvance ? () => void go(1) : undefined;
  // Video mounts its own player per file (key={file.id}), so there is
  // nothing for arriving on it to hijack. A click should start playing
  // without hunting for a play button, the way every other video tool
  // behaves — independent of the auto-advance toggle.
  const videoAutoPlay = true;
  // Audio no longer has an `autoPlay` of its own here: the shared element
  // is the pop-up's, and whether arriving on a page may start it is that
  // session's decision, not this page's. See `useAudioSession.preview`.

  return (
    <div className="detail">
      {/* Pinned to the top of the scrolling .content pane so Back and the
          actions stay reachable from the Details tab far below the media. */}
      <div className="detail-sticky">
        <a className="back" href={backHref} onClick={onBack}>
          ← {backLabel}
        </a>
        <div className="detail-head">
          <h2>{file.title ?? file.path.split("/").pop()}</h2>
          {canEdit &&
            (writable ? (
              <button className="raw-btn" onClick={() => setShowEdit(true)}>
                Edit Metadata
              </button>
            ) : (
              <button className="raw-btn" disabled title={disabledEditTitle}>
                Edit Metadata
              </button>
            ))}
          <button className="raw-btn" onClick={() => setShowAddColl(true)}>
            Add to Collection
          </button>
          {isVideo &&
            canEdit &&
            (writable ? (
              <button
                className="raw-btn"
                onClick={() => {
                  window.location.hash = chaptersHref ?? `#/file/${id}/chapters`;
                }}
              >
                Edit Chapters
              </button>
            ) : (
              <button className="raw-btn" disabled title={disabledEditTitle}>
                Edit Chapters
              </button>
            ))}
          {isVideo &&
            canEdit &&
            (writable ? (
              <button
                className="raw-btn"
                onClick={() => {
                  window.location.hash = thumbnailHref ?? `#/file/${id}/thumbnail`;
                }}
              >
                Pick Thumbnail
              </button>
            ) : (
              <button className="raw-btn" disabled title={disabledEditTitle}>
                Pick Thumbnail
              </button>
            ))}
          {isVideo &&
            canEdit &&
            (writable ? (
              <button
                className="raw-btn"
                onClick={() => {
                  window.location.hash = cutHref ?? `#/file/${id}/cut`;
                }}
              >
                Cut Video
              </button>
            ) : (
              <button className="raw-btn" disabled title={disabledEditTitle}>
                Cut Video
              </button>
            ))}
          <MenuButton label="More actions">
            {(close) => (
              <>
                <MenuItem
                  label="Download"
                  disabled={!mounted}
                  description={!mounted ? disabledEditTitle : undefined}
                  onClick={() => {
                    close();
                    // The server marks the response as an attachment, so this
                    // downloads the raw file rather than navigating the page.
                    window.location.href = api.downloadURL(id);
                  }}
                />
                {isPhoto && isHeic && (
                  <MenuItem
                    label="Download JPG"
                    disabled={!mounted}
                    description={!mounted ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      window.location.href = api.jpegURL(id);
                    }}
                  />
                )}
                {hasSubtitles && (
                  <MenuItem
                    label="Download Subtitles"
                    disabled={!mounted}
                    description={!mounted ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      // v1: the default track only (server prefers the one
                      // it wrote, else the first one), as VTT. No per-track
                      // submenu yet for a file with more than one — narrow
                      // on purpose, revisit if that turns out to matter.
                      window.location.href = api.subtitlesURL(id, undefined, "vtt", true);
                    }}
                  />
                )}
                {isVideo && canEdit && hasSubtitles && (
                  <MenuItem
                    label="Edit Subtitles"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      window.location.hash = subtitlesHref ?? `#/file/${id}/subtitles`;
                    }}
                  />
                )}
                {canEdit && (
                  <MenuItem
                    label="Rename"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowRename(true);
                    }}
                  />
                )}
                {canEdit && moveTargets.length > 0 && (
                  <MenuItem
                    label="Move to folder…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowMove(true);
                    }}
                  />
                )}
                {canEdit && libHasStructure && (
                  <MenuItem
                    label="Organize…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowOrganize(true);
                    }}
                  />
                )}
                {/* Converting re-encodes the photo and retires the original
                    into the trash, so it takes the byte-touching gate
                    (writable AND mounted), not just the editor's. */}
                {canEdit &&
                  convertTargets.map((f) => (
                    <MenuItem
                      key={f}
                      label={`Convert to ${FORMAT_LABELS[f]}…`}
                      disabled={!(writable && mounted)}
                      description={!(writable && mounted) ? disabledEditTitle : undefined}
                      onClick={() => {
                        close();
                        setConvertTo(f);
                      }}
                    />
                  ))}
                {/* .mov cannot carry an embedded thumbnail cover at all —
                    ffmpeg's "mov" muxer flavor silently drops it — so
                    converting to .mp4 first is the only way a .mov file
                    ever gets a picked thumbnail; an .mkv usually holds an
                    .mp4's own streams in another wrapper. Video/audio
                    stream-copied, never re-encoded (convert.LosslessSource
                    on the server); the byte-touching gate (writable AND
                    mounted), same as the photo Convert action above. */}
                {canEdit && isVideo && /\.(mov|mkv)$/i.test(file.path) && (
                  <MenuItem
                    label="Convert to MP4…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowMovConvert(true);
                    }}
                  />
                )}
                {/* Re-encodes the video's picture to h265 against a stored
                    profile (video cutter item stage 5), so it takes the same
                    byte-touching gate as Convert to MP4 above, plus a video
                    file — an encoding profile has no meaning for audio or
                    photos. Any video container is accepted (non-MP4 ones
                    land as .mp4); embedded cover art still shows the
                    action, and the pass names the reason per file rather
                    than the client trying to duplicate the check (same
                    posture as Transcribe below). */}
                {canEdit && isVideo && (
                  <MenuItem
                    label="Encode…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowEncodeApply(true);
                    }}
                  />
                )}
                {canEdit && (
                  <MenuItem
                    label="Refresh metadata from file…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowRefresh(true);
                    }}
                  />
                )}
                {canEdit && (
                  <MenuItem
                    label="Validate (check for damage)…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowValidate(true);
                    }}
                  />
                )}
                {/* Fixes known structural problems (docs/user/repair.md) on a
                    copy that replaces the file — never a re-encode. The dialog
                    checks the file live, so it also answers "is anything
                    wrong?" for a file Validate never flagged. */}
                {canEdit && (isVideo || isAudio) && (
                  <MenuItem
                    label="Repair file…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowRepair(true);
                    }}
                  />
                )}
                {/* Writes the tags the index still holds back into the file —
                    for a file replaced by one another app stripped. The
                    confirm says when it is useful: only before anything
                    re-reads the file. The result is one synchronous request,
                    shown in its own modal the moment OK is clicked. */}
                {canEdit && (
                  <MenuItem
                    label="Set file metadata from database…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      if (!window.confirm(RESTORE_META_CONFIRM)) return;
                      setRestoreMeta({ running: true });
                      api
                        .restoreMetadata(id)
                        .then((result) => setRestoreMeta({ result }))
                        .catch((e) => setRestoreMeta({ error: String(e.message ?? e) }));
                    }}
                  />
                )}
                {/* Whisper writes a mov_text track, which only an MP4-family
                    container can hold — the same set kind derives video/audio
                    from. A photo has no audio track, so it never offers this.
                    An unsupported container (.avi, .mkv, …) still shows the
                    action; the server names the remedy in its refusal rather
                    than the client trying to duplicate that check. */}
                {canEdit && (isVideo || isAudio) && (
                  <MenuItem
                    label="Transcribe speech to text…"
                    disabled={!(writable && mounted)}
                    description={!(writable && mounted) ? disabledEditTitle : undefined}
                    onClick={() => {
                      close();
                      setShowTranscribe(true);
                    }}
                  />
                )}
              </>
            )}
          </MenuButton>
          {canEdit &&
            (writable && mounted ? (
              <button className="raw-btn danger" onClick={() => setShowDelete(true)}>
                Delete
              </button>
            ) : (
              <button className="raw-btn danger" disabled title={disabledEditTitle}>
                Delete
              </button>
            ))}
        </div>
      </div>
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. Playback,
          download, and editing are unavailable; the indexed metadata below is
          still shown. Reconnect the source to restore full access.
        </div>
      )}
      {showDelete && (
        <DeleteModal
          selector={{ ids: [id] }}
          onClose={() => setShowDelete(false)}
          onDone={(result) => {
            setShowDelete(false);
            // Only leave the page if the file actually went; a skipped or
            // failed delete surfaces its reason in the modal and lands here
            // on dismiss, in which case we stay put.
            if (result.deleted > 0) {
              onFileDeleted?.(id);
              onBack();
            }
          }}
        />
      )}
      {showMove && (
        <MoveModal
          selector={{ ids: [id] }}
          libs={moveTargets}
          sourceLibrary={file.library}
          onClose={() => setShowMove(false)}
          onDone={(result) => {
            setShowMove(false);
            // A moved file left this view (its path/library changed), so
            // treat success like delete: drop the stale browse row and go
            // back. A skipped/failed move lands here on dismiss — stay put.
            if (result.moved > 0) {
              onFileDeleted?.(id);
              onBack();
            }
          }}
        />
      )}
      {showOrganize && (
        <OrganizeModal
          selector={{ ids: [id] }}
          onClose={() => setShowOrganize(false)}
          onDone={(movedAny) => {
            setShowOrganize(false);
            if (movedAny) {
              onFileDeleted?.(id);
              onBack();
            }
          }}
        />
      )}
      {showValidate && (
        <ValidateModal
          selector={{ ids: [id] }}
          onClose={() => setShowValidate(false)}
          onDone={(changedAny) => {
            setShowValidate(false);
            // Same as Refresh: the id is preserved, so re-fetch and stay.
            if (changedAny) {
              api
                .file(id)
                .then((updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                })
                .catch((e) => setError(String(e.message ?? e)));
            }
          }}
        />
      )}
      {showRepair && (
        <RepairModal
          id={id}
          onClose={() => setShowRepair(false)}
          onRepaired={(file) => {
            // The response carries the re-read record (same id), so the
            // page updates without a second fetch.
            setFetched(file);
            onFileUpdated?.(file);
          }}
        />
      )}
      {restoreMeta && (
        <RestoreMetaModal
          state={restoreMeta}
          onClose={() => {
            // The response carries the re-read record, so the page shows
            // the restored tags and the new file's technical details
            // without a second fetch.
            if ("result" in restoreMeta) {
              setFetched(restoreMeta.result.file);
              onFileUpdated?.(restoreMeta.result.file);
            }
            setRestoreMeta(null);
          }}
        />
      )}
      {showRefresh && (
        <RefreshModal
          selector={{ ids: [id] }}
          onClose={() => setShowRefresh(false)}
          onDone={(changedAny) => {
            setShowRefresh(false);
            // A refresh preserves the record id, so this page still names
            // the same file: re-fetch it and stay here, the way a convert
            // does, rather than navigating away the way a delete or a move
            // (which remove or repoint the record) must.
            if (changedAny) {
              api
                .file(id)
                .then((updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                })
                .catch((e) => setError(String(e.message ?? e)));
            }
          }}
        />
      )}
      {showMovConvert && (
        <MovConvertModal
          selector={{ ids: [id] }}
          onClose={() => setShowMovConvert(false)}
          onDone={(convertedAny) => {
            setShowMovConvert(false);
            // The conversion preserves the record id but changes the
            // path's extension, exactly like a photo Convert — re-fetch
            // and stay here rather than navigating away.
            if (convertedAny) {
              api
                .file(id)
                .then((updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                })
                .catch((e) => setError(String(e.message ?? e)));
            }
          }}
        />
      )}
      {showEncodeApply && (
        <EncodeApplyModal
          selector={{ ids: [id] }}
          singleFile
          path={file.path}
          onClose={() => setShowEncodeApply(false)}
          onDone={(appliedAny, newFileId) => {
            setShowEncodeApply(false);
            // A save-as-new run mints a second record and leaves this one
            // untouched — follow it there rather than re-fetching an id
            // that never changed. Otherwise (overwrite-in-place) the
            // profile apply preserves this record's id and path (unlike
            // Convert to MP4, it never changes the container) — re-fetch
            // and stay here, the same posture Refresh takes.
            if (newFileId) {
              window.location.hash = `#/file/${newFileId}`;
            } else if (appliedAny) {
              api
                .file(id)
                .then((updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                })
                .catch((e) => setError(String(e.message ?? e)));
            }
          }}
        />
      )}
      {showTranscribe && (
        <TranscribeModal
          fileId={id}
          path={file.path}
          onClose={() => setShowTranscribe(false)}
          onDone={(transcribed) => {
            setShowTranscribe(false);
            // A transcription preserves the record id (transcribe.Run
            // re-states the record in place, like a refresh or a convert),
            // so this page still names the same file: re-fetch it and stay
            // here rather than navigating away.
            if (transcribed) {
              api
                .file(id)
                .then((updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                })
                .catch((e) => setError(String(e.message ?? e)));
            }
          }}
        />
      )}
      {showAddColl && (
        <AddToCollectionModal
          fileIds={[id]}
          // The file's own kind, never its library's — a mixed library would
          // otherwise offer "mixed" as if it were a kind and match nothing.
          kinds={kind ? [kind] : []}
          onClose={() => setShowAddColl(false)}
        />
      )}
      {showEdit && (
        <EditModal
          file={file}
          kind={kind}
          onClose={() => setShowEdit(false)}
          onSaved={(updated) => {
            setFetched(updated);
            onFileUpdated?.(updated);
            setShowEdit(false);
          }}
        />
      )}
      {convertTo && (
        <ConvertModal
          selector={{ ids: [id] }}
          format={convertTo}
          onClose={() => setConvertTo(null)}
          onDone={(convertedAny) => {
            setConvertTo(null);
            // The conversion preserved the record id, so this page still
            // names the same file: re-fetch it and stay here, showing the
            // converted version, rather than navigating away the way a
            // delete or a move (which remove or repoint the record) must.
            if (convertedAny) {
              api
                .file(id)
                .then((updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                })
                .catch((e) => setError(String(e.message ?? e)));
            }
          }}
        />
      )}
      {showRename && (
        <RenameModal
          file={file}
          onClose={() => setShowRename(false)}
          onSaved={(updated) => {
            setFetched(updated);
            onFileUpdated?.(updated);
            setShowRename(false);
          }}
        />
      )}
      <div className="sub">
        {canEdit && writable && mounted ? (
          <InlineRating
            file={file}
            // A modal owns the keyboard while it is open, and its own
            // StarPicker is the one that should respond there.
            keysEnabled={!showEdit && !showRename && !showAddColl && !showDelete && !showMove && !showOrganize && !showRefresh && !metaModal && !showMovConvert && !showEncodeApply && !showTranscribe}
            onSaved={(updated) => {
              setFetched(updated);
              onFileUpdated?.(updated);
            }}
          />
        ) : (
          <Stars file={file} />
        )}
      </div>
      {/* One frame for every kind. It is the fullscreen target and the
          anchor for the arrows, and it sits outside the keyed player so
          fullscreen survives a queue step. */}
      <div
        className={
          "media-frame" +
          (isAudio ? " audio" : "") +
          (isFull ? " fullscreen" : "") +
          (idle ? " idle" : "")
        }
        ref={frameRef}
      >
        {arrows}
        {!mounted ? (
          <div className="offline-media">
            <p>⚠ Library offline</p>
            <p className="hint">
              The media file isn't available while its source is disconnected.
              Reconnect it to {isPhoto ? "view" : "play"} this file.
            </p>
          </div>
        ) : isPhoto ? (
          <>
            {/* Unkeyed, deliberately: see the note at the top of
                photoview.tsx. A key here would remount the viewport on every
                queue step and take fullscreen down with it. */}
            <PhotoView
              ref={photoRef}
              file={file}
              mounted={mounted}
              // The dwell timer starts on decode rather than on mount, so a
              // slow HEIC does not spend its display time decoding — and on
              // failure too, or a photo that cannot load stalls the
              // slideshow on itself forever.
              onLoad={() => setLoadedId(file.id)}
              onError={() => setLoadedId(file.id)}
              onZoomChange={setPhotoZoomed}
            />
            {/* Photos have no transport of their own, so the one control
                that makes sense in a slideshow gets its own button. */}
            <button
              className="photo-fullscreen"
              onClick={toggleFullscreen}
              title="Fullscreen (f)"
            >
              {isFull ? "⤡" : "⤢"}
            </button>
          </>
        ) : isAudio ? (
          <AudioPlayer
            file={file}
            audio={audio}
            source={
              play
                ? { params: play.params, collection: play.collection, index: play.index }
                : undefined
            }
          />
        ) : (
          <Player
            key={file.id}
            ref={playerRef}
            file={file}
            autoPlay={videoAutoPlay}
            onEnded={onEnded}
            isFullscreen={isFull}
            onToggleFullscreen={toggleFullscreen}
            // A modal owns the keyboard while it is open.
            keysEnabled={!showEdit && !showRename && !showAddColl && !showDelete && !showMove && !showOrganize && !showRefresh && !metaModal && !showMovConvert && !showEncodeApply && !showTranscribe}
            // Only the Chapters tab watches the playhead. Wiring this
            // unconditionally would re-render the metadata panels several
            // times a second for nothing.
            onTime={activeTab === "chapters" ? setPlayhead : undefined}
          />
        )}
        {/* Fullscreen hides everything outside this frame, which used to
            include the whole session row — so a fullscreen slideshow could
            not be shuffled, paused or paced, and did not say where it was.
            The row itself deliberately stays outside (video's HUD owns that
            edge windowed); this is a second, fullscreen-only rendering of
            the same element, fading with the rest of the chrome. */}
        {isPhoto && isFull && sessionBar && (
          <div className="media-session-overlay">{sessionBar}</div>
        )}
      </div>
      {sessionBar && !(isPhoto && isFull) && (
        <div className="player-controls">{sessionBar}</div>
      )}
      <div className="media-tabs" role="tablist">
        {tabs.map((t) => (
          <button
            key={t.key}
            role="tab"
            aria-selected={activeTab === t.key}
            className={activeTab === t.key ? "active" : ""}
            onClick={() => setTab(t.key)}
          >
            {t.label}
          </button>
        ))}
      </div>
      <div className="media-panel">
        {activeTab === "chapters" ? (
          <ChapterList
            chapters={chapters}
            activeIndex={activeChapterIndex(chapters, playhead)}
            onSeek={(t) => playerRef.current?.seek(t)}
          />
        ) : activeTab === "raw" ? (
          <RawPanel id={id} />
        ) : (
          <dl className="kv">
            {TAG_FIELDS.map((f) =>
              file[f] !== undefined ? (
                <FieldRow key={f} label={prettyLabel(f)} value={String(file[f])} />
              ) : null
            )}
            {tech.map(([k, v]) => (v ? <FieldRow key={k} label={k} value={v} /> : null))}
            {file.keywords && file.keywords.length > 0 && (
              <FieldRow label="Keywords" value={file.keywords.join(", ")} />
            )}
            {file.place &&
              (() => {
                const name = [
                  file.place.sublocation,
                  file.place.city,
                  file.place.state,
                  file.place.country,
                ]
                  .filter(Boolean)
                  .join(", ");
                return name ? <FieldRow label="Place" value={name} /> : null;
              })()}
            {file.gps_lat !== undefined && file.gps_lon !== undefined && (
              <>
                <dt>Location</dt>
                <dd>
                  <a
                    href={`https://www.openstreetmap.org/?mlat=${file.gps_lat}&mlon=${file.gps_lon}#map=16/${file.gps_lat}/${file.gps_lon}`}
                    target="_blank"
                    rel="noreferrer"
                  >
                    {file.gps_lat.toFixed(5)}, {file.gps_lon.toFixed(5)}
                  </a>
                </dd>
              </>
            )}
          </dl>
        )}
      </div>
    </div>
  );
}

function FieldRow({ label, value }: { label: string; value: string }) {
  return (
    <>
      <dt>{label}</dt>
      <dd>{value}</dd>
    </>
  );
}

// RawPanel shows the full stored document as JSON — a transparency view
// and a reference for metadata editing. It was a modal; as a tab it costs
// nothing to reach and nothing to dismiss. The fetch is still lazy,
// because the panel only mounts once the tab is selected.
function RawPanel({ id }: { id: string }) {
  const [raw, setRaw] = useState<Record<string, unknown>>();
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    setRaw(undefined);
    setError("");
    api.fileRaw(id).then(setRaw).catch((e) => setError(String(e.message ?? e)));
  }, [id]);

  if (error) return <div className="empty">{error}</div>;
  if (!raw) return <div className="empty">Loading…</div>;

  const json = JSON.stringify(raw, null, 2);
  const copy = () => {
    navigator.clipboard.writeText(json).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  };

  return (
    <div className="raw-panel">
      <button className="raw-copy" onClick={copy}>
        {copied ? "Copied" : "Copy"}
      </button>
      <pre>{json}</pre>
    </div>
  );
}

// InlineRating makes the star row under the title directly settable, so
// rating a library costs one click per file instead of opening (and
// dismissing) the edit modal for each — the difference between usable and
// not when working through a photo roll. Keys 0-5 do the same without
// reaching for the mouse.
//
// It PATCHes only {rating}, so no other tag is touched, and it hands the
// refreshed record back so the detail page and the results list both
// reflect it.
function InlineRating({
  file,
  keysEnabled,
  onSaved,
}: {
  file: MediaFile;
  keysEnabled: boolean;
  onSaved: (updated: MediaFile) => void;
}) {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const value = file.rating ?? 0;

  const apply = useCallback(
    async (next: number) => {
      if (next === value) return;
      setSaving(true);
      setError("");
      try {
        onSaved(await api.updateFile(file.id, { rating: next }));
      } catch (e) {
        setError(String((e as Error).message ?? e));
      } finally {
        setSaving(false);
      }
    },
    [file.id, value, onSaved]
  );

  useEffect(() => {
    if (!keysEnabled) return;
    const onKey = (e: KeyboardEvent) => {
      // Never hijack a real shortcut, or a digit the user is typing into
      // a form field (the edit modal's inputs, the search box).
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const el = e.target as HTMLElement | null;
      if (
        el &&
        (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.isContentEditable)
      ) {
        return;
      }
      if (e.key >= "0" && e.key <= "5") {
        e.preventDefault();
        void apply(Number(e.key));
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [apply, keysEnabled]);

  return (
    <span className="inline-rating" aria-busy={saving}>
      <StarPicker value={value} onChange={(n) => void apply(n)} />
      <span className="hint"> press 0–5</span>
      {error && <span className="edit-error"> {error}</span>}
    </span>
  );
}

// EditKey is a directly-editable descriptive tag. These round-trip
// cleanly through the same MP4 ilst atoms the scanner reads (via
// kid3-cli). catalog_number (freeform ---- ) is not writable by name yet,
// so it stays display-only.
type EditKey =
  | "title"
  | "artist"
  | "album"
  | "album_artist"
  | "genre"
  | "comment"
  | "date"
  | "track"
  | "keywords"
  | "gps";

// splitKeywords parses the comma-separated editor input into a list. The
// server normalizes (trims, lowercases, dedupes), so this only needs to
// split; an empty string yields an empty list (which clears the tag).
function splitKeywords(s: string): string[] {
  return s
    .split(",")
    .map((k) => k.trim())
    .filter(Boolean);
}

// BASE_FIELDS apply to any editable video/audio file. Track is audio-
// only (it lives in the trkn atom / audio subdocument) and is appended
// for audio in EditModal.
const BASE_FIELDS: { key: EditKey; label: string }[] = [
  { key: "title", label: "Title" },
  { key: "artist", label: "Artist" },
  { key: "album", label: "Album" },
  { key: "album_artist", label: "Album Artist" },
  { key: "genre", label: "Genre" },
  { key: "comment", label: "Comment" },
  { key: "date", label: "Date" },
  { key: "keywords", label: "Keywords" },
];

// PHOTO_FIELDS is deliberately narrower: only tags exiftool writes that
// the scanner reads back from a photo. Artist/album/album_artist/genre are
// never read from photo files, and a photo's album is derived from its
// parent directory, so editing any of them would appear to work until the
// next rescan discarded it. The server rejects them outright.
//
// "comment" is the XMP/EXIF description, so it is labelled Description
// here — the tag the rest of the photo world calls it.
const PHOTO_FIELDS: { key: EditKey; label: string }[] = [
  { key: "title", label: "Title" },
  { key: "comment", label: "Description" },
  { key: "date", label: "Date" },
  { key: "keywords", label: "Keywords" },
  // Location is the one field that runs the other way: every other photo
  // field is a narrowing of the video/audio set, while this one exists for
  // photos alone. A video's coordinate lives in an MP4 atom the tag writer
  // cannot reach, so the server rejects it for video and audio.
  { key: "gps", label: "Location" },
];

// fieldsForKind picks the editable fields for a file's own kind.
// Video takes a location as of 2026-08-27 (exiftool writes the QuickTime
// atoms), audio deliberately does not — a capture location on a music file is
// not a fact about anything, and the server rejects it.
function fieldsForKind(kind: string): { key: EditKey; label: string }[] {
  if (kind === "photo") return PHOTO_FIELDS;
  if (kind === "audio")
    return [...BASE_FIELDS, { key: "track" as EditKey, label: "Track Number" }];
  return [...BASE_FIELDS, { key: "gps" as EditKey, label: "Location" }];
}

// EditModal edits a file's descriptive tags and star rating. Save PATCHes
// /api/files/{id}, which writes the tags into the file (kid3-cli for
// video/audio, exiftool for photos) and re-reads it; the refreshed record
// flows back via onSaved. An empty field clears that tag; rating 0 clears
// the rating. Only the fields shown here are written — any other tags
// (e.g. cover art) are preserved.
function EditModal({
  file,
  kind,
  onClose,
  onSaved,
}: {
  file: MediaFile;
  kind: string;
  onClose: () => void;
  onSaved: (updated: MediaFile) => void;
}) {
  const fields = useMemo(() => fieldsForKind(kind), [kind]);
  const [form, setForm] = useState<Record<string, string>>(() => {
    const init: Record<string, string> = {};
    for (const { key } of fields) {
      if (key === "keywords") {
        init[key] = (file.keywords ?? []).join(", ");
        continue;
      }
      if (key === "gps") {
        // Rendered in the same form the field accepts, so an unedited
        // location is written back exactly as it was read.
        init[key] =
          file.gps_lat !== undefined && file.gps_lon !== undefined
            ? formatCoordinates(file.gps_lat, file.gps_lon)
            : "";
        continue;
      }
      const v = file[key as keyof MediaFile];
      init[key] = v === undefined || v === null ? "" : String(v);
    }
    return init;
  });
  const [rating, setRating] = useState(file.rating ?? 0);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  // The location as it was seeded, so an untouched one is not resent.
  //
  // ⚠️ Every other field round-trips losslessly — the form holds the exact
  // stored string — but a location is *formatted* to five decimals for
  // display. Sending it back unchanged would rewrite the coordinate at that
  // precision, so editing a title would quietly truncate a location the user
  // never touched. Comparing against the seed keeps the write to the field
  // that actually changed.
  const initialGps = useRef(
    file.gps_lat !== undefined && file.gps_lon !== undefined
      ? formatCoordinates(file.gps_lat, file.gps_lon)
      : ""
  );
  // Tracks whether a save was attempted this session. If so, dismissing the
  // dialog (overlay click / ✕ / Escape) must reconcile the detail + list with
  // the server rather than discarding — see dismiss().
  const saved = useRef(false);

  const save = async () => {
    // A coordinate is checked here so a typo is caught while the value is
    // still on screen. The server checks it again — that is the real gate —
    // but its message would arrive after the modal had already committed to
    // saving, and a wrong location is written into the file permanently.
    if (form.gps?.trim()) {
      const parsed = parseCoordinates(form.gps);
      if ("error" in parsed) {
        setError(parsed.error);
        return;
      }
    }
    setSaving(true);
    setError("");
    saved.current = true;
    try {
      const patch: Parameters<typeof api.updateFile>[1] = { rating };
      for (const [k, v] of Object.entries(form)) {
        if (k === "keywords") patch.keywords = splitKeywords(v);
        else (patch as Record<string, unknown>)[k] = v;
      }
      if (form.gps === initialGps.current) delete patch.gps;
      const updated = await api.updateFile(file.id, patch);
      onSaved(updated);
    } catch (e) {
      setError(String((e as Error).message ?? e));
      setSaving(false);
    }
  };

  // Dismissing the dialog is treated the same as completing the edit: if a
  // save was attempted, the write may have persisted server-side even when the
  // happy path never propagated (a lost/errored response leaves the modal
  // open). Re-read the record and push it to the detail page + results list so
  // clicking outside reflects the edit; otherwise just close.
  const dismiss = () => {
    if (!saved.current) {
      onClose();
      return;
    }
    api.file(file.id).then(onSaved).catch(() => onClose());
  };

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
    // dismiss closes over refs/stable callbacks; re-binding each render is fine.
  });

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Edit metadata</span>
          <div className="modal-actions">
            <button onClick={save} disabled={saving}>
              {saving ? "Saving…" : "Save"}
            </button>
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>
        {error && <div className="empty">{error}</div>}
        <div className="edit-form">
          {fields.map(({ key, label }) => (
            <label key={key} className="edit-field">
              <span>
                {label}
                {key === "gps" && <em className="muted"> — {GPS_HINT}</em>}
              </span>
              {key === "comment" ? (
                <textarea
                  value={form[key]}
                  rows={2}
                  onChange={(e) => setForm((f) => ({ ...f, [key]: e.target.value }))}
                />
              ) : (
                <input
                  type="text"
                  value={form[key]}
                  placeholder={
                    key === "keywords"
                      ? "comma, separated, tags"
                      : key === "gps"
                        ? GPS_PLACEHOLDER
                        : undefined
                  }
                  onChange={(e) => setForm((f) => ({ ...f, [key]: e.target.value }))}
                />
              )}
            </label>
          ))}
          <label className="edit-field">
            <span>Rating</span>
            <StarPicker value={rating} onChange={setRating} />
          </label>
        </div>
      </div>
    </div>
  );
}

// RenameModal renames a single file in place, editing only its basename (the
// directory is unchanged — relocating is the Move action's job). It is
// deliberately a detail-page-only action: renaming is never a bulk operation,
// so it has no place in the selection bar. Save POSTs /api/files/{id}/rename,
// which renames the bytes on disk and rewrites the index row while preserving
// the record id (and thus rating, tags, and collection membership); the
// refreshed record flows back via onSaved. The extension is editable, but the
// server rejects a name whose extension names no media kind the library holds.
function RenameModal({
  file,
  onClose,
  onSaved,
}: {
  file: MediaFile;
  onClose: () => void;
  onSaved: (updated: MediaFile) => void;
}) {
  const current = file.path.split("/").pop() ?? file.path;
  const [name, setName] = useState(current);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  const save = async () => {
    const trimmed = name.trim();
    if (!trimmed || trimmed === current) {
      onClose();
      return;
    }
    setSaving(true);
    setError("");
    try {
      onSaved(await api.renameFile(file.id, trimmed));
    } catch (e) {
      setError(String((e as Error).message ?? e));
      setSaving(false);
    }
  };

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Rename file</span>
          <div className="modal-actions">
            <button onClick={() => void save()} disabled={saving}>
              {saving ? "Saving…" : "Save"}
            </button>
            <button className="modal-close" onClick={onClose} aria-label="Close">
              ✕
            </button>
          </div>
        </div>
        {error && <div className="empty">{error}</div>}
        <div className="edit-form">
          <label className="edit-field">
            <span>Filename</span>
            <input
              type="text"
              value={name}
              autoFocus
              onChange={(e) => setName(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void save();
              }}
            />
          </label>
          <p className="hint">
            The file stays in the same folder — only the name changes. Its
            rating, tags, and collections are preserved.
          </p>
        </div>
      </div>
    </div>
  );
}
