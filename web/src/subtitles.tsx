import { forwardRef, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { api, MediaFile, preciseTime, SessionInfo, SubtitleTrack, mediaVersion } from "./api";
import { useVideoRecovery } from "./playback";
import {
  defaultSubtitleTrack,
  EditorTransport,
  FINE_SECONDS,
  FRAME_SECONDS,
  MINUTE_SECONDS,
  SKIP_SECONDS,
  subtitleLabel,
  useVolume,
} from "./player";
import { Timeline } from "./waveform";
import { EditorTitlebar, fileKind, InfoIcon, Modal } from "./components";
import { ShortcutsHelp } from "./shortcutshelp";
import { SUBTITLE_EDITOR_SHORTCUTS } from "./shortcuts";
import { usePaneWidth } from "./panewidth";
import {
  isLanguageCode,
  languageName,
  SUBTITLE_LANGUAGES,
  subtitleLanguageFor,
  UNKNOWN_LANGUAGE,
} from "./languages";
import {
  cueIssues,
  decodeSubtitleBytes,
  EditCue,
  insertCueAfter,
  MAX_CUE_CHARS,
  MAX_CUE_SECONDS,
  parseSRT,
  ParseSRTError,
  parseSubtitleFile,
  renderSRT,
  splitCue,
} from "./srt";

// Seek steps are the editors' shared ones (player.tsx): ←/→ 20s,
// shift+←/→ 1 min, `,`/`.` 1s, `[`/`]` 0.1s.

// A new cue's default length, when added at the playhead with no other
// signal to size it from.
const DEFAULT_CUE_LEN = 2;

// The cue pane's width is the viewer's to set (a drag handle between the
// columns, usePaneWidth), remembered per browser. Cue text is what this
// editor is for, so the default is wider than the 640px it was fixed at.
const PANE = { storageKey: "tc-subs-pane-w", defaultW: 760, minW: 420 };

// The once-per-session gate on opening a foreign track (a subtitle track
// this server did not write — a user's own data). sessionStorage, not
// localStorage: the decision record calls this "a once-per-session gate
// when the editor opens a foreign track, not a prompt on every save",
// and a browser tab's session is exactly what sessionStorage tracks —
// closing it is what should ask again, unlike volume/rate, which persist
// forever in localStorage.
const FOREIGN_ACK_KEY = "tc-subs-foreign-ack";

// DRAFT_TRACK is selectedTrack while a new track (Add track) is being
// written: it exists only here until its first Save creates it, so it has
// no ordinal yet and nothing to fetch.
const DRAFT_TRACK = -1;

// canCarryTextTrack mirrors subwrite.Supported (its mp4Exts): the
// containers a new text subtitle track can be written into. Anything else
// has to be converted to MP4 first.
function canCarryTextTrack(path: string): boolean {
  return /\.(mp4|m4v|mov|m4a|m4b)$/i.test(path);
}

// activeCueIndex is the cue the playhead currently sits inside, or -1
// between cues — the cue-pane counterpart to player.tsx's
// activeChapterIndex, needed because a cue (unlike a chapter mark) has
// both a start and an end.
function activeCueIndex(cues: EditCue[], t: number): number {
  return cues.findIndex((c) => t >= c.start - 0.05 && t < c.end + 0.05);
}

// SubtitleEditor is a full-page subtitle authoring view: a video + shared-
// width waveform + scrub bar on the left, a scrollable cue list (or a
// raw-SRT text view) on the right. The video pane's *height* sizes itself
// (real use found a hand-sized one left most of the column unused); the
// split's *width* is a drag handle, because cue text is the primary
// editing surface and how much room it needs depends on the transcript —
// speech-to-text can put a paragraph in one cue. Modelled most closely on
// the video cutter (web/src/videocut.tsx) — the closest existing
// precedent per the enhance-subtitles item's own stage-4 note — for the
// video/waveform/scrub-bar column, and on the chapter editor for the
// write-then-reload save shape.
export function SubtitleEditor({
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
  backHref?: string;
  onSaved?: (updated: MediaFile) => void;
}) {
  const [file, setFile] = useState<MediaFile>();
  const [error, setError] = useState("");
  const [duration, setDuration] = useState(0);
  const [currentTime, setCurrentTime] = useState(0);
  const [paused, setPaused] = useState(true);
  // Bumped on every successful save: the remux rewrites the file under the
  // same id and URL, so the <video> is remounted with a versioned src (a
  // fresh element, and a URL the media cache holds no stale ranges of).
  // A bare .load() left the player unable to seek and, by firing a
  // timeupdate at 0 before metadata reloaded, overwrote the recovery
  // target so the playhead went back to the start.
  const [streamRev, setStreamRev] = useState(0);
  const videoRef = useRef<HTMLVideoElement>(null);
  const vol = useVolume(videoRef);
  const recovery = useVideoRecovery();

  // Which track (SubtitleTrack.index — the file's own subtitle-stream
  // ordinal, not a position in the filtered `subs` list below) is being
  // edited. Filled in once the file loads; see the effect below.
  const [selectedTrack, setSelectedTrack] = useState<number>();
  const [cues, setCues] = useState<EditCue[]>([]);
  // The cue list as last loaded or successfully saved — dirty compares
  // live `cues` against it, the same pattern chapters.tsx's
  // savedChapters uses.
  const [savedCues, setSavedCues] = useState<EditCue[]>([]);
  const [selectedCueIndex, setSelectedCueIndex] = useState<number | null>(null);
  const [saving, setSaving] = useState(false);
  // Bumped after every save to force a re-fetch of the just-written
  // track's text even when its ordinal (selectedTrack) didn't change —
  // the common case of a file with only one track. Cues never live in
  // `doc` (decision 10), so there is nothing in the refreshed MediaFile
  // to resync from directly; re-reading is also how the editor picks up
  // whatever the server's own normalization did (sort/renumber/min-span),
  // rather than trusting its own pre-save copy.
  const [reloadToken, setReloadToken] = useState(0);

  const [rawMode, setRawMode] = useState(false);
  const [rawText, setRawText] = useState("");
  const [rawError, setRawError] = useState("");

  const [foreignAcked, setForeignAcked] = useState(
    () => sessionStorage.getItem(FOREIGN_ACK_KEY) === "1"
  );

  const [confirmDeleteTrack, setConfirmDeleteTrack] = useState(false);
  // The shortcuts dialog (ⓘ, or ?); the key effect goes quiet while open.
  const [showKeys, setShowKeys] = useState(false);
  const [deletingTrack, setDeletingTrack] = useState(false);
  // A new track not yet saved (selectedTrack === DRAFT_TRACK), and the Add
  // track / Import dialog. The dialog's language defaults to the server
  // language.
  const [draft, setDraft] = useState<{ language: string; imported: boolean } | null>(null);
  const [addDialog, setAddDialog] = useState<"new" | "import" | null>(null);
  const showAddTrack = addDialog !== null;
  // The track imported in this editor: it is stored as the user's own, but
  // they just chose its contents, so it needs no foreign-track confirm.
  const [importedTrack, setImportedTrack] = useState<number>();
  const [serverLanguage, setServerLanguage] = useState<string>();
  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setServerLanguage(s.language))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);

  // Cue pane width (panewidth.ts). paneW is the committed width, which
  // re-measures the growing textareas; a drag only moves the CSS variable.
  const { paneW, bodyRef, bodyStyle, dividerProps } = usePaneWidth(PANE);

  useEffect(() => {
    let live = true;
    api
      .file(id)
      .then((f) => {
        if (!live) return;
        setFile(f);
        setDuration(f.duration ?? 0);
      })
      .catch((e) => setError(String(e.message ?? e)));
    return () => {
      live = false;
    };
  }, [id]);

  // Bitmap tracks are excluded entirely — the player takes the same
  // posture (finding 3/stage 1), and there is no text to edit on one.
  const subs: SubtitleTrack[] = useMemo(() => (file?.subtitles ?? []).filter((t) => !t.bitmap), [file]);

  // Pick the default track once a file with at least one editable track
  // has loaded, the same preference the player and the server apply.
  useEffect(() => {
    if (file && selectedTrack === undefined && subs.length > 0) {
      setSelectedTrack(defaultSubtitleTrack(subs));
    }
  }, [file, selectedTrack, subs]);

  // Load the selected track's cues by fetching its SRT and parsing it
  // client-side — no new read endpoint (the item's own decision): the
  // existing GET .../subtitles?format=srt is reused, and the parser this
  // needs is the same one the raw-SRT view needs anyway.
  useEffect(() => {
    if (selectedTrack === undefined || selectedTrack === DRAFT_TRACK) return;
    let live = true;
    api
      .fetchSubtitleText(id, selectedTrack)
      .then((text) => {
        if (!live) return;
        const parsed = parseSRT(text);
        setCues(parsed);
        setSavedCues(parsed);
        setSelectedCueIndex(null);
      })
      .catch((e) => {
        if (live) setError(String((e as Error).message ?? e));
      });
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, selectedTrack, reloadToken]);

  const seekTo = (t: number) => {
    const v = videoRef.current;
    if (!v) return;
    clearCueStop();
    recovery.seek(v, t);
    setCurrentTime(Math.max(0, t));
  };
  const skip = (delta: number) => {
    const v = videoRef.current;
    if (v) seekTo(recovery.position(v) + delta);
  };

  // Live scrubbing — identical to the chapter editor's own, and this
  // editor's video is always direct-play (no HLS/MSE fallback), so no
  // mode check is needed before live-seeking. Shared by both the waveform
  // and the scrub bar below.
  const wasPlayingRef = useRef(false);
  const handleScrubStart = () => {
    clearCueStop();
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

  // Cue preview: a row's ▶ plays only that cue's span, then pauses at its
  // end. cueStopRef is the end time being watched (null = not previewing);
  // a rAF loop watches it because timeupdate fires only ~4x a second, which
  // would overshoot a short cue by a quarter of a second. Anything the
  // viewer does themselves (transport play, a seek, a scrub, a pause)
  // drops the stop, so the main player's play resumes normal playback from
  // where the preview ended.
  // Asks the timeline to zoom to the cue being previewed (see Timeline's
  // `fit`), so its two handles are far enough apart to see and drag.
  const [cueFit, setCueFit] = useState<{ start: number; end: number; seq: number }>();
  const cueStopRef = useRef<number | null>(null);
  const cueRafRef = useRef(0);
  const clearCueStop = () => {
    cueStopRef.current = null;
    cancelAnimationFrame(cueRafRef.current);
  };
  useEffect(() => () => cancelAnimationFrame(cueRafRef.current), []);
  const playCue = (i: number) => {
    const v = videoRef.current;
    const c = cues[i];
    if (!v || !c) return;
    clearCueStop();
    setCueFit((f) => ({ start: c.start, end: c.end, seq: (f?.seq ?? 0) + 1 }));
    seekTo(c.start);
    setSelectedCueIndex(i);
    cueStopRef.current = c.end;
    void v.play().catch(clearCueStop);
    const tick = () => {
      const el = videoRef.current;
      const stop = cueStopRef.current;
      if (!el || stop === null) return;
      if (el.currentTime >= stop) {
        cueStopRef.current = null;
        el.pause();
        return;
      }
      cueRafRef.current = requestAnimationFrame(tick);
    };
    cueRafRef.current = requestAnimationFrame(tick);
  };

  const togglePlay = () => {
    const v = videoRef.current;
    clearCueStop();
    if (v) v.paused ? void v.play() : v.pause();
  };

  // Editing is scoped to video, same as chapters/thumbnail/cut, even
  // though the write path (subwrite.WriteTrack) also covers .m4a/.m4b —
  // the item's own out-of-scope note defers the audio-only editor rather
  // than wiring this route to it too. Computed defensively against a
  // still-loading `file` so it's safe to use in needsForeignConfirm
  // below, ahead of the early "not loaded yet" return.
  const isVideo = !!file && fileKind(file, libTypes) === "video";

  const track = subs.find((t) => t.index === selectedTrack);
  // Foreign-track confirm only applies to a file this route can actually
  // edit — an audio file with a foreign track has nothing to confirm,
  // since the body never renders for it anyway (see isVideo below).
  const isForeign = isVideo && !!track && !track.ours;
  const needsForeignConfirm = isForeign && !foreignAcked && selectedTrack !== importedTrack;

  // Keyboard shortcuts (ignored while typing in a field, or while the
  // foreign-track confirm owns the keyboard):
  //   space        play/pause
  //   ←/→          seek ∓20s     shift+←/→  jump ∓1 min
  //   ,/.          seek ∓1s      [/]        seek ∓0.1s
  //   m            mute
  //   ?            the shortcuts dialog
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (needsForeignConfirm || showKeys || showAddTrack) return;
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
  }, [needsForeignConfirm, showKeys, showAddTrack]);

  // Cue mutation. All by index into `cues` — the raw view bypasses these
  // entirely (it replaces the whole array on Apply).
  const updateCueText = (i: number, text: string) =>
    setCues((prev) => prev.map((c, idx) => (idx === i ? { ...c, text } : c)));
  const updateCueRange = (i: number, range: [number, number]) =>
    setCues((prev) => prev.map((c, idx) => (idx === i ? { ...c, start: range[0], end: range[1] } : c)));
  const removeCue = (i: number) => {
    setCues((prev) => prev.filter((_, idx) => idx !== i));
    setSelectedCueIndex((sel) => (sel === null ? null : sel === i ? null : sel > i ? sel - 1 : sel));
  };
  const addCueAtPlayhead = () => {
    const at = videoRef.current?.currentTime ?? currentTime;
    const end = duration > 0 ? Math.min(duration, at + DEFAULT_CUE_LEN) : at + DEFAULT_CUE_LEN;
    const newCue: EditCue = { start: at, end, text: "" };
    setCues((prev) => {
      const next = [...prev, newCue].sort((a, b) => a.start - b.start);
      setSelectedCueIndex(next.indexOf(newCue));
      return next;
    });
  };

  // Each row's textarea, so Split can read the caret and a new or split
  // cue can be focused once it renders.
  const textRefs = useRef<(HTMLTextAreaElement | null)[]>([]);
  const focusAfterRender = useRef<number | null>(null);
  useEffect(() => {
    const i = focusAfterRender.current;
    if (i === null) return;
    focusAfterRender.current = null;
    const el = textRefs.current[i];
    if (el) {
      el.focus();
      el.setSelectionRange(0, 0);
    }
  });
  const splitAt = (i: number) => {
    const el = textRefs.current[i];
    const pos = el ? el.selectionStart : 0;
    const at = videoRef.current?.currentTime ?? currentTime;
    setCues((prev) => {
      const [a, b] = splitCue(prev[i], pos, at);
      return [...prev.slice(0, i), a, b, ...prev.slice(i + 1)];
    });
    setSelectedCueIndex(i);
    focusAfterRender.current = i + 1;
  };
  const insertBelow = (i: number) => {
    const { cues: next, index } = insertCueAfter(cues, i, duration, DEFAULT_CUE_LEN);
    setCues(next);
    setSelectedCueIndex(index);
    focusAfterRender.current = index;
  };

  // Long cues: the header's "N long" walks them one at a time, starting
  // after the selection and wrapping.
  const longIdx = useMemo(
    () =>
      cues.flatMap((c, i) => {
        const x = cueIssues(c);
        return x.tooLong || x.tooWordy ? [i] : [];
      }),
    [cues]
  );
  const nextLong = () => {
    if (longIdx.length === 0) return;
    const from = selectedCueIndex ?? -1;
    const i = longIdx.find((k) => k > from) ?? longIdx[0];
    setSelectedCueIndex(i);
    seekTo(cues[i].start);
    rowRefs.current[i]?.scrollIntoView({ block: "nearest" });
  };

  const enterRawMode = () => {
    setRawText(renderSRT(cues));
    setRawError("");
    setSelectedCueIndex(null);
    setRawMode(true);
  };
  // Apply both validates and reformats: the index numbers in what you
  // typed are never load-bearing (parseSRT skips past them without
  // reading them — order comes from position in the text, not the
  // printed digit), so deleting a cue and leaving gapped or wrong numbers
  // behind is harmless to parsing. But leaving the textarea showing your
  // own leftover numbers until the next time raw view is re-entered would
  // read as "nothing happened" — immediately re-rendering the parsed
  // result gives instant, visible proof that renumbering (and the same
  // sort/min-span/blank-line cleanup the save itself applies) already
  // happened, not just that the request was accepted.
  const applyRaw = () => {
    try {
      const parsed = parseSRT(rawText);
      setCues(parsed);
      setRawText(renderSRT(parsed));
      setRawError("");
    } catch (e) {
      setRawError(e instanceof ParseSRTError ? e.message : String((e as Error).message ?? e));
    }
  };

  const dirty = JSON.stringify(cues) !== JSON.stringify(savedCues);

  const switchTrack = (next: number) => {
    if (dirty && !window.confirm("Discard unsaved changes to this track and switch?")) return;
    // Leaving an unsaved new track discards it: it exists nowhere else.
    if (selectedTrack === DRAFT_TRACK) setDraft(null);
    setSelectedTrack(next);
    setRawMode(false);
  };

  // startDraft begins a new track in the chosen language, with an empty cue
  // list or an imported file's cues, written to the file only by its first
  // Save.
  const startDraft = (language: string, imported?: EditCue[]) => {
    if (dirty && !window.confirm("Discard unsaved changes to this track and start a new one?")) return;
    setAddDialog(null);
    setDraft({ language, imported: !!imported });
    setSelectedTrack(DRAFT_TRACK);
    setCues(imported ?? []);
    setSavedCues([]);
    setSelectedCueIndex(null);
    setRawMode(false);
  };

  // discardDraft drops the unsaved new track and returns to the default
  // existing one, if any. Nothing on disk changes.
  const discardDraft = () => {
    if (dirty && !window.confirm("Discard this new track?")) return;
    setDraft(null);
    setRawMode(false);
    setSelectedCueIndex(null);
    if (subs.length > 0) {
      setSelectedTrack(defaultSubtitleTrack(subs));
    } else {
      setSelectedTrack(undefined);
      setCues([]);
      setSavedCues([]);
    }
  };

  const save = async () => {
    if (!file || selectedTrack === undefined) return;
    setSaving(true);
    setError("");
    try {
      const plain = cues.map((c) => ({ start: c.start, end: c.end, text: c.text }));
      // A draft's first save creates it (appended last, so the same
      // re-targeting below finds it); after that it is an ordinary track.
      const importing =
        selectedTrack === DRAFT_TRACK ? !!draft?.imported : selectedTrack === importedTrack;
      const updated =
        selectedTrack === DRAFT_TRACK && draft
          ? await api.addSubtitleTrack(id, draft.language, plain, draft.imported)
          : await api.updateSubtitles(id, {
              track: selectedTrack,
              cues: plain,
              replaceForeign: isForeign || undefined,
            });
      setDraft(null);
      setFile(updated);
      // The save just remuxed the file (new bytes): remount the <video>
      // (see streamRev). recovery's recoverOnLoadedMetadata restores the
      // playhead once the new element's metadata is ready. Same trap
      // chapters.tsx documents.
      clearCueStop();
      setStreamRev((n) => n + 1);
      setDuration(updated.duration ?? duration);
      // A save that replaces one track among several does not preserve
      // that track's position — subwrite always appends the written
      // stream last among subtitle streams (see the tracker's stage-2
      // close-out) — so the just-edited track is now the *last* one,
      // never necessarily `selectedTrack` any more. Re-target there
      // rather than assuming the ordinal held.
      const newIndex = (updated.subtitles?.length ?? 1) - 1;
      setSelectedTrack(newIndex);
      // Every save moves the written track last, so follow it.
      setImportedTrack(importing ? newIndex : undefined);
      setReloadToken((t) => t + 1);
      onSaved?.(updated);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  // deleteTrack permanently removes the currently-selected track, behind
  // the confirm modal below. Adjacent-by-position selection (not by raw
  // ordinal — see the module comment on selectedTrack): the track that
  // now sits at the deleted one's position in `subs` becomes selected,
  // the same way closing a browser tab selects its neighbor. No tracks
  // left navigates back to the file detail page, same as "Back to
  // details".
  const deleteTrack = async () => {
    if (selectedTrack === undefined) return;
    const deletedPos = subs.findIndex((t) => t.index === selectedTrack);
    setDeletingTrack(true);
    setError("");
    try {
      const updated = await api.deleteSubtitleTrack(id, selectedTrack);
      setConfirmDeleteTrack(false);
      // Ordinals shift after a delete.
      setImportedTrack(undefined);
      setFile(updated);
      // A remux, as on save: remount the <video> (see streamRev).
      clearCueStop();
      setStreamRev((n) => n + 1);
      const remaining = (updated.subtitles ?? []).filter((t) => !t.bitmap);
      if (remaining.length === 0) {
        onSaved?.(updated);
        onBack();
        return;
      }
      const nextPos = Math.min(Math.max(deletedPos, 0), remaining.length - 1);
      setSelectedTrack(remaining[nextPos].index);
      setRawMode(false);
      setReloadToken((t) => t + 1);
      onSaved?.(updated);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setDeletingTrack(false);
    }
  };

  // Scroll the cue currently under the playhead into view — the
  // ChapterList precedent (player.tsx), block: "nearest" so the list
  // scrolls rather than the page.
  const rowRefs = useRef<(HTMLLIElement | null)[]>([]);
  const activeIdx = useMemo(() => activeCueIndex(cues, currentTime), [cues, currentTime]);
  useEffect(() => {
    if (activeIdx >= 0) rowRefs.current[activeIdx]?.scrollIntoView({ block: "nearest" });
  }, [activeIdx]);

  if (error && !file) return <div className="empty">{error}</div>;
  if (!file) return <div className="empty">Loading…</div>;

  const canEdit = isVideo && (session.admin || session.roles?.[file.library] === "admin");
  const writable = libWritable[file.library];
  const mounted = libMounted[file.library] !== false;
  const disabledReason = !canEdit
    ? "Subtitle editing requires video library write access"
    : !mounted
      ? "Library is offline — the file is not available; reconnect the source to edit"
      : !writable
        ? "Library is not writable by the server"
        : undefined;

  const selectedCue = selectedCueIndex !== null ? cues[selectedCueIndex] : undefined;
  const isDraft = selectedTrack === DRAFT_TRACK && !!draft;
  // Why Add track is unavailable, if it is.
  const addTrackReason =
    disabledReason ??
    (!canCarryTextTrack(file.path)
      ? "This container can't hold a text subtitle track — convert it to MP4 first (Tools → Convert to MP4)"
      : undefined);
  const draftLabel = draft ? `${languageName(draft.language)} (new)` : "";

  return (
    <div className="chapter-editor subtitle-editor">
      <EditorTitlebar backHref={backHref} onBack={onBack} name={file.title ?? file.path.split("/").pop() ?? ""}>
        <button
          className="raw-btn primary"
          onClick={save}
          disabled={saving || !dirty || !canEdit || !writable || needsForeignConfirm}
          title={disabledReason}
        >
          {saving ? "Saving…" : !dirty ? (isDraft ? "Save" : "Saved") : "Save"}
        </button>
      </EditorTitlebar>
      {error && <div className="empty">{error}</div>}
      {!isVideo && <div className="empty">Subtitles can only be edited for video files.</div>}
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. The video
          can't be loaded and subtitles can't be saved. Reconnect the source to
          edit them.
        </div>
      )}
      {isVideo && subs.length === 0 && !draft && (
        <div className="empty subtitle-empty">
          <p>This file has no editable (text) subtitle track.</p>
          {addTrackReason ? (
            <p className="hint">{addTrackReason}</p>
          ) : (
            <div className="subtitle-empty-actions">
              <button className="raw-btn primary" onClick={() => setAddDialog("new")}>
                Add track
              </button>
              <button className="raw-btn" onClick={() => setAddDialog("import")}>
                Import…
              </button>
            </div>
          )}
        </div>
      )}

      {addDialog && (
        <AddTrackModal
          importing={addDialog === "import"}
          duration={duration}
          defaultLanguage={subtitleLanguageFor(serverLanguage)}
          onCancel={() => setAddDialog(null)}
          onAdd={startDraft}
        />
      )}

      {confirmDeleteTrack && track && (
        <Modal title="Delete subtitle track" onClose={() => setConfirmDeleteTrack(false)}>
          <div className="modal-body">
            <p className="bulk-note danger">
              This permanently removes{" "}
              {subtitleLabel(track, subs.findIndex((t) => t.index === track.index))}
              {track.ours ? "" : " (a track you supplied, not one this server wrote)"} from the
              file by rewriting it. This cannot be undone.
              {dirty && " Any unsaved changes to this track will be discarded."}
            </p>
            <div className="modal-footer">
              <button
                className="raw-btn"
                onClick={() => setConfirmDeleteTrack(false)}
                disabled={deletingTrack}
              >
                Cancel
              </button>
              <button className="danger" onClick={deleteTrack} disabled={deletingTrack}>
                {deletingTrack ? "Deleting…" : "Delete"}
              </button>
            </div>
          </div>
        </Modal>
      )}

      {needsForeignConfirm ? (
        <Modal title="Editing someone else's subtitles" onClose={onBack}>
          <div className="modal-body">
            <p>
              This subtitle track wasn't written by this server — it's a
              track a user supplied. Saving here replaces its text and
              timing; the track keeps its existing language and stays
              marked as theirs, so a later re-transcribe still refuses it
              rather than silently overwriting a hand correction.
            </p>
            <div className="cutter-bracket-choices">
              <button className="raw-btn" onClick={onBack}>
                Cancel
              </button>
              <button
                className="raw-btn primary"
                onClick={() => {
                  sessionStorage.setItem(FOREIGN_ACK_KEY, "1");
                  setForeignAcked(true);
                }}
              >
                Continue
              </button>
            </div>
          </div>
        </Modal>
      ) : (
        isVideo &&
        (subs.length > 0 || isDraft) && (
          <>
            <div
              className="editor-split"
              ref={bodyRef}
              style={bodyStyle}
            >
              <div className="editor-split-left">
                <div className="editor-video-pane">
                  <video
                    key={streamRev}
                    ref={videoRef}
                    className="chapter-video"
                    // No inline sizing here — .editor-video-pane's own
                    // CSS (width:100%, height:auto, max-height:70vh) lets
                    // the element size itself from its own intrinsic
                    // aspect ratio at the column's width, so the box
                    // tightly wraps the actual picture instead of
                    // stretching to fill a taller pane and leaving
                    // object-fit:contain to pad the difference with black
                    // bars between the video and the waveform below it.
                    src={api.streamURL(file.id, mediaVersion(file)) + (streamRev ? `&r=${streamRev}` : "")}
                    poster={api.thumbURL(file.id, mediaVersion(file))}
                    preload="metadata"
                    disablePictureInPicture
                    onClick={togglePlay}
                    onPlay={() => setPaused(false)}
                    onPause={() => {
                      setPaused(true);
                      clearCueStop();
                    }}
                    onTimeUpdate={(e) => {
                      setCurrentTime(e.currentTarget.currentTime);
                      recovery.noteTime(e.currentTarget.currentTime);
                    }}
                    onLoadStart={recovery.onLoadStart}
                    onLoadedMetadata={(e) => {
                      setDuration(e.currentTarget.duration || file.duration || 0);
                      vol.apply();
                      recovery.recoverOnLoadedMetadata(e.currentTarget);
                    }}
                  />
                </div>
                <div className="subtitle-wave-pane">
                  {/* The shared waveform + scrub bar (waveform.tsx), the
                      same pair dropped into the video cutter, zoomed as
                      one — one column width for the video, the waveform
                      and the scrub bar below it. On the bar, the selected
                      cue's span is drawn by markRange (dims outside it)
                      and made draggable by editHandles/onEditHandles
                      pointed at the same pair — the retiming gesture,
                      reusing ScrubBar's own pointer-capture arithmetic
                      rather than a second mechanism. */}
                  <Timeline
                    id={file.id}
                    duration={duration}
                    currentTime={currentTime}
                    laneClassName="subtitle-waveform"
                    // Timing a cue by ear is this editor's job, so the
                    // waveform loads on open; zoom works while it renders.
                    autoLoad
                    // Edge retiming wants more magnification than the
                    // waveform's own detail can back on a long file.
                    maxZoom={1024}
                    fit={cueFit}
                    onSeek={seekTo}
                    onScrubStart={handleScrubStart}
                    onScrub={handleScrub}
                    onScrubEnd={handleScrubEnd}
                    scrub={{
                      alwaysShowHandle: true,
                      markRange: selectedCue ? [selectedCue.start, selectedCue.end] : undefined,
                      editHandles: selectedCue ? [selectedCue.start, selectedCue.end] : undefined,
                      onEditHandles:
                        selectedCueIndex !== null ? (r) => updateCueRange(selectedCueIndex, r) : undefined,
                    }}
                  />
                  {/* The editors' shared transport (player.tsx), laid out like
                      the media view's: time and Go to left, steps either side
                      of play, volume right. */}
                  <EditorTransport
                    paused={paused}
                    onTogglePlay={togglePlay}
                    onSkip={skip}
                    currentTime={currentTime}
                    duration={duration}
                    onGoto={seekTo}
                    vol={vol}
                  />
                  {/* Directly under the video's own transport, not below
                      the cue list — the cue pane can run to hundreds of
                      rows (reported with a 206-cue file), which pushed
                      this far enough from the player to be useless. Lives
                      in the left column now, so it wraps to two lines at
                      the column's own width rather than staying full-page
                      width — which is fine; staying next to the controls
                      it describes is what matters here. The key list itself is
                      behind the ⓘ (SUBTITLE_EDITOR_SHORTCUTS), as in the
                      chapter editor; only the mouse gesture is spelled out. */}
                  <div className="chapter-edit-hint">
                    Click a cue to select it, then drag its handles on the bar above
                    to retime it. The ▶ on a cue plays just that cue.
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
              </div>
              <div
                className="editor-split-divider"
                title="Drag to resize the cue pane (double-click to reset)"
                {...dividerProps}
              />
              <div className="editor-split-right">
                <div className="subtitle-track-row">
                  {subs.length + (draft ? 1 : 0) > 1 ? (
                    <label className="subtitle-track-picker">
                      Track
                      <select
                        value={selectedTrack ?? ""}
                        onChange={(e) => switchTrack(Number(e.target.value))}
                      >
                        {subs.map((t, i) => (
                          <option key={t.index} value={t.index}>
                            {subtitleLabel(t, i)}
                            {t.ours ? "" : " (yours)"}
                          </option>
                        ))}
                        {draft && <option value={DRAFT_TRACK}>{draftLabel}</option>}
                      </select>
                    </label>
                  ) : isDraft ? (
                    <span className="subtitle-track-picker">{draftLabel}</span>
                  ) : (
                    track && (
                      <span className="subtitle-track-picker">
                        {subtitleLabel(track, 0)}
                        {track.ours ? "" : " (yours)"}
                      </span>
                    )
                  )}
                  <button
                    className="raw-btn"
                    onClick={() => setAddDialog("new")}
                    disabled={!!addTrackReason || !!draft}
                    title={
                      addTrackReason ??
                      (draft ? "Save or discard the new track first" : "Start a new subtitle track")
                    }
                  >
                    + Add track
                  </button>
                  <button
                    className="raw-btn"
                    onClick={() => setAddDialog("import")}
                    disabled={!!addTrackReason || !!draft}
                    title={
                      addTrackReason ??
                      (draft
                        ? "Save or discard the new track first"
                        : "Add a track from an SRT or WebVTT file")
                    }
                  >
                    Import…
                  </button>
                  {isDraft ? (
                    <button className="raw-btn" onClick={discardDraft} title="Discard this unsaved track">
                      Discard track
                    </button>
                  ) : (
                    <button
                      className="raw-btn danger"
                      onClick={() => setConfirmDeleteTrack(true)}
                      disabled={!canEdit || !writable || deletingTrack || selectedTrack === undefined}
                      title={disabledReason ?? "Delete this subtitle track"}
                    >
                      Delete track
                    </button>
                  )}
                </div>
                <div className="subtitle-right-head">
                  <span className="muted">
                    {cues.length} cue{cues.length === 1 ? "" : "s"}
                    {longIdx.length > 0 && (
                      <>
                        {" · "}
                        <button
                          className="subtitle-long-link"
                          onClick={nextLong}
                          title={`Cues over ${MAX_CUE_SECONDS}s or ${MAX_CUE_CHARS} characters — click to go to the next one`}
                        >
                          {longIdx.length} long
                        </button>
                      </>
                    )}
                  </span>
                  <button className="raw-btn" onClick={addCueAtPlayhead} title="Add a cue at the playhead">
                    + Add cue
                  </button>
                  <button className="raw-btn" onClick={rawMode ? () => setRawMode(false) : enterRawMode}>
                    {rawMode ? "Rows view" : "Raw SRT view"}
                  </button>
                </div>
                {rawMode ? (
                  <div className="subtitle-raw-view">
                    <textarea
                      className="subtitle-raw"
                      value={rawText}
                      onChange={(e) => setRawText(e.target.value)}
                      spellCheck={false}
                    />
                    {rawError && <div className="warning">{rawError}</div>}
                    <button className="raw-btn primary" onClick={applyRaw}>
                      Apply
                    </button>
                  </div>
                ) : cues.length === 0 ? (
                  <div className="empty">No cues yet — "+ Add cue" starts one at the playhead.</div>
                ) : (
                  <ol className="subtitle-rows">
                    {cues.map((c, i) => {
                      const x = cueIssues(c);
                      const selected = i === selectedCueIndex;
                      return (
                        <li
                          key={i}
                          ref={(el) => {
                            rowRefs.current[i] = el;
                          }}
                          className={(selected ? "selected " : "") + (i === activeIdx ? "active" : "")}
                          onClick={() => {
                            setSelectedCueIndex(i);
                            seekTo(c.start);
                          }}
                        >
                          <div className="subtitle-row-times">
                            <div>
                              <button
                                className="ch-goto"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  seekTo(c.start);
                                }}
                                title="Jump to this cue's start"
                              >
                                {preciseTime(c.start)}
                              </button>
                              <span className="subtitle-row-sep">–</span>
                              <button
                                className="ch-goto"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  seekTo(c.end);
                                }}
                                title="Jump to this cue's end"
                              >
                                {preciseTime(c.end)}
                              </button>
                            </div>
                            <div className="subtitle-row-meta">
                              <span
                                className={x.tooLong ? "warn" : undefined}
                                title={x.tooLong ? `Longer than ${MAX_CUE_SECONDS}s on screen` : "Duration"}
                              >
                                {x.duration.toFixed(2)}s
                              </span>
                              {x.tooWordy && (
                                <span className="warn" title={`More than ${MAX_CUE_CHARS} characters`}>
                                  {" · "}
                                  {x.chars} ch
                                </span>
                              )}
                              <button
                                className="subtitle-cue-play"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  playCue(i);
                                }}
                                aria-label="Play this cue"
                                title="Play just this cue, then pause"
                              >
                                ▶
                              </button>
                            </div>
                            {selected && (
                              <div className="subtitle-row-actions">
                                <button
                                  className="raw-btn"
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    splitAt(i);
                                  }}
                                  title="Split this cue at the text cursor; the time splits at the playhead if it is inside the cue"
                                >
                                  Split
                                </button>
                                <button
                                  className="raw-btn"
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    insertBelow(i);
                                  }}
                                  title="Insert an empty cue after this one"
                                >
                                  + Below
                                </button>
                              </div>
                            )}
                          </div>
                          <CueText
                            ref={(el) => {
                              textRefs.current[i] = el;
                            }}
                            value={c.text}
                            width={paneW}
                            onFocus={() => setSelectedCueIndex(i)}
                            onChange={(t) => updateCueText(i, t)}
                          />
                          <button
                            className="ch-remove"
                            onClick={(e) => {
                              e.stopPropagation();
                              removeCue(i);
                            }}
                            aria-label="Delete cue"
                            title="Delete cue"
                          >
                            ×
                          </button>
                        </li>
                      );
                    })}
                  </ol>
                )}
              </div>
            </div>
          </>
        )
      )}
      {showKeys && (
        <ShortcutsHelp
          title="Subtitle editor shortcuts"
          groups={SUBTITLE_EDITOR_SHORTCUTS}
          onClose={() => setShowKeys(false)}
        />
      )}
    </div>
  );
}

// CueText is a cue's text box, sized to its content so a long cue shows
// all of its text (and visibly *is* long) instead of scrolling inside one
// line. It re-measures when the text changes and when the pane's committed
// width changes, since width is what decides the wrapping.
const CueText = forwardRef<
  HTMLTextAreaElement,
  { value: string; width: number; onFocus: () => void; onChange: (text: string) => void }
>(function CueText({ value, width, onFocus, onChange }, ref) {
  const own = useRef<HTMLTextAreaElement | null>(null);
  useLayoutEffect(() => {
    const el = own.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${el.scrollHeight}px`;
  }, [value, width]);
  return (
    <textarea
      ref={(el) => {
        own.current = el;
        if (typeof ref === "function") ref(el);
        else if (ref) ref.current = el;
      }}
      className="subtitle-row-text"
      value={value}
      rows={1}
      onClick={(e) => e.stopPropagation()}
      onFocus={onFocus}
      onChange={(e) => onChange(e.target.value)}
    />
  );
});

// MAX_IMPORT_BYTES is far above any real subtitle file; it only keeps a
// wrongly chosen file (a video, say) from being read into the page.
const MAX_IMPORT_BYTES = 5 * 1024 * 1024;

// AddTrackModal asks for what a new subtitle track needs: its language, and
// when importing, the file, which is read and checked here so a bad one is
// reported before anything changes. No number (a new track is always appended last) and no name
// (an MP4 track's only name field is the server's ownership marker; see
// subwrite.AddTrack). "Other…" takes any three-letter ISO 639-2 code.
function AddTrackModal({
  importing,
  duration,
  defaultLanguage,
  onCancel,
  onAdd,
}: {
  importing: boolean;
  duration: number;
  defaultLanguage: string;
  onCancel: () => void;
  onAdd: (language: string, imported?: EditCue[]) => void;
}) {
  const OTHER = "other";
  const [choice, setChoice] = useState(defaultLanguage);
  const [other, setOther] = useState("");
  const otherCode = other.trim().toLowerCase();
  const language = choice === OTHER ? otherCode : choice;
  const [loaded, setLoaded] = useState<{ cues: EditCue[]; guessed: boolean }>();
  const [fileError, setFileError] = useState("");
  // Only the latest pick may land: reading is asynchronous.
  const pickRef = useRef(0);
  const readFile = async (f: File | undefined) => {
    const pick = ++pickRef.current;
    setLoaded(undefined);
    setFileError("");
    if (!f) return;
    try {
      if (f.size > MAX_IMPORT_BYTES) throw new Error("That file is too large to be a subtitle file.");
      const { text, guessed } = decodeSubtitleBytes(await f.arrayBuffer());
      const cues = parseSubtitleFile(text);
      if (pick === pickRef.current) setLoaded({ cues, guessed });
    } catch (e) {
      if (pick === pickRef.current) setFileError(String((e as Error).message ?? e));
    }
  };
  const late = duration > 0 ? (loaded?.cues.filter((c) => c.start >= duration).length ?? 0) : 0;
  const valid = (choice !== OTHER || isLanguageCode(otherCode)) && (!importing || !!loaded);
  const submit = () => valid && onAdd(language, loaded?.cues);

  return (
    <Modal title={importing ? "Import subtitles" : "Add subtitle track"} onClose={onCancel}>
      <form
        className="modal-body"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        {importing && (
          <>
            <label className="subtitle-add-lang">
              File{" "}
              <input type="file" accept=".srt,.vtt" onChange={(e) => void readFile(e.target.files?.[0])} />
            </label>
            {fileError && <div className="warning">{fileError}</div>}
            {loaded && (
              <p className="hint">
                {loaded.cues.length} cue{loaded.cues.length === 1 ? "" : "s"} read.
              </p>
            )}
            {loaded?.guessed && (
              <div className="warning">
                This file is not UTF-8, so it was read as Western European. Check accented and
                non-Latin characters before saving.
              </div>
            )}
            {late > 0 && (
              <div className="warning">
                {late} cue{late === 1 ? " starts" : "s start"} after the video ends. This may be
                the subtitle file for a different video.
              </div>
            )}
          </>
        )}
        <label className="subtitle-add-lang">
          Language{" "}
          <select value={choice} onChange={(e) => setChoice(e.target.value)} autoFocus>
            <option value={UNKNOWN_LANGUAGE}>Unspecified</option>
            {SUBTITLE_LANGUAGES.map((l) => (
              <option key={l.code} value={l.code}>
                {languageName(l.code)}
              </option>
            ))}
            <option value={OTHER}>Other…</option>
          </select>
        </label>
        {choice === OTHER && (
          <label className="subtitle-add-lang">
            Code{" "}
            <input
              type="text"
              value={other}
              maxLength={3}
              placeholder="e.g. isl"
              onChange={(e) => setOther(e.target.value)}
              autoFocus
            />
          </label>
        )}
        <p className="hint">
          {importing
            ? "Check the timing against the video, then Save to write the track into the file."
            : "The track is created in the file when you first save it with at least one cue."}
        </p>
        <div className="modal-footer">
          <button type="button" className="raw-btn" onClick={onCancel}>
            Cancel
          </button>
          <button type="submit" className="raw-btn primary" disabled={!valid}>
            {importing ? "Import" : "Add"}
          </button>
        </div>
      </form>
    </Modal>
  );
}
