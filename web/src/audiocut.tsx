import { useEffect, useRef, useState } from "react";
import { api, CutJob, MediaFile, mediaVersion, preciseTime, SessionInfo } from "./api";
import { fileKind, GridThumb, InfoIcon } from "./components";
import { EditorTransport, FINE_SECONDS, FRAME_SECONDS, MINUTE_SECONDS, SKIP_SECONDS, useVolume } from "./player";
import { ShortcutsHelp } from "./shortcutshelp";
import { AUDIO_CUTTER_SHORTCUTS } from "./shortcuts";
import { Timeline } from "./waveform";

// Extensions the server can cut losslessly. MIRRORS audiocut.Supported
// (internal/audiocut): change the two together, and only once the server
// has a measured test for the new format (TC-0249 stage 3: mp3, flac, wav).
const AUDIO_CUT_EXTENSIONS = /\.(m4a|mp3|flac|wav)$/i;

// audioCutSupported reports whether the server's audio cutter takes this
// path. The server decides for real (a 400 otherwise); this only decides
// whether the Edit menu offers the entry.
export function audioCutSupported(path: string): boolean {
  return AUDIO_CUT_EXTENSIONS.test(path);
}

// How much of each boundary an audition plays: the last stretch before the
// out mark and the first stretch after the in mark, which is what you judge
// a cut point by ear from.
const AUDITION_SECONDS = 2;

// Same 1s poll as the video cutter's pollCutJob; stops early once the
// editor has unmounted.
async function pollCutJob(id: string, live: { current: boolean }): Promise<CutJob> {
  for (;;) {
    const job = await api.cutStatus(id);
    if (job.state !== "running" || !live.current) return job;
    await new Promise((r) => setTimeout(r, 1000));
  }
}

export interface CutEditorProps {
  id: string;
  libTypes: Record<string, string>;
  libWritable: Record<string, boolean>;
  libMounted: Record<string, boolean>;
  session: SessionInfo;
  onBack: () => void;
  backHref?: string;
  // Reports the server's refreshed record after a save (the new record for
  // "Save as new"), so the caller can patch it into the list it holds.
  onSaved?: (updated: MediaFile) => void;
}

// AudioCutter is the audio sibling of VideoCutter (TC-0249): lossless trim
// of an audio file's start and end, checked against a waveform and by ear. There
// are no keyframes (every audio packet decodes alone) and no smart cut, so
// it is a fork of the video cutter's shell rather than a mode of it.
export function AudioCutter({
  id,
  libTypes,
  libWritable,
  libMounted,
  session,
  onBack,
  backHref = `#/file/${id}`,
  onSaved,
}: CutEditorProps) {
  const [file, setFile] = useState<MediaFile>();
  const [error, setError] = useState("");
  const [duration, setDuration] = useState(0);
  const [currentTime, setCurrentTime] = useState(0);
  const [paused, setPaused] = useState(true);
  const [playError, setPlayError] = useState(false);
  const [showKeys, setShowKeys] = useState(false);
  const audioRef = useRef<HTMLAudioElement>(null);
  const vol = useVolume(audioRef);
  // Bumped after a save so the <audio> remounts on the new bytes. Never
  // .load(): a remount is the one reset every browser agrees on.
  const [streamRev, setStreamRev] = useState(0);

  const live = useRef(true);
  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
    };
  }, []);

  const [markIn, setMarkIn] = useState(0);
  const [markOut, setMarkOut] = useState<number | null>(null);
  const [saving, setSaving] = useState(false);
  const [savedAsNew, setSavedAsNew] = useState<MediaFile>();
  // result.notes of the last cut: where the end really landed.
  const [precisionNote, setPrecisionNote] = useState("");

  useEffect(() => {
    api
      .file(id)
      .then((f) => {
        setFile(f);
        setDuration(f.duration ?? 0);
      })
      .catch((e) => setError(String(e.message ?? e)));
  }, [id]);

  useEffect(() => {
    if (duration > 0 && markOut === null) setMarkOut(duration);
  }, [duration, markOut]);

  // The last position asked for, so ±20s steps compound off where the
  // viewer pointed rather than a currentTime that may not have caught up.
  const lastTime = useRef(0);
  // An audition plays to this time and pauses; null when none is running.
  const stopAt = useRef<number | null>(null);

  const seekTo = (t: number) => {
    const a = audioRef.current;
    if (!a) return;
    const clamped = Math.max(0, Math.min(t, duration > 0 ? duration : Infinity));
    stopAt.current = null;
    lastTime.current = clamped;
    a.currentTime = clamped;
    setCurrentTime(clamped);
  };
  const skip = (delta: number) => {
    if (audioRef.current) seekTo(lastTime.current + delta);
  };

  const wasPlayingRef = useRef(false);
  const handleScrubStart = () => {
    const a = audioRef.current;
    wasPlayingRef.current = !!a && !a.paused;
    stopAt.current = null;
    a?.pause();
  };
  const handleScrub = (t: number) => {
    const a = audioRef.current;
    if (a) {
      lastTime.current = Math.max(0, t);
      a.currentTime = lastTime.current;
    }
  };
  const handleScrubEnd = () => {
    if (wasPlayingRef.current) void audioRef.current?.play();
    wasPlayingRef.current = false;
  };

  const togglePlay = () => {
    const a = audioRef.current;
    if (!a) return;
    stopAt.current = null;
    if (a.paused) void a.play();
    else a.pause();
  };

  const effectiveOut = markOut ?? duration;

  const setInAtPlayhead = () => {
    const a = audioRef.current;
    if (!a) return;
    setMarkIn(a.currentTime);
    setSavedAsNew(undefined);
  };
  const setOutAtPlayhead = () => {
    const a = audioRef.current;
    if (!a) return;
    setMarkOut(a.currentTime);
    setSavedAsNew(undefined);
  };

  // Audition: play a short stretch across one boundary and stop. The loop
  // checks every frame, since timeupdate is too coarse (about 4 Hz) to stop
  // within a few tens of ms of the mark.
  const audition = (from: number, to: number) => {
    const a = audioRef.current;
    if (!a || to <= from) return;
    lastTime.current = from;
    a.currentTime = from;
    stopAt.current = to;
    void a.play();
  };
  const auditionOut = () =>
    audition(Math.max(markIn, effectiveOut - AUDITION_SECONDS), effectiveOut);
  const auditionIn = () =>
    audition(markIn, Math.min(effectiveOut, markIn + AUDITION_SECONDS));

  useEffect(() => {
    if (paused) return;
    let raf = 0;
    const tick = () => {
      const a = audioRef.current;
      const stop = stopAt.current;
      if (a && stop !== null && a.currentTime >= stop) {
        stopAt.current = null;
        a.pause();
        lastTime.current = stop;
        a.currentTime = stop;
        setCurrentTime(stop);
        return;
      }
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [paused]);

  // Keys, through a ref so the handler is registered once and never reads
  // stale duration/marks:
  //   space play/pause   ←/→ ∓20s   shift+←/→ ∓1 min
  //   ,/. ∓1s            [/] ∓0.1s  i/o set in/out   m mute   ? help
  const onKeyRef = useRef<(e: KeyboardEvent) => void>(() => {});
  onKeyRef.current = (e) => {
    if (showKeys) return;
    const el = e.target as HTMLElement | null;
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) return;
    if (e.ctrlKey || e.metaKey || e.altKey) return;
    const act = (fn: () => void) => {
      e.preventDefault();
      fn();
    };
    if (e.key === "?") act(() => setShowKeys(true));
    else if (e.key === " ") {
      e.stopPropagation();
      act(togglePlay);
    } else if (e.key === "ArrowLeft") act(() => skip(e.shiftKey ? -MINUTE_SECONDS : -SKIP_SECONDS));
    else if (e.key === "ArrowRight") act(() => skip(e.shiftKey ? MINUTE_SECONDS : SKIP_SECONDS));
    else if (e.key === ",") act(() => skip(-FINE_SECONDS));
    else if (e.key === ".") act(() => skip(FINE_SECONDS));
    else if (e.key === "[") act(() => skip(-FRAME_SECONDS));
    else if (e.key === "]") act(() => skip(FRAME_SECONDS));
    else if (e.key === "i" || e.key === "I") act(setInAtPlayhead);
    else if (e.key === "o" || e.key === "O") act(setOutAtPlayhead);
    else if (e.key === "m") act(vol.toggleMute);
  };
  useEffect(() => {
    const h = (e: KeyboardEvent) => onKeyRef.current(e);
    window.addEventListener("keydown", h, true);
    return () => window.removeEventListener("keydown", h, true);
  }, []);

  const dirty = markIn > 1e-6 || (duration > 0 && effectiveOut < duration - 1e-6);
  const rangeValid = effectiveOut - markIn > 1e-6;

  const doSave = async (saveAsNew: boolean) => {
    if (!file) return;
    setSaving(true);
    setPrecisionNote("");
    setError("");
    try {
      let job = await api.cutFile(id, { start: markIn, end: effectiveOut, saveAsNew });
      if (job.state === "running") job = await pollCutJob(id, live);
      if (!live.current) return;
      // A file with chapters, say, fails the job with its reason.
      if (job.error) throw new Error(job.error);
      setPrecisionNote(job.result?.notes ?? "");
      const resultID = job.result?.new_id || job.result?.id || id;
      const updated = await api.file(resultID);
      if (!live.current) return;
      onSaved?.(updated);
      if (saveAsNew) {
        // This file is untouched; the range became a different file.
        setMarkIn(0);
        setMarkOut(duration);
        setSavedAsNew(updated);
      } else {
        audioRef.current?.pause();
        stopAt.current = null;
        lastTime.current = 0;
        setCurrentTime(0);
        setFile(updated);
        const newDuration = updated.duration ?? duration;
        setDuration(newDuration);
        setMarkIn(0);
        setMarkOut(newDuration);
        setPlayError(false);
        setStreamRev((r) => r + 1);
      }
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setSaving(false);
    }
  };

  if (error && !file) return <div className="empty">{error}</div>;
  if (!file) return <div className="empty">Loading…</div>;

  const isAudio = fileKind(file, libTypes) === "audio";
  const canEdit = isAudio && (session.admin || session.roles?.[file.library] === "admin");
  const writable = libWritable[file.library];
  const mounted = libMounted[file.library] !== false;
  const supported = audioCutSupported(file.path);

  const disabledReason = !canEdit
    ? "Cutting requires audio library write access"
    : !supported
      ? "Only .m4a, .mp3, .flac and .wav files can be cut (Ogg Opus and Vorbis cannot)"
      : !mounted
        ? "Library is offline — the file is not available; reconnect the source to edit"
        : !writable
          ? "Library is not writable by the server"
          : playError
            ? "This file could not be played in this browser — cutting needs a working preview"
            : !rangeValid
              ? "The out-point must be after the in-point"
              : !dirty
                ? "Nothing to cut yet — set an in or out point"
                : undefined;
  const canSave = !disabledReason && !saving;

  return (
    <div className="chapter-editor">
      <div className="detail-sticky">
        <a className="back" href={backHref} onClick={onBack}>
          ← Back to details
        </a>
        <div className="detail-head">
          <h2>Cut Audio — {file.title ?? file.path.split("/").pop()}</h2>
          <button
            className="raw-btn primary"
            onClick={() => void doSave(false)}
            disabled={!canSave}
            title={disabledReason}
          >
            {saving ? "Saving…" : "Save cut"}
          </button>
          <button
            className="raw-btn"
            onClick={() => void doSave(true)}
            disabled={!canSave}
            title={disabledReason}
          >
            Save as new
          </button>
        </div>
      </div>
      {error && <div className="empty">{error}</div>}
      {!isAudio && <div className="empty">An audio cut is only for audio files.</div>}
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. The audio
          can't be loaded and a cut can't be saved. Reconnect the source to cut
          it.
        </div>
      )}
      {playError && (
        <div className="warning">
          This browser couldn't play this file, so there is nothing to pick a
          range from. Cutting is disabled here.
        </div>
      )}
      {savedAsNew && (
        <div className="cutter-saved-as-new">
          Saved as a new file — <a href={`#/file/${savedAsNew.id}`}>open it</a>.
        </div>
      )}
      {precisionNote && <div className="hint">{precisionNote}</div>}

      {/* Cover art stands where the video would be; GridThumb applies the
          has_cover gate and draws the quiet glyph for a track without one. */}
      <div className="audiocut-stage">
        <GridThumb file={file} className="audiocut-art" />
        <audio
          key={streamRev}
          ref={audioRef}
          src={api.streamURL(file.id, mediaVersion(file)) + (streamRev ? `&r=${streamRev}` : "")}
          preload="metadata"
          onPlay={() => setPaused(false)}
          onPause={() => {
            stopAt.current = null;
            setPaused(true);
          }}
          onTimeUpdate={(e) => {
            setCurrentTime(e.currentTarget.currentTime);
            if (!e.currentTarget.paused) lastTime.current = e.currentTarget.currentTime;
          }}
          // Whatever moved the playhead (our seek, a scrub, the browser),
          // the next step measures from where it really is.
          onSeeked={(e) => {
            lastTime.current = e.currentTarget.currentTime;
          }}
          onLoadedMetadata={(e) => {
            const d = e.currentTarget.duration;
            setDuration(Number.isFinite(d) && d > 0 ? d : file.duration || 0);
            vol.apply();
          }}
          onError={() => setPlayError(true)}
        />
      </div>

      {/* The waveform is the main surface here. Click to load, as in the
          other editors; keyed by the stream revision because a save
          changes the audio under the same URL. */}
      <Timeline
        key={streamRev}
        id={file.id}
        duration={duration}
        currentTime={currentTime}
        laneClassName="audiocut-waveform-lane"
        autoLoad
        maxZoom={1024}
        onSeek={seekTo}
        onScrubStart={handleScrubStart}
        onScrub={handleScrub}
        onScrubEnd={handleScrubEnd}
        scrub={{
          chapters: [],
          activeIndex: -1,
          markRange: [markIn, effectiveOut],
          alwaysShowHandle: true,
        }}
      />

      <EditorTransport
        paused={paused}
        onTogglePlay={togglePlay}
        onSkip={skip}
        currentTime={currentTime}
        duration={duration}
        onGoto={seekTo}
        vol={vol}
      />

      <div className="cutter-marks">
        <div className="cutter-mark">
          <span className="cutter-mark-label">In</span>
          <button className="raw-btn" onClick={setInAtPlayhead} title="Set the in-point at the playhead (i)">
            Set In
          </button>
          <button className="raw-btn" onClick={() => seekTo(markIn)} title="Jump to the in-point">
            {preciseTime(markIn)}
          </button>
          <button
            className="raw-btn"
            onClick={auditionIn}
            title={`Play the first ${AUDITION_SECONDS}s after the in-point`}
          >
            ▶ Audition in
          </button>
        </div>
        <div className="cutter-mark">
          <button
            className="raw-btn"
            onClick={auditionOut}
            title={`Play the last ${AUDITION_SECONDS}s before the out-point`}
          >
            Audition out ▶
          </button>
          <button className="raw-btn" onClick={() => seekTo(effectiveOut)} title="Jump to the out-point">
            {preciseTime(effectiveOut)}
          </button>
          <button className="raw-btn" onClick={setOutAtPlayhead} title="Set the out-point at the playhead (o)">
            Set Out
          </button>
          <span className="cutter-mark-label">Out</span>
        </div>
      </div>

      <div className="chapter-edit-hint">
        Set the marks at the playhead, then <b>Audition</b> each one to judge
        the cut by ear. The start is exact; the end can run up to one audio
        frame (about 23&nbsp;ms) late. Nothing is re-encoded.
        <button
          className="icon-btn chapter-hint-keys"
          aria-label="Keyboard shortcuts"
          title="Keyboard shortcuts (?)"
          onClick={() => setShowKeys(true)}
        >
          <InfoIcon />
        </button>
      </div>

      {showKeys && (
        <ShortcutsHelp
          title="Audio cutter shortcuts"
          groups={AUDIO_CUTTER_SHORTCUTS}
          onClose={() => setShowKeys(false)}
        />
      )}
    </div>
  );
}
