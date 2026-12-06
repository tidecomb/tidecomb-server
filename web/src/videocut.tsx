import { useEffect, useMemo, useRef, useState } from "react";
import { api, CutJob, EncodingProfile, KeyframeStatus, MediaFile, preciseTime, SessionInfo } from "./api";
import { useVideoRecovery } from "./playback";
import { activeChapterIndex, useVolume, VolumeControl } from "./player";
import { fileKind, Modal } from "./components";
import { Timeline } from "./waveform";

// Seek increments match the other two editors: ←/→ skip 20s, shift+←/→
// jump 1 min, `,`/`.` nudge 1s (chapters.tsx's own convention — a cut's
// marks want the same precision a chapter mark does, not the thumbnail
// picker's finer 0.1s, since only the in-point's keyframe alignment is
// ever exact and that comes from `[`/`]`, not from stepping).
const SKIP_SECONDS = 20;
const MINUTE_SECONDS = 60;
const FINE_SECONDS = 1;

// keyframeTolerance mirrors internal/videocut.keyframeTolerance exactly —
// both round-trip the same millisecond-truncated formatSeconds, so a value
// this package calls "on the keyframe" is the same one the server will.
const KEYFRAME_TOLERANCE = 0.001;

// pollCutJob waits for a detached cut (job-queue item stage 7) to leave
// "running", polling at the same 1s cadence the keyframe index poll below
// already uses (finding 3's precedent) — a small local idiom, not a fetch
// loop invented for this one call site. Stops early, without another
// fetch, once `live` goes false (the editor unmounted mid-save) — the
// caller's own state updates are guarded the same way, so there is nothing
// left for a further poll tick to usefully report.
async function pollCutJob(id: string, live: { current: boolean }): Promise<CutJob> {
  for (;;) {
    const job = await api.cutStatus(id);
    if (job.state !== "running" || !live.current) return job;
    await new Promise((r) => setTimeout(r, 1000));
  }
}

// isOnKeyframe reports whether t matches one of times within tolerance.
// A null times (index not yet loaded, or unavailable — see KeyframeStatus)
// can never confirm alignment, so it reports false rather than guessing;
// callers that reach this only use it to decide whether to show the
// bracketing-keyframe confirm, and skip that decision entirely while
// times is null (see attemptSave below).
export function isOnKeyframe(t: number, times: number[] | null): boolean {
  if (!times) return false;
  return times.some((k) => Math.abs(k - t) <= KEYFRAME_TOLERANCE);
}

// bracketingKeyframes finds the real keyframe at-or-before t and the one
// strictly after it — decision 2's "names both bracketing keyframes and
// makes the user pick one". times must already be ascending, which is
// internal/keyframes.Index's own contract (it sorts before returning).
export function bracketingKeyframes(t: number, times: number[]): [number | null, number | null] {
  let lo: number | null = null;
  let hi: number | null = null;
  for (const k of times) {
    if (k <= t + KEYFRAME_TOLERANCE) lo = k;
    else if (hi === null) hi = k;
  }
  return [lo, hi];
}

// prevKeyframe/nextKeyframe move the playhead, not a mark — decision 2's
// `|<`/`>|` are navigation, and a mark is only ever set from wherever the
// playhead currently sits (setInAtPlayhead/setOutAtPlayhead below).
export function prevKeyframe(t: number, times: number[]): number | null {
  let best: number | null = null;
  for (const k of times) if (k < t - KEYFRAME_TOLERANCE) best = k;
  return best;
}
export function nextKeyframe(t: number, times: number[]): number | null {
  for (const k of times) if (k > t + KEYFRAME_TOLERANCE) return k;
  return null;
}

// codecLabel renders a file's own video_codec (ffprobe's codec_name, e.g.
// "h264"/"hevc") the way the encoding profile picker already names them,
// so the smart cut hint reads as the same vocabulary rather than a raw
// codec_name string leaking into the UI.
function codecLabel(codec: string | undefined): string {
  if (codec === "hevc") return "HEVC";
  if (codec === "h264") return "H.264";
  return codec || "unknown";
}

// VideoCutter is a full-page lossless-trim authoring view: a large player
// + timeline, in/out marks set from the playhead, and two explicit save
// verbs. Modelled on ChapterEditor/ThumbnailPicker closely enough to read
// as their third sibling — same transport shape, same back-link, same
// gating vocabulary (video cutter item finding 17).
export function VideoCutter({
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
  // ThumbnailPicker's identical prop for why this is needed on a
  // top-level route rather than a FileDetail child. For "Save as new"
  // this is the *new* record; the file this editor is bound to (`id`) is
  // untouched, so there is nothing of its own to patch into that list.
  onSaved?: (updated: MediaFile) => void;
}) {
  const [file, setFile] = useState<MediaFile>();
  const [error, setError] = useState("");
  const [duration, setDuration] = useState(0);
  const [currentTime, setCurrentTime] = useState(0);
  // The playhead position the live on-keyframe indicator (near Set In/Set
  // Out, below) is evaluated against — deliberately **not** `currentTime`
  // directly. `currentTime` updates on every `timeupdate` event, several
  // times a second while playing (real-use finding, shared with the Apple
  // client's identical bug: seeking with the 1s `,`/`.` step and watching
  // the indicator showed "on keyframe" throughout, because without ever
  // pressing Set In/`i`, `markIn` — what the *per-mark* badges further
  // down describe — never changed at all; the maintainer's own read was a
  // live indicator of the current position, not a report on the last
  // captured mark). `badgeTime` only moves on an explicit seek or a pause,
  // never the continuous playback tick, so it reads where you actually
  // stopped or pointed rather than chasing a position nobody can act on
  // mid-play.
  const [badgeTime, setBadgeTime] = useState(0);
  const [paused, setPaused] = useState(true);
  const videoRef = useRef<HTMLVideoElement>(null);
  const vol = useVolume(videoRef);
  const recovery = useVideoRecovery();

  // Cutting is now detached and polled (stage 7): a save can outlive the
  // component if the viewer navigates away mid-poll, so doSave's own
  // setState calls after each await are guarded the same way every other
  // poller in the dashboard is (finding 11).
  const live = useRef(true);
  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
    };
  }, []);

  // The one honest signal a direct-play-only editor has for "this browser
  // can't decode this file" (video cutter item finding 17, and the stage's
  // own note that it must confront this rather than inherit it quietly).
  // Set once and never cleared: a page that just told the viewer their
  // file won't play here is not a page that should then let them attempt
  // a cut against it.
  const [playError, setPlayError] = useState(false);

  // The in-point is a plain number (defaults to the very start, which is
  // always a real keyframe, so an untouched mark never trips the
  // off-keyframe confirm). The out-point starts null and is filled once
  // duration is known — see the effect below — so "no cut yet" reads as
  // markOut === duration rather than as a magic sentinel scattered through
  // the render.
  const [markIn, setMarkIn] = useState(0);
  const [markOut, setMarkOut] = useState<number | null>(null);

  const [keyframes, setKeyframes] = useState<KeyframeStatus>({ state: "pending" });
  // Read inside stable callbacks (keyboard shortcuts) that must not go
  // stale without re-subscribing the listener on every poll tick.
  const keyframesRef = useRef<KeyframeStatus>({ state: "pending" });
  useEffect(() => {
    keyframesRef.current = keyframes;
  }, [keyframes]);

  const [saving, setSaving] = useState(false);
  // The bracketing-keyframe confirm panel: which save verb it will run
  // once a keyframe is chosen, and the two candidates either side of the
  // off-keyframe markIn — decision 2's "names both bracketing keyframes
  // and makes the user pick one". Only the in-point ever triggers this:
  // internal/videocut's own doc records that only Start needs to land on
  // a keyframe — a -c copy cut simply stops copying packets at End,
  // which never corrupts however it lands, unlike Start would. (Decision
  // 2 predates that finding; see this stage's close-out.)
  const [confirm, setConfirm] = useState<{
    saveAsNew: boolean;
    lo: number | null;
    hi: number | null;
  } | null>(null);
  // Feedback after a successful "Save as new": the editor's own file (and
  // its marks) is untouched by that verb, so there is nothing to reload —
  // just a link to the file it created.
  const [savedAsNew, setSavedAsNew] = useState<MediaFile>();
  // droppedNote is the last smart cut's result.notes: the tracks it could
  // not keep (an undecodable audio track, a bitmap subtitle), named the
  // way Encode names them. Empty when it kept everything.
  const [droppedNote, setDroppedNote] = useState("");

  // Smart cut (video cutter item stage 7): an opt-in toggle on the same
  // two Save verbs rather than a separate pair of buttons — decision 7's
  // own framing already anticipates the label changing ("(smart,
  // frame-exact)") depending on what the plan actually costs, so this
  // extends that framing rather than adding a third/fourth button. When
  // on, neither Save button requires the in-point to land on a keyframe
  // (attemptSave skips the bracket-confirm entirely — see below) and a
  // small sliver outside the nearest keyframes is re-encoded at SMART_CUT_QUALITY/
  // SMART_CUT_AUDIO_BITRATE (below) instead.
  const [smart, setSmart] = useState(false);
  // Loaded once, regardless of whether Smart cut is ever turned on, purely
  // to have *a* valid profile id ready — the server requires one on every
  // smart cut request even though it never actually uses the stored
  // profile's own quality/audio bitrate any more (SMART_CUT_QUALITY/
  // SMART_CUT_AUDIO_BITRATE below always override them) and never used its
  // codec at all (always matches the source instead — see
  // internal/smartcut's own doc comment).
  //
  // ⚠️ **This used to be a user-facing profile picker — removed after
  // real-device testing.** Cutting an H.264 source with the only defined
  // profile named "h265 medium" selected read as if Smart Cut were about
  // to re-encode to H.265, when the codec has always matched the source
  // regardless of the chosen profile: the picker was showing a choice that
  // didn't describe what would actually happen. Per the maintainer's own
  // read, it was "too complex an interface" for something that should just
  // work — Smart Cut now silently uses whatever profile exists (its fields
  // are irrelevant) and always asks for the higher end of quality/audio
  // bitrate, on the theory that erring toward less generational loss on
  // the small re-encoded edges is a better default than asking the user to
  // reason about a tradeoff the interface has no good way to explain (what
  // actually makes a source splice-safe is empirical, not a setting a user
  // picks — see the smart-cut-hardening tracker item).
  const [profiles, setProfiles] = useState<EncodingProfile[]>();
  const profileId = profiles?.[0]?.id ?? "";
  // "high"/"256k" are Smart Cut's own wire-level literals, decoupled from
  // EncodingProfile (which no longer has a "quality" field at all since
  // the encode UI overhaul retired that enum from the Profile CRUD/apply
  // path) — this endpoint's own request shape did not change.
  const SMART_CUT_QUALITY: "" | "low" | "medium" | "high" = "high";
  const SMART_CUT_AUDIO_BITRATE: EncodingProfile["audio_bitrate"] = "256k";

  useEffect(() => {
    let live = true;
    api
      .encodingProfiles()
      .then(({ profiles }) => {
        if (live) setProfiles(profiles);
      })
      .catch(() => {
        /* Smart cut simply stays unavailable — the toggle below disables
           itself when profiles is empty/undefined; this is not the
           editor's primary feature and must not block the plain cutter
           with an error banner over a request it doesn't even need. */
      });
    return () => {
      live = false;
    };
  }, []);

  useEffect(() => {
    api
      .file(id)
      .then((f) => {
        setFile(f);
        setDuration(f.duration ?? 0);
      })
      .catch((e) => setError(String(e.message ?? e)));
  }, [id]);

  // Fill in the default out-point (end of file) the moment duration is
  // known, but only once — a later re-measure (a "Save cut" changes the
  // file's own duration) must not stomp a position the user already set.
  // Mirrors ThumbnailPicker's identical fill-once-known pattern for its
  // default crop.
  useEffect(() => {
    if (duration > 0 && markOut === null) setMarkOut(duration);
  }, [duration, markOut]);

  // Poll the whole-file keyframe index at the server's own Retry-After
  // (1s) while a probe is running (finding 3): 200 fills the ticks and
  // the alignment checks, 202 means keep polling, and 404/503 degrade to
  // "no lane" for good — an index unavailable for this request is
  // unavailable for the next one too, and repolling forever would just be
  // noise. No spinner while pending — [[no-loading-indicators-wait-instead]]
  // — the bar simply shows no ticks yet.
  useEffect(() => {
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const poll = () => {
      api
        .keyframes(id)
        .then((status) => {
          if (cancelled) return;
          setKeyframes(status);
          if (status.state === "pending") timer = setTimeout(poll, 1000);
        })
        .catch(() => {
          if (!cancelled) setKeyframes({ state: "unavailable" });
        });
    };
    poll();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [id]);

  // Every seek goes through recovery.seek, never `v.currentTime = t` — see
  // playback.ts. Clamped at both ends: below 0, and above duration so a
  // skip past the end (or a keyframe probe's own documented quirk of
  // landing slightly before a requested window — video cutter item
  // finding 1's corollary) can never park a mark past the file's own
  // length.
  const seekTo = (t: number) => {
    const v = videoRef.current;
    if (!v) return;
    const clamped = Math.max(0, Math.min(t, duration > 0 ? duration : Infinity));
    recovery.seek(v, clamped);
    setCurrentTime(clamped);
    setBadgeTime(clamped);
  };
  const skip = (delta: number) => {
    const v = videoRef.current;
    if (v) seekTo(recovery.position(v) + delta);
  };

  // Live scrubbing, identical to the other two editors' video (always
  // direct-play here, no HLS/MSE fallback to check).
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

  // The decision surface (decision 2): a mark is set only from wherever
  // the playhead currently is, never typed or dragged directly, and
  // `|<`/`>|` (prevKeyframe/nextKeyframe below) are what move the
  // playhead onto a real keyframe first if that is what the mark should
  // land on. Reading v.currentTime directly, not the React state or
  // recovery.position — a mark should describe where the frame on screen
  // actually is, not the last thing that was requested.
  const setInAtPlayhead = () => {
    const v = videoRef.current;
    if (!v) return;
    setMarkIn(v.currentTime);
    setSavedAsNew(undefined);
  };
  const setOutAtPlayhead = () => {
    const v = videoRef.current;
    if (!v) return;
    setMarkOut(v.currentTime);
    setSavedAsNew(undefined);
  };
  const jumpToPrevKeyframe = () => {
    const v = videoRef.current;
    const ks = keyframesRef.current;
    if (!v || ks.state !== "ready") return;
    const t = prevKeyframe(v.currentTime, ks.times);
    if (t !== null) seekTo(t);
  };
  const jumpToNextKeyframe = () => {
    const v = videoRef.current;
    const ks = keyframesRef.current;
    if (!v || ks.state !== "ready") return;
    const t = nextKeyframe(v.currentTime, ks.times);
    if (t !== null) seekTo(t);
  };

  // Keyboard shortcuts (ignored while typing in a field, or while the
  // bracket-confirm panel owns the keyboard — same guard the other two
  // editors use for their own modals):
  //   space        play/pause
  //   ←/→          seek ∓20s     shift+←/→  jump ∓1 min
  //   ,/.          seek ∓1s
  //   [/]          jump to prev/next keyframe
  //   i/o          set in/out point at the playhead
  //   m            mute
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (confirm) return;
      const el = e.target as HTMLElement | null;
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) return;
      if (e.key === " ") {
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
        jumpToPrevKeyframe();
      } else if (e.key === "]") {
        e.preventDefault();
        jumpToNextKeyframe();
      } else if (e.key === "i" || e.key === "I") {
        e.preventDefault();
        setInAtPlayhead();
      } else if (e.key === "o" || e.key === "O") {
        e.preventDefault();
        setOutAtPlayhead();
      } else if (e.key === "m") {
        e.preventDefault();
        vol.toggleMute();
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [confirm]);

  const readyTimes = keyframes.state === "ready" ? keyframes.times : null;
  const effectiveOut = markOut ?? duration;
  const inOnKeyframe = isOnKeyframe(markIn, readyTimes);
  const outOnKeyframe = isOnKeyframe(effectiveOut, readyTimes);
  // The live indicator near Set In/Set Out — "would pressing Set In right
  // now land on a keyframe" — as opposed to inOnKeyframe above, which
  // reports on the mark already captured. See badgeTime's own doc comment.
  const liveOnKeyframe = isOnKeyframe(badgeTime, readyTimes);

  // Keyframe ticks need no new component (finding 17): ScrubBar's own
  // chapters/activeIndex mechanism, pointed at the keyframe array instead
  // of a chapter list. A title-less entry falls through to ScrubBar's
  // "Chapter N" default, which is exactly wrong here — reported after
  // real use: hovering a tick read "Chapter 464" on a file with no
  // chapters at all. An explicit empty title (not just an absent one —
  // `??` only catches null/undefined) suppresses the tooltip outright:
  // the tick's position on the bar already says everything a keyframe
  // number would, and the number itself isn't something a person needs.
  const kfChapters = useMemo(
    () => (readyTimes ?? []).map((t) => ({ start: t, title: "" })),
    [readyTimes]
  );
  const kfActiveIndex = useMemo(
    () => activeChapterIndex(kfChapters, currentTime),
    [kfChapters, currentTime]
  );

  const dirty = markIn > 1e-6 || (duration > 0 && effectiveOut < duration - 1e-6);
  const rangeValid = effectiveOut - markIn > 1e-6;

  const doSave = async (saveAsNew: boolean) => {
    if (!file) return;
    setSaving(true);
    setDroppedNote("");
    setError("");
    try {
      // Starts the cut, detached, and polls until it leaves "running"
      // (job-queue item stage 7) — the same start-and-poll shape the
      // keyframe index above already uses in this file. Skips the first
      // poll tick when the 202 body itself already reports idle (the
      // common case for a fast lossless cut), rather than waiting a full
      // second to learn what is already known.
      let job = await api.cutFile(id, {
        start: markIn,
        end: effectiveOut,
        saveAsNew,
        smart,
        profileId: smart ? profileId : undefined,
        quality: smart ? SMART_CUT_QUALITY : undefined,
        audioBitrate: smart ? SMART_CUT_AUDIO_BITRATE : undefined,
      });
      if (job.state === "running") job = await pollCutJob(id, live);
      if (!live.current) return;
      if (job.error) throw new Error(job.error);
      setDroppedNote(job.result?.notes ?? "");
      const resultID = job.result?.new_id || job.result?.id || id;
      const updated = await api.file(resultID);
      if (!live.current) return;
      onSaved?.(updated);
      if (saveAsNew) {
        // This editor's own file is untouched by "Save as new" — nothing
        // to reload, and the just-used range has already been made into a
        // different file, so it resets to "no cut" rather than sitting
        // there looking like unsaved work.
        setMarkIn(0);
        setMarkOut(duration);
        setSavedAsNew(updated);
      } else {
        setFile(updated);
        // The save just remuxed the file (new bytes, new size) while
        // videoRef's <video> keeps its existing connection to the old
        // ones — src is a pure function of the unchanged file.id, so
        // nothing about this state update tells the element its resource
        // actually changed underneath it. .load() forces a real reload;
        // recovery's own recoverOnLoadedMetadata (already wired to
        // onLoadedMetadata below) then restores the playhead once the new
        // resource is ready.
        videoRef.current?.load();
        const newDuration = updated.duration ?? duration;
        setDuration(newDuration);
        setMarkIn(0);
        setMarkOut(newDuration);
      }
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setSaving(false);
    }
  };

  // attemptSave is what the two Save buttons actually call: it only
  // checks the in-point (see the confirm state's own comment for why),
  // and only when the index is loaded — with no index to check against,
  // there is nothing client-side to confirm, so the request is sent as-is
  // and a genuinely misaligned start comes back as the server's own 422,
  // surfaced through the ordinary error banner.
  //
  // Smart cut skips this check entirely: an off-keyframe in-point is
  // exactly what it exists to handle, so asking the user to bracket it
  // first would be asking them to give up the one thing they turned the
  // toggle on for.
  const attemptSave = (saveAsNew: boolean) => {
    if (!smart && readyTimes && !isOnKeyframe(markIn, readyTimes)) {
      const [lo, hi] = bracketingKeyframes(markIn, readyTimes);
      setConfirm({ saveAsNew, lo, hi });
      return;
    }
    void doSave(saveAsNew);
  };

  // chooseBracket applies the chosen keyframe to the in-point and closes
  // the panel — it deliberately does not also save. The user picked a
  // different starting frame than the one they marked; seeing that
  // reflected in the range highlight before it is written is the same
  // "positioning is free, committing is deliberate" split ThumbnailPicker
  // already established with its own Preview step.
  const chooseBracket = (t: number) => {
    setMarkIn(t);
    seekTo(t);
    setSavedAsNew(undefined);
    setConfirm(null);
  };

  if (error && !file) return <div className="empty">{error}</div>;
  if (!file) return <div className="empty">Loading…</div>;

  // A video-file feature, same as chapters and the thumbnail picker — a
  // mixed library also holds stills, so this reads the file's own kind.
  const isVideo = fileKind(file, libTypes) === "video";
  const canEdit = isVideo && (session.admin || session.roles?.[file.library] === "admin");
  const writable = libWritable[file.library];
  const mounted = libMounted[file.library] !== false;
  // Smart cut refuses some HEVC sources (iPhone footage: its encoder's
  // settings can't share one Apple-playable MP4 track with re-encoded
  // edges) rather than re-encoding the whole range — the hint says so.
  const isHEVC = file.video_codec === "hevc";

  const disabledReason = !canEdit
    ? "Cutting requires video library write access"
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
              : smart && !profileId
                ? "Smart cut needs at least one encoding profile defined in Settings > Server"
                : undefined;
  const canSave = !disabledReason && !saving;
  // "(no re-encoding)" used to suffix the plain case too — dropped
  // (real-use feedback): the toggle's own prominence, plus its own help-
  // sheet section, already sets the expectation that a save is lossless
  // unless Smart Cut says otherwise, so the plain label needs nothing
  // extra. The smart case keeps its suffix — that's the one genuinely
  // surprising fact a button label should still say up front.
  const saveLabel = (verb: string) => (smart ? `${verb} (smart, frame-exact)` : verb);

  return (
    <div className="chapter-editor">
      {/* Pinned like the detail page's header (.detail-sticky) so Back
          and Save stay reachable when scrolled down. */}
      <div className="detail-sticky">
        <a className="back" href={backHref} onClick={onBack}>
          ← Back to details
        </a>
        <div className="detail-head">
          <h2>Cut Video — {file.title ?? file.path.split("/").pop()}</h2>
          <button
            className="raw-btn primary"
            onClick={() => attemptSave(false)}
            disabled={!canSave}
            title={disabledReason}
          >
            {saving ? "Saving…" : saveLabel("Save cut")}
          </button>
          <button
            className="raw-btn"
            onClick={() => attemptSave(true)}
            disabled={!canSave}
            title={disabledReason}
          >
            {saveLabel("Save as new")}
          </button>
        </div>
      </div>
      {error && <div className="empty">{error}</div>}
      {!isVideo && <div className="empty">A video can only be cut for video files.</div>}
      {!mounted && (
        <div className="warning">
          This library is <b>offline</b> — its source is not mounted. The video
          can't be loaded and a cut can't be saved. Reconnect the source to cut
          it.
        </div>
      )}
      {playError && (
        <div className="warning">
          This browser couldn't play this file directly — the likeliest cause
          is an iPhone HEVC <code>.mov</code>, exactly the footage this cutter
          is aimed at. A lossless cut needs a working preview to pick the range
          from, so cutting is disabled here.{" "}
          {/\.mov$/i.test(file.path) && (
            <>
              Go back to the file and use <b>Convert to MP4…</b> first, then
              cut the converted file.
            </>
          )}
        </div>
      )}
      {savedAsNew && (
        <div className="cutter-saved-as-new">
          Saved as a new file — <a href={`#/file/${savedAsNew.id}`}>open it</a>.
        </div>
      )}
      {droppedNote && <div className="hint">Not kept: {droppedNote}</div>}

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
        onPause={(e) => {
          setPaused(true);
          // The other of the two moments the live indicator catches up —
          // see `badgeTime`'s own doc comment.
          setBadgeTime(e.currentTarget.currentTime);
        }}
        onTimeUpdate={(e) => {
          setCurrentTime(e.currentTarget.currentTime);
          recovery.noteTime(e.currentTarget.currentTime);
        }}
        onLoadStart={recovery.onLoadStart}
        onLoadedMetadata={(e) => {
          setDuration(e.currentTarget.duration || file.duration || 0);
          setBadgeTime(0);
          vol.apply();
          recovery.recoverOnLoadedMetadata(e.currentTarget);
        }}
        onError={() => setPlayError(true)}
      />

      {/* The waveform this lane was reserved for (video cutter item
          decision 4) — built once (enhance-subtitles item stage 4) and
          shared verbatim with the subtitle editor — together with the
          same scrub bar the player and the other two editors use, the
          two zoomed as one (TC-0136). On
          the bar, ticks are the keyframe index (finding 17) and the
          highlighted band is the range a save would keep. One set of
          onScrub/live-seek handlers drives both, so dragging the
          waveform scrubs exactly like dragging the bar. */}
      <Timeline
        id={file.id}
        duration={duration}
        currentTime={currentTime}
        laneClassName="cutter-waveform-lane"
        // Blocky past one bucket per column, but still good for finding
        // where a sound starts and ends. The Apple cutter's
        // `VideoCutMath.zoomCap` is the same number; change them together.
        maxZoom={1024}
        onSeek={seekTo}
        onScrubStart={handleScrubStart}
        onScrub={handleScrub}
        onScrubEnd={handleScrubEnd}
        scrub={{
          chapters: kfChapters,
          activeIndex: kfActiveIndex,
          markRange: [markIn, effectiveOut],
          alwaysShowHandle: true,
        }}
      />
      {keyframes.state === "unavailable" && (
        <div className="cutter-kf-hint">
          Keyframe navigation isn't available for this file right now — Save
          still works, but an off-keyframe start point may be rejected.
        </div>
      )}

      {/* Transport row laid out around play/pause, per the maintainer's
          LosslessCut reference (decision 2): prev-keyframe, step back,
          play/pause in the centre, step forward, next-keyframe, set-in
          and set-out either side. A 3-cell grid — not a flex row with
          justify-content:center — so the button cluster stays truly
          centered on the video's width regardless of the volume
          control's own width sitting in the third cell; a flex row would
          pull the visual center toward the empty side the moment
          anything occupies the other one. Volume moves here from its old
          spot beside the time readout (real-use feedback: it's the least-
          used control, so it belongs out of the way, not on the row
          holding the one number people actually watch). */}
      <div className="cutter-transport-row">
        <span />
        <div className="cutter-transport">
          <button
            className="raw-btn"
            onClick={setInAtPlayhead}
            title="Set in-point at the playhead (i)"
          >
            Set In
          </button>
          <button
            onClick={jumpToPrevKeyframe}
            disabled={!readyTimes || prevKeyframe(currentTime, readyTimes) === null}
            title="Previous keyframe ([)"
          >
            |&lt;
          </button>
          <button onClick={() => skip(-FINE_SECONDS)} title={`Back ${FINE_SECONDS}s (,)`}>
            &lt;
          </button>
          <button
            className="cutter-play-btn"
            onClick={togglePlay}
            title={paused ? "Play (space)" : "Pause (space)"}
          >
            {paused ? "▶" : "⏸"}
          </button>
          <button onClick={() => skip(FINE_SECONDS)} title={`Forward ${FINE_SECONDS}s (.)`}>
            &gt;
          </button>
          <button
            onClick={jumpToNextKeyframe}
            disabled={!readyTimes || nextKeyframe(currentTime, readyTimes) === null}
            title="Next keyframe (])"
          >
            &gt;|
          </button>
          <button
            className="raw-btn"
            onClick={setOutAtPlayhead}
            title="Set out-point at the playhead (o)"
          >
            Set Out
          </button>
        </div>
        <div className="cutter-transport-volume">
          <VolumeControl {...vol} />
        </div>
      </div>

      {/* The playhead time, still centered under play/pause exactly as
          before — no duration here any more, redundant with the
          out-point's own default (the file's end), which the marks row
          below already shows. The live on-keyframe indicator rides in
          its own right-hand cell, left-justified there, rather than as a
          second flex item beside the time: that centered the *pair* as
          one group, which visibly shifted the time itself off-center —
          two earlier real-use rounds are why this is a 3-column grid
          (`1fr auto 1fr`, mirroring `.cutter-transport-row`'s own
          layout) instead of either a flex row or a second `.player-time`
          child. */}
      <div className="cutter-time-row">
        <span />
        <span className="player-time">
          <span className="pt-now">{preciseTime(currentTime)}</span>
        </span>
        <span className="cutter-time-row-status">
          {(smart || readyTimes) && (
            <span
              className={"cutter-kf-badge " + (liveOnKeyframe || smart ? "ok" : "warn")}
              title={
                liveOnKeyframe
                  ? "The playhead is on a keyframe — pressing Set In here gives a lossless cut"
                  : smart
                    ? "Not on a keyframe — Smart cut will re-encode a small piece to start exactly here anyway"
                    : "Not on a keyframe — Save will ask you to choose the nearest one"
              }
            >
              {liveOnKeyframe
                ? "● playhead on keyframe"
                : smart
                  ? "● smart cut will handle this"
                  : "○ playhead not on a keyframe"}
            </span>
          )}
        </span>
      </div>

      {/* In at the left edge, Out at the right — matching the
          maintainer's LosslessCut reference, which keeps the two ends of
          a trim visually pinned to the two ends of the row. Each
          keyframe badge carries a fixed width (see .cutter-kf-badge) so
          toggling on/off keyframe — which changes the badge's text
          length — never shifts the time button or label beside it. */}
      <div className="cutter-marks">
        <div className="cutter-mark">
          <span className="cutter-mark-label">In</span>
          <button className="raw-btn" onClick={() => seekTo(markIn)} title="Jump to the in-point">
            {preciseTime(markIn)}
          </button>
          <span
            className={"cutter-kf-badge " + (inOnKeyframe || smart ? "ok" : "warn")}
            title={
              inOnKeyframe
                ? "On a keyframe — a lossless cut can start exactly here"
                : smart
                  ? "Not on a keyframe — Smart cut will re-encode a small piece to start exactly here anyway"
                  : "Not on a keyframe — Save will ask you to choose the nearest one"
            }
          >
            {inOnKeyframe ? "● on keyframe" : smart ? "● smart cut will handle this" : "○ not on a keyframe"}
          </span>
        </div>
        <div className="cutter-mark">
          <span className="cutter-mark-label">Out</span>
          <button
            className="raw-btn"
            onClick={() => seekTo(effectiveOut)}
            title="Jump to the out-point"
          >
            {preciseTime(effectiveOut)}
          </button>
          <span
            className={"cutter-kf-badge " + (outOnKeyframe ? "ok" : "info")}
            title="The out-point is never required to land on a keyframe — a lossless cut simply stops copying there."
          >
            {outOnKeyframe ? "● on keyframe" : "○ keyframe not required"}
          </span>
        </div>
      </div>

      {/* Smart cut (stage 7): opt-in, low-visual-weight, and deliberately
          not promoted alongside the two Save buttons above it — the
          maintainer's own note #3 keeps this a secondary path, not the
          headline verb. Turning it on removes the keyframe requirement
          from both Save buttons above (see attemptSave) rather than
          adding separate buttons of its own. */}
      <div className="cutter-smart-row">
        <label className="cutter-smart-toggle">
          <input type="checkbox" checked={smart} onChange={(e) => setSmart(e.target.checked)} />
          Smart cut — frame-exact, re-encodes only the small parts outside
          the nearest keyframes when possible
        </label>
        {/* No profile picker any more — removed after real-device testing.
            Cutting an H.264 source with the only defined profile named
            "h265 medium" selected read as if Smart Cut were about to
            re-encode to H.265, when the codec has always matched the
            source regardless of the chosen profile: the picker was showing
            a choice that didn't describe what would actually happen. Smart
            Cut now silently uses whatever profile exists (SMART_CUT_QUALITY/
            SMART_CUT_AUDIO_BITRATE above always override its stored
            quality/audio bitrate too) and this is the one line explaining
            what will actually happen instead. */}
        {smart &&
          (profiles && profiles.length > 0 ? (
            <span className="cutter-smart-hint">
              Matches this file's codec ({codecLabel(file.video_codec)})
              automatically, at high quality.
              {" Only the edges are re-encoded."}
              {isHEVC && " Some HEVC sources (iPhone footage) can't be smart-cut and are refused — cut on keyframes instead."}
            </span>
          ) : (
            <span className="cutter-smart-hint">
              No encoding profiles are defined yet — create one in Settings
              &gt; Server first.
            </span>
          ))}
      </div>

      {/* Collapsed by default (video cutter item's own on-demand-help
          cleanup): a first-time user reads this once, an experienced one
          doesn't have to keep scrolling past it. Was a permanent paragraph
          here on every open — the maintainer's own read on it: "too
          cluttered with text and information that's only useful the first
          time." The `.chapter-edit-hint` class stays on each section's own
          body text purely for its styling, shared with the chapter editor/
          subtitle editor/thumbnail picker's own identical hints — those
          stay permanent, single-paragraph, unaffected by this.

          Broken into titled sections (apple-cutter-parity tracker item,
          real-use follow-up), rather than one run-on paragraph after the
          shortcuts line — matching Apple's own `CutHelpSheet`
          (VideoCutterView.swift), a plain List with one Section per
          concept, which reads better on a phone than a dense paragraph
          does. The three concept sections below reuse Apple's own wording
          verbatim wherever the behavior is identical (Smart Cut, Set Out);
          the keyframe section's *first* sentence is shared the same way,
          but its second sentence is web-specific by necessity — web lets a
          mark land anywhere and resolves an off-keyframe in-point at Save
          via the bracket-confirm modal below, where Apple instead disables
          Set In until the playhead is already on one. Maximizing the
          reused wording here is deliberate prep for an eventual shared-
          strings/i18n pass across clients, not just tidiness. */}
      <details className="cutter-help">
        <summary>Keyboard shortcuts &amp; how cutting works</summary>
        <div className="cutter-help-section">
          <div className="cutter-help-heading">Keyboard shortcuts</div>
          <div className="chapter-edit-hint">
            <kbd>space</kbd> play/pause, <kbd>←</kbd>/<kbd>→</kbd> seek ±
            {SKIP_SECONDS}s, <kbd>shift</kbd>+<kbd>←</kbd>/<kbd>→</kbd> ±1&nbsp;min,{" "}
            <kbd>,</kbd>/<kbd>.</kbd> ±{FINE_SECONDS}s, <kbd>[</kbd>/<kbd>]</kbd>{" "}
            prev/next keyframe, <kbd>i</kbd>/<kbd>o</kbd> set in/out at the
            playhead, <kbd>m</kbd> mute.
          </div>
        </div>
        <div className="cutter-help-section">
          <div className="cutter-help-heading">Set In</div>
          <div className="chapter-edit-hint">
            A lossless cut (no re-encoding) can only start on a keyframe — a
            frame the video doesn't need any other frame to decode. A mark
            may land anywhere; Save asks you to choose the nearest keyframe
            if the in-point isn't already on one, unless Smart Cut is on.
          </div>
        </div>
        <div className="cutter-help-section">
          <div className="cutter-help-heading">Smart Cut</div>
          <div className="chapter-edit-hint">
            Turn on Smart Cut to start the cut anywhere, not just on a
            keyframe. The server re-encodes only the small piece outside the
            nearest keyframe and copies the rest untouched, so most of the
            file is still never re-encoded.
          </div>
        </div>
        <div className="cutter-help-section">
          <div className="cutter-help-heading">Set Out</div>
          <div className="chapter-edit-hint">
            The out-point is never required to land on a keyframe — a
            lossless cut simply stops copying there.
          </div>
        </div>
      </details>

      {confirm &&
        (() => {
          const { lo, hi } = confirm;
          return (
            <Modal title="Choose a keyframe for the start point" onClose={() => setConfirm(null)}>
              <div className="modal-body">
                <p>
                  {preciseTime(markIn)} is not a keyframe — a lossless cut can
                  only start exactly on one. Choose the keyframe just before or
                  just after the mark:
                </p>
                <div className="cutter-bracket-choices">
                  {lo !== null && (
                    <button className="raw-btn" onClick={() => chooseBracket(lo)}>
                      Use {preciseTime(lo)} ({(markIn - lo).toFixed(3)}s earlier)
                    </button>
                  )}
                  {hi !== null && (
                    <button className="raw-btn" onClick={() => chooseBracket(hi)}>
                      Use {preciseTime(hi)} ({(hi - markIn).toFixed(3)}s later)
                    </button>
                  )}
                </div>
                {lo === null && hi === null && (
                  <p className="empty">No keyframes are indexed near this point yet.</p>
                )}
              </div>
            </Modal>
          );
        })()}
    </div>
  );
}
