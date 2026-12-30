import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  Collection,
  formatDuration,
  formatSize,
  Library,
  MediaFile,
  mediaVersion,
  noVideoStream,
  PhotoFormat,
  prettyLabel,
  SessionInfo,
  viewTier,
} from "./api";
import { PhotoView, PhotoViewHandle } from "./photoview";
import { useCapability } from "./capabilities";
import { audioCutSupported } from "./audiocut";
import {
  MenuBar,
  MenuButton,
  MenuHeading,
  MenuItem,
  MenuNote,
  MenuSeparator,
  Stars,
  StarPicker,
  fileKind,
  InfoIcon,
} from "./components";
import { chapterThumbOffset } from "./chapterthumbs";
import { ShortcutsHelp } from "./shortcutshelp";
import { shortcutsFor } from "./shortcuts";
import { AddToCollectionModal } from "./collections";
import { DeleteModal } from "./deletefiles";
import { MoveModal } from "./movefiles";
import { ConvertModal, FORMAT_LABELS } from "./convertfiles";
import { OrganizeModal } from "./organize";
import { RefreshModal } from "./refreshfiles";
import { ValidateModal } from "./validatefiles";
import { RepairModal } from "./repairfile";
import { ArtworkLookupDialog, useArtworkLookup } from "./artworklookupdialog";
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
  PlayerPosition,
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
  collection: collectionId,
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
  // The collection this page was opened from (a collection-scoped route,
  // or a collection play session). On such a page the File menu offers
  // "Remove from collection" and never Delete…: the intent there is to take
  // the file out of the collection, and a library delete beside it trashed
  // the file for everyone. Delete stays on library and search pages.
  collection?: string;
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
  // The collection this page was opened from, fetched for its role: only
  // its owner or an admin grantee may remove a member.
  const [coll, setColl] = useState<Collection>();
  useEffect(() => {
    setColl(undefined);
    if (!collectionId) return;
    let live = true;
    api
      .collection(collectionId)
      .then((c) => live && setColl(c))
      .catch(() => {}); // no role, no Remove entry; Delete stays hidden regardless
    return () => {
      live = false;
    };
  }, [collectionId]);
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
  const [showArtwork, setShowArtwork] = useState(false);
  // The convert target, or null when the modal is closed — the button
  // pressed is what names the format, so there is nothing to choose inside.
  const [convertTo, setConvertTo] = useState<PhotoFormat | null>(null);
  const [showShortcuts, setShowShortcuts] = useState(false);
  // Rotation (TC-0242): the files with a request in flight, what the server
  // said about the last one, and how many times the file on screen has been
  // turned here, which is what starts PhotoView over and remounts Player.
  const canTransform = useCapability("files.transform");
  const canCutAudio = useCapability("audio.cut");
  const [rotating, setRotating] = useState<ReadonlySet<string>>(new Set());
  const [rotateNotice, setRotateNotice] = useState<{ id: string; text: string }>();
  const [turn, setTurn] = useState(0);
  // Where the player was when its video was turned, for the one replacing it.
  const [resume, setResume] = useState<{ id: string; turn: number; at: PlayerPosition }>();
  // Spent once the viewer leaves the file: coming back starts it over.
  useEffect(() => setResume(undefined), [id]);
  const turnRef = useRef(turn);
  turnRef.current = turn;
  // The id on screen now, for a response that lands after a queue step.
  const idRef = useRef(id);
  idRef.current = id;
  // Every dialog this page can open, in one flag: an open modal owns the
  // keyboard, so each key binding on the page (player, photo, rating,
  // ?/e) stands down while it is true.
  const anyModal =
    showEdit || showRename || showAddColl || showDelete || showMove || showOrganize ||
    showRefresh || metaModal || showMovConvert || showEncodeApply || showTranscribe ||
    showArtwork || convertTo !== null || showShortcuts;
  // Whether `e` may open Edit metadata, written during render once the file
  // (and so the viewer's rights over it) is known; the key effect below
  // runs before that point and reads it through the ref.
  const canEditMetaRef = useRef(false);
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
    setShowArtwork(false);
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
  // Online artwork lookup (TC-0228): offered for audio to someone who may
  // edit it, and only once the server has the feature and an admin has
  // turned it on. While off the entry is hidden, not disabled: Tools ›
  // Album art is the one place that advertises the feature.
  const artworkLookup = useArtworkLookup(
    kind === "audio" && !!file && (session.admin || session.roles?.[file.library] === "admin")
  );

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
        new Image().src = api.viewURL(n.id, mediaVersion(n), viewTier());
      }
    }
  }, [isPhoto, inSession, play, queue, libMounted]);

  // ←/→ step the queue for photos, which have no player to collide with,
  // and `f` toggles fullscreen the way it does in the video transport.
  // Video and audio keep the arrows for seeking (Player binds them), so
  // there the queue arrows stay click-only. An open modal owns the
  // keyboard — the guard InlineRating established.
  useEffect(() => {
    if (!isPhoto || anyModal) {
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
      // Arrows step the queue at fit and pan the image while zoomed: to
      // someone who has magnified a photo, "→" means move across it, not
      // "next". There is no key back to fit: `0` belongs to the rating (it
      // used to do both, and clearing a photo's rating to un-zoom it was
      // not a trade anyone would choose), Escape belongs to the browser in
      // fullscreen, and `-` or the Fit button get there.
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
  }, [isPhoto, inSession, photoZoomed, anyModal, toggleFullscreen]);

  // Page-wide keys for every kind: `?` lists the shortcuts and `e` opens
  // Edit metadata. Listed in shortcuts.ts with the rest.
  useEffect(() => {
    if (anyModal) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const el = e.target as HTMLElement | null;
      if (
        el &&
        (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.isContentEditable)
      ) {
        return;
      }
      if (e.key === "?") {
        e.preventDefault();
        setShowShortcuts(true);
      } else if (e.key === "e" && canEditMetaRef.current) {
        e.preventDefault();
        setShowEdit(true);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [anyModal]);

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
  const lib = libs.find((l) => l.id === file.library);
  const libHasStructure = !!lib?.structure;
  canEditMetaRef.current = canEdit && !!writable;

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

  // A rotation is relative, so it is sent once and never retried. On a
  // failure the outcome may be unknown (a lost response, or a file written
  // and not re-indexed), so the record is re-read either way.
  const rotate = async (degrees: 90 | -90) => {
    const before = file;
    setRotating((s) => new Set(s).add(before.id));
    setRotateNotice(undefined);
    let after: MediaFile | undefined;
    try {
      const res = await api.rotateFile(before.id, degrees);
      after = res.file;
      if (res.notes.length > 0) setRotateNotice({ id: before.id, text: res.notes.join(" ") });
    } catch (e) {
      setRotateNotice({ id: before.id, text: `Not rotated: ${String((e as Error).message ?? e)}` });
      after = await api.file(before.id).catch(() => undefined);
    }
    if (after) {
      const updated = after;
      // Only where this file's record is still held: the viewer may have
      // stepped on, and another file's record must not be overwritten.
      const swap = (f?: MediaFile) => (f?.id === updated.id ? updated : f);
      setFetched(swap);
      setStepped(swap);
      queue.replace(updated);
      onFileUpdated?.(updated);
      if (idRef.current === updated.id && mediaVersion(updated) !== mediaVersion(before)) {
        const at = playerRef.current?.position();
        if (at) setResume({ id: updated.id, turn: turnRef.current + 1, at });
        setTurn(turnRef.current + 1);
        // A slideshow gives the redrawn photo a whole dwell again.
        setLoadedId("");
      }
    }
    setRotating((s) => {
      const next = new Set(s);
      next.delete(before.id);
      return next;
    });
  };
  // The formats whose orientation flag the server rewrites.
  const rotatable =
    canTransform &&
    ((isPhoto && /\.(jpe?g|heic|heif|png)$/i.test(file.path)) ||
      (isVideo && /\.(mp4|m4v|mov)$/i.test(file.path)));

  const chapters = file.chapters ?? [];
  // Pictures beside the chapters, where a frame can be had. They wait for
  // the library's record: asking with a guessed offset would render a second
  // set once the real one arrived.
  const chapterThumbs =
    isVideo && mounted && !noVideoStream(file) && lib && lib.chapter_thumbnails !== false
      ? { file, offset: chapterThumbOffset(lib) }
      : undefined;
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

  // The action row: one primary button (Edit metadata, the most used
  // action) and three menus. File is what you do *to the file* (download,
  // rename, move, collect, delete); Edit is what you author (metadata,
  // chapters, subtitles, thumbnail, cuts); Tools is what the machine runs
  // over its bytes (convert, encode, transcribe, check, repair, metadata
  // sync). The same three lists feed the narrow-screen ⋯, so the two
  // layouts cannot offer different actions.
  //
  // Gates, unchanged from the buttons and ⋯ menu these replaced: Edit-menu
  // editors need a writable library; anything that reads or rewrites the
  // file's bytes also needs it mounted ("byte"). Download needs only the
  // mount. A disabled item is still listed, and its menu says why once.
  const byte = !!(writable && mounted);
  const nav = (hash: string) => () => {
    window.location.hash = hash;
  };
  // Membership only: reversible by adding it back, so no confirmation, the
  // same as the collection page's own remove. Leaves like a delete does,
  // since the file is no longer in the collection this page came from.
  const canRemoveFromColl = !!coll && (coll.role === "owner" || coll.role === "admin") &&
    coll.membership !== "dynamic";
  const removeFromColl = () => {
    if (!coll) return;
    api
      .removeCollectionItem(coll.id, id)
      .then(onBack)
      .catch((e) => setError(String(e.message ?? e)));
  };
  const fileEntries: MenuEntry[] = [
    {
      label: "Download",
      enabled: mounted,
      // The server marks the response as an attachment, so this downloads
      // the raw file rather than navigating the page.
      onSelect: () => (window.location.href = api.downloadURL(id, mediaVersion(file))),
    },
    ...(isPhoto && isHeic
      ? [{ label: "Download JPG", enabled: mounted, onSelect: () => (window.location.href = api.jpegURL(id, mediaVersion(file))) }]
      : []),
    ...(hasSubtitles
      ? [
          {
            label: "Download subtitles",
            enabled: mounted,
            // v1: the default track only (server prefers the one it wrote,
            // else the first one), as VTT. No per-track submenu yet for a
            // file with more than one — narrow on purpose, revisit if that
            // turns out to matter.
            onSelect: () =>
              (window.location.href = api.subtitlesURL(id, undefined, "vtt", true)),
          },
        ]
      : []),
    SEP,
    ...(canEdit ? [{ label: "Rename…", enabled: byte, onSelect: () => setShowRename(true) }] : []),
    ...(canEdit && moveTargets.length > 0
      ? [{ label: "Move to folder…", enabled: byte, onSelect: () => setShowMove(true) }]
      : []),
    ...(canEdit && libHasStructure
      ? [{ label: "Organize…", enabled: byte, onSelect: () => setShowOrganize(true) }]
      : []),
    { label: "Add to collection…", onSelect: () => setShowAddColl(true) },
    ...(canRemoveFromColl
      ? [{ label: "Remove from collection", onSelect: removeFromColl }]
      : []),
    SEP,
    ...(canEdit && !collectionId
      ? [{ label: "Delete…", enabled: byte, danger: true, onSelect: () => setShowDelete(true) }]
      : []),
  ];
  const editEntries: MenuEntry[] = canEdit
    ? [
        { label: "Edit metadata…", enabled: !!writable, shortcut: "E", onSelect: () => setShowEdit(true) },
        SEP,
        ...(rotatable
          ? ([
              ["Rotate right", 90],
              ["Rotate left", -90],
            ] as const).map(([label, degrees]) => ({
              label,
              enabled: byte,
              busy: rotating.has(id),
              onSelect: () => void rotate(degrees),
            }))
          : []),
        ...(isVideo
          ? [
              {
                label: "Edit chapters",
                enabled: !!writable,
                onSelect: nav(chaptersHref ?? `#/file/${id}/chapters`),
              },
              // Every video, with or without a track: the editor is also
              // where a track is started (Add track). A container that
              // cannot carry one is explained there, not here, since this
              // menu's one disabled-reason line is about the library.
              {
                label: "Edit subtitles",
                enabled: byte,
                onSelect: nav(subtitlesHref ?? `#/file/${id}/subtitles`),
              },
              {
                label: "Pick thumbnail",
                enabled: !!writable,
                onSelect: nav(thumbnailHref ?? `#/file/${id}/thumbnail`),
              },
              { label: "Cut video", enabled: !!writable, onSelect: nav(cutHref ?? `#/file/${id}/cut`) },
            ]
          : []),
        // Audio: shown for every track, enabled for the formats the server
        // cuts (audioCutSupported) once it says it can (audio.cut).
        ...(isAudio
          ? [
              {
                label: "Cut audio",
                enabled: !!writable && audioCutSupported(file.path) && canCutAudio,
                onSelect: nav(cutHref ?? `#/file/${id}/cut`),
              },
            ]
          : []),
      ]
    : [];
  const toolEntries: MenuEntry[] = canEdit
    ? [
        // Converting re-encodes the photo and retires the original into the
        // trash, so it takes the byte gate, not just the editor's.
        ...convertTargets.map((f) => ({
          label: `Convert to ${FORMAT_LABELS[f]}…`,
          enabled: byte,
          onSelect: () => setConvertTo(f),
        })),
        // .mov cannot carry an embedded thumbnail cover at all — ffmpeg's
        // "mov" muxer flavor silently drops it — so converting to .mp4 first
        // is the only way a .mov file ever gets a picked thumbnail; an .mkv
        // usually holds an .mp4's own streams in another wrapper. Streams
        // are copied, never re-encoded (convert.LosslessSource).
        ...(isVideo && /\.(mov|mkv)$/i.test(file.path)
          ? [{ label: "Convert to MP4…", enabled: byte, onSelect: () => setShowMovConvert(true) }]
          : []),
        // Re-encodes the picture to h265 against a stored profile; an
        // encoding profile has no meaning for audio or photos. Any video
        // container is accepted, and the pass names a refusal per file
        // rather than the client duplicating the check.
        ...(isVideo
          ? [{ label: "Encode…", enabled: byte, onSelect: () => setShowEncodeApply(true) }]
          : []),
        // Whisper writes a mov_text track, which only an MP4-family container
        // can hold; an unsupported container still shows the action and the
        // server names the remedy in its refusal.
        ...(isVideo || isAudio
          ? [
              {
                label: "Transcribe speech to text…",
                enabled: byte,
                onSelect: () => setShowTranscribe(true),
              },
            ]
          : []),
        // Finds a cover (and missing album, genre, year) in the online
        // catalogs and writes it into the file, so it takes the byte gate.
        ...(isAudio && artworkLookup
          ? [{ label: "Artwork Lookup…", enabled: byte, onSelect: () => setShowArtwork(true) }]
          : []),
        { heading: "Check" },
        {
          label: "Validate (check for damage)…",
          enabled: byte,
          onSelect: () => setShowValidate(true),
        },
        // Fixes known structural problems (docs/user/repair.md) on a copy
        // that replaces the file — never a re-encode. The dialog checks the
        // file live, so it also answers "is anything wrong?" for a file
        // Validate never flagged.
        ...(isVideo || isAudio
          ? [{ label: "Repair file…", enabled: byte, onSelect: () => setShowRepair(true) }]
          : []),
        { heading: "Metadata sync" },
        {
          label: "Refresh metadata from file…",
          enabled: byte,
          onSelect: () => setShowRefresh(true),
        },
        // Writes the tags the index still holds back into the file — for a
        // file replaced by one another app stripped. The confirm says when
        // it is useful: only before anything re-reads the file.
        {
          label: "Set file metadata from database…",
          enabled: byte,
          onSelect: () => {
            if (!window.confirm(RESTORE_META_CONFIRM)) return;
            setRestoreMeta({ running: true });
            api
              .restoreMetadata(id)
              .then((result) => setRestoreMeta({ result }))
              .catch((e) => setRestoreMeta({ error: String(e.message ?? e) }));
          },
        },
      ]
    : [];
  const menus: { name: string; entries: MenuEntry[] }[] = [
    { name: "File", entries: fileEntries },
    { name: "Edit", entries: editEntries },
    { name: "Tools", entries: toolEntries },
  ].filter((m) => tidyEntries(m.entries).some(isItem));

  const displayName = file.title ?? file.path.split("/").pop();

  return (
    <div className="detail">
      {/* Pinned to the top of the scrolling .content pane so Back, the
          rating and the actions stay reachable from the Details tab far
          below the media. Two rows: Back, pencil, stars, then the title,
          which takes the rest of the row and truncates; then the menus from
          the left edge like an app's menu bar. The controls come before the
          title so they sit in the same place for every file (only the
          stars' "clear" comes and goes, and it shifts the title alone). */}
      <div className="detail-sticky">
        <div className="detail-titlebar">
          <a className="back" href={backHref} onClick={onBack}>
            ← {backLabel}
          </a>
          {/* Edit metadata is the most used action, so it sits beside the
              title as a bare pencil. Icons are inline SVG rather than
              glyphs, which render inconsistently (⌨ drew as a dash). */}
          {canEdit && (
            <button
              className="icon-btn detail-edit"
              disabled={!writable}
              title={writable ? "Edit metadata (E)" : disabledEditTitle}
              aria-label="Edit metadata"
              aria-keyshortcuts="E"
              onClick={() => setShowEdit(true)}
            >
              <PencilIcon />
            </button>
          )}
          <div className="detail-rating">
            {canEdit && writable && mounted ? (
              <InlineRating
                file={file}
                // A modal owns the keyboard while it is open, and its own
                // StarPicker is the one that should respond there.
                keysEnabled={!anyModal}
                onSaved={(updated) => {
                  setFetched(updated);
                  onFileUpdated?.(updated);
                }}
              />
            ) : (
              <Stars file={file} />
            )}
          </div>
          <h2 title={displayName}>{displayName}</h2>
        </div>
        <div className="detail-menurow">
          <div className="detail-actions">
            <MenuBar label="File actions" className="detail-menubar">
              {menus.map((m) => (
                <MenuButton key={m.name} text={m.name}>
                  {(close) => renderEntries(m.entries, close, disabledEditTitle)}
                </MenuButton>
              ))}
            </MenuBar>
            {/* Narrow screens: the same three lists in one ⋯, each under its
                menu's name. */}
            <div className="detail-compact-menu">
              <MenuButton label="Actions">
                {(close) =>
                  menus.map((m) => (
                    <div key={m.name} className="menu-section">
                      <MenuHeading>{m.name}</MenuHeading>
                      {renderEntries(m.entries, close, undefined, true)}
                    </div>
                  ))
                }
              </MenuButton>
            </div>
          </div>
          <button
            className="icon-btn detail-keys"
            aria-label="Keyboard shortcuts"
            title="Keyboard shortcuts (?)"
            onClick={() => setShowShortcuts(true)}
          >
            <InfoIcon />
          </button>
        </div>
        {rotateNotice?.id === id && (
          <div className="form-error" role="alert">
            {rotateNotice.text}
          </div>
        )}
      </div>
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. Playback,
          download, and editing are unavailable; the indexed metadata below is
          still shown. Reconnect the source to restore full access.
        </div>
      )}
      {showShortcuts && (
        <ShortcutsHelp
          groups={shortcutsFor(kind === "audio" ? "audio" : kind === "photo" ? "photo" : "video", {
            session: inSession,
            chapters: chapters.length > 0,
            noChapters: chapters.length === 0,
            subtitles: hasSubtitles,
            rate: canEdit && !!writable && mounted,
            edit: canEdit && !!writable,
          })}
          onClose={() => setShowShortcuts(false)}
        />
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
      {showArtwork && artworkLookup && (
        <ArtworkLookupDialog
          file={file}
          state={artworkLookup}
          username={session.username}
          onClose={() => setShowArtwork(false)}
          onApplied={(f) => {
            setFetched(f);
            onFileUpdated?.(f);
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
              turn={turn}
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
            // A player takes its stream URL once, so a rotated video needs
            // a new one; the turn, not the version, which a rating changes.
            key={`${file.id}:${turn}`}
            ref={playerRef}
            file={file}
            resume={resume?.turn === turn && resume.id === file.id ? resume.at : undefined}
            autoPlay={videoAutoPlay}
            onEnded={onEnded}
            isFullscreen={isFull}
            onToggleFullscreen={toggleFullscreen}
            // A modal owns the keyboard while it is open.
            keysEnabled={!anyModal}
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
            thumbs={chapterThumbs}
            onSeek={(t) => playerRef.current?.seek(t)}
          />
        ) : activeTab === "raw" ? (
          <RawPanel id={id} version={mediaVersion(file)} />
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
function RawPanel({ id, version }: { id: string; version: string }) {
  const [raw, setRaw] = useState<Record<string, unknown>>();
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    setRaw(undefined);
    setError("");
    api.fileRaw(id, version).then(setRaw).catch((e) => setError(String(e.message ?? e)));
  }, [id, version]);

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

// Icons for the title row, drawn with currentColor so they follow the
// button's colour states.
function PencilIcon() {
  return (
    <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
      strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M12 20h9" />
      <path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z" />
    </svg>
  );
}

// MenuEntry is one line of the media view's action menus: an action, a
// separator, or a section heading. The lists are data so that the menu
// bar and the narrow-screen ⋯ render the same actions.
type MenuEntry =
  | {
      label: string;
      onSelect: () => void;
      // Undefined means enabled.
      enabled?: boolean;
      // Disabled for the moment, while a request is in flight: unlike
      // enabled, not something the menu's reason line explains.
      busy?: boolean;
      danger?: boolean;
      shortcut?: string;
    }
  | { sep: true }
  | { heading: string };

const SEP: MenuEntry = { sep: true };

function isItem(e: MenuEntry): e is Extract<MenuEntry, { label: string }> {
  return "label" in e;
}

// tidyEntries drops the separators and headings that conditional items
// leave stranded: a heading with no item under it, a separator at either
// end, or two in a row.
function tidyEntries(entries: MenuEntry[]): MenuEntry[] {
  const out: MenuEntry[] = [];
  entries.forEach((e, i) => {
    if ("heading" in e) {
      const next = entries.slice(i + 1).find((n) => isItem(n) || "heading" in n);
      if (next && isItem(next)) out.push(e);
      return;
    }
    if ("sep" in e) {
      if (out.length > 0 && !("sep" in out[out.length - 1])) out.push(e);
      return;
    }
    out.push(e);
  });
  while (out.length > 0 && "sep" in out[out.length - 1]) out.pop();
  return out;
}

// renderEntries draws one menu's entries. `reason` is shown once at the top
// when any item is disabled, instead of under each one. `flat` turns
// headings into separators, for the ⋯ that already heads each section with
// its menu's name.
function renderEntries(
  entries: MenuEntry[],
  close: () => void,
  reason?: string,
  flat?: boolean
): React.ReactNode {
  const list = tidyEntries(entries);
  const anyDisabled = list.some((e) => isItem(e) && e.enabled === false);
  return (
    <>
      {reason && anyDisabled && <MenuNote>{reason}</MenuNote>}
      {list.map((e, i) => {
        if ("sep" in e) return <MenuSeparator key={`sep${i}`} />;
        if ("heading" in e)
          return flat ? (
            <MenuSeparator key={`h${i}`} />
          ) : (
            <MenuHeading key={`h${i}`}>{e.heading}</MenuHeading>
          );
        return (
          <MenuItem
            key={e.label}
            label={e.label}
            danger={e.danger}
            shortcut={e.shortcut}
            disabled={e.enabled === false || e.busy}
            onClick={() => {
              close();
              e.onSelect();
            }}
          />
        );
      })}
    </>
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
    // The 0–5 keys are listed in the ? dialog (shortcuts.ts) rather than
    // in a hint beside the stars.
    <span className="inline-rating" aria-busy={saving} title="Rating (keys 0–5)">
      <StarPicker value={value} onChange={(n) => void apply(n)} />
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
