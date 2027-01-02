// The transcode fallback for a file this browser cannot play directly.
//
// Direct play (`GET /api/files/{id}/stream`, a plain byte-range read) is
// the path every browser and every native client takes, permanently. This
// module is what happens *after* that has already failed for one file, on
// one machine: it points the same <video> element at the server's
// segmented HLS endpoints instead.
//
// Three things about it are deliberate and easy to undo by accident:
//
//   1. It never looks at the user agent, and never at the codec. Firefox
//      on Apple Silicon decodes HEVC in hardware and direct-plays the
//      2,704-file HEVC bucket of the real library today; the same build on
//      a Linux box may not. The only trustworthy signal is "this file did
//      not play *here*", so the trigger is a failure, not an identity.
//   2. hls.js is behind a dynamic import(). Vite splits it into its own
//      chunk, so a browser that direct-plays never downloads a byte of it,
//      and Safari — which plays HLS natively in a <video> — never
//      downloads it either. That claim is the whole reason a fallback is
//      affordable at all, and `npm run build` emitting a separate
//      hls.js chunk is what keeps it true.
//   3. There are three triggers, not one, and each was found the hard way.
//      `error`/MediaError is the obvious one. The **stall watchdog** is not
//      optional: two of the five files in the stage 1 survey (an mkv
//      container, and an mp4/AC-3 file on seek) hang with
//      `readyState`/`networkState` frozen and **never fire an error event
//      at all**. And the **silent-audio check** exists because a file can
//      fail without failing to play: Firefox renders the picture of an
//      h264 + PCM `.MOV` perfectly while dropping the sound, with no
//      error, no stall, and a happily advancing playhead. Every trigger
//      before it detected a failure to *play*; that file plays. The
//      **missing-picture check** is its mirror image: an MPEG-4 Part 2
//      video (402 files in the real library) plays its audio in Firefox
//      and Chromium/Brave with no picture and, again, no error at all —
//      while Safari, which decodes it through the OS, shows it fine.
import { useCallback, useEffect, useRef, useState } from "react";

// Type-only, and written as an inline `import()` type so nothing about
// hls.js reaches the emitted JavaScript. The value arrives through the
// dynamic import() in `engage` and nowhere else.
type HlsCtor = typeof import("hls.js").default;

// How long the picture may be frozen, with no bytes arriving either,
// before we treat it as a hang rather than a buffer.
//
// Both halves matter. A frozen playhead on its own is just re-buffering,
// which is normal and common on a slow link — the maintainer's Linux
// server is on USB 2.0 WiFi and re-buffers legitimately. What separates a
// hang from a buffer is that a hang stops *downloading* too, so a recent
// `progress` event vetoes the watchdog. Twelve seconds is long enough that
// a real rebuffer on that link rides through it, and short enough that a
// stranded viewer has not yet given up and closed the tab.
const STALL_MS = 12_000;

// Segments are produced live, so the first one costs an ffmpeg start and,
// on the re-encode path, a real encode. hls.js's 20s default is tuned for
// a static CDN and would abandon a segment this server is still writing.
const FRAG_TIMEOUT_MS = 60_000;

// How long the transcoding notice stays up.
const NOTICE_MS = 4_000;

// How long to let playback run before concluding the audio track is
// missing rather than merely not decoded yet.
//
// Chrome reports audio through a decoded-byte counter that starts at zero,
// so asking too early accuses every file. Two and a half seconds of
// *elapsed media* — not wall time, so a slow link cannot trip it — is long
// past the point where a present track would have produced bytes.
const AUDIO_CHECK_SECONDS = 2.5;

// The offer thresholds.
//
// ⚠️ These describe a case the stall watchdog is deliberately blind to, and
// the two must not be confused. The watchdog asks "has this stopped?" and
// is vetoed by `progress`, because an ordinary re-buffer on a slow link
// looks identical to a hang and must not start a transcode. This asks a
// different question — **"is the buffer losing ground?"** — which has a
// definite answer and a different response: tell the viewer, and let them
// choose.
//
// The rule behind it, measured on a real bad link: direct play recovers if
// and only if the buffer fills faster than it drains. A 18 Mbps file over a
// ~37 Mbps link spun for ~30s and then played perfectly; a 119 Mbps file
// over the same link ran at 0.30x with no path to catching up, and nothing
// in the player ever said so.
// ⚠️ The signal is the buffer's **trend**, not its size. The first cut asked
// "is the lead under 3 seconds", which never fired on the case it was built
// for: a 1.7 Mbps file over a 0.8 Mbps link sat 9 seconds ahead — apparently
// healthy — while downloading at 0.48x and quietly draining toward a stall.
// A large lead that is shrinking is the failure; a small one that is growing
// is fine.
const OFFER_WINDOW_MS = 15_000; // watch the lead over this long before judging
const OFFER_EMPTY_SECONDS = 45; // ...and offer if it will run dry within this

// How long with literally no bytes arriving before a flat/shrinking lead is
// read as "not currently downloading" rather than "losing the race".
// Chromium paces ahead-buffering to a target and then stops fetching
// entirely once it judges the buffer deep enough — indistinguishable from a
// stalled network by bufferedEnd alone, and easily long enough to span the
// whole OFFER_WINDOW_MS window on a fast LAN link, where the target is
// reached within seconds of hitting play. Measured: a local Mac Mini M4 on
// the same LAN as the server, 1080p h264, offered a transcode shortly after
// a plain, un-skipped play with no real degradation — the buffer had
// already reached its own pacing target and paused, and the window landed
// entirely inside that pause.
const PACE_IDLE_MS = 3_000;

// mode is which source the <video> is being fed from.
//
//   direct — the normal byte-range read; nothing here has engaged.
//   native — the playlist handed straight to the element. Safari plays
//            HLS with no library, so it loads no JS at all.
//   mse    — hls.js feeding the same element through Media Source
//            Extensions. Firefox and Chrome.
//   failed — direct play failed and the fallback could not take over.
export type FallbackMode = "direct" | "native" | "mse" | "failed";

// why the fallback engaged, for the notice shown to the viewer.
type Reason = "error" | "stall" | "audio" | "video" | "slow";

// hasDecodedAudio reports whether the element actually got an audio track:
// true, false, or null when this browser will not say.
//
// Both properties are non-standard, and there is no standard alternative
// that works: `audioTracks` is absent in Firefox and off by default in
// Chrome. Safari needs neither — it decodes the formats this catches.
//
// ⚠️ Null is not false. A browser that will not answer must never have a
// transcode started on its behalf.
function hasDecodedAudio(v: HTMLVideoElement): boolean | null {
  const el = v as HTMLVideoElement & {
    mozHasAudio?: boolean;
    webkitAudioDecodedByteCount?: number;
  };
  if (typeof el.mozHasAudio === "boolean") return el.mozHasAudio;
  if (typeof el.webkitAudioDecodedByteCount === "number") {
    return el.webkitAudioDecodedByteCount > 0;
  }
  return null;
}

// hasDecodedVideo reports whether the element is actually producing a
// picture: true, false, or null when this browser will not say.
//
// Two signals, either of which is a definite "no". A browser that cannot
// decode the video track drops it, and the element then reports a
// 0-pixel-wide picture once its metadata is in. And a track that is kept
// but never decodes leaves the decoded-frame count at zero —
// getVideoPlaybackQuality() is standard in all three engines, with WebKit's
// older counter as a fallback.
//
// ⚠️ As with audio, null is not false: a browser that will not answer must
// never have a transcode started on its behalf.
function hasDecodedVideo(v: HTMLVideoElement): boolean | null {
  if (v.readyState >= HTMLMediaElement.HAVE_METADATA && v.videoWidth === 0) return false;
  const quality = v.getVideoPlaybackQuality?.();
  if (quality) return quality.totalVideoFrames > 0;
  const el = v as HTMLVideoElement & { webkitDecodedFrameCount?: number };
  if (typeof el.webkitDecodedFrameCount === "number") return el.webkitDecodedFrameCount > 0;
  return null;
}

export interface Fallback {
  mode: FallbackMode;
  // The <video>'s src for this mode. Undefined under MSE, where hls.js
  // owns the property and React must not write the attribute — see the
  // ordering note on the attach effect below.
  src: string | undefined;
  // What to tell the viewer. Empty while direct play is working.
  notice: string;
  // Present while the notice is one the viewer may close.
  dismissNotice: (() => void) | undefined;
  // Wire to the element's own events.
  onError: (v: HTMLVideoElement) => void;
  onProgress: () => void;
  // Call from onEnded. True when the file "ended" without ever showing a
  // picture and the fallback took over: that was not the end of anything, so
  // the owner must not move on to the next file.
  onEnded: (v: HTMLVideoElement) => boolean;
  // Call from onLoadedMetadata: puts the playhead back where the viewer
  // was and resumes, once the fallback's source has loaded.
  onLoadedMetadata: (v: HTMLVideoElement) => void;
  // True when the connection has been measured as unable to carry this
  // file. An **offer**, never an action: the player shows it and the viewer
  // decides. Dismissing it is final for this file.
  offered: boolean;
  acceptOffer: () => void;
  dismissOffer: () => void;
}

// diagnose turns a MediaError into a sentence and a verdict.
//
// The old handler ignored `code` entirely and blamed HEVC unconditionally,
// which was wrong for every container and audio failure and wrong for HEVC
// on hardware that decodes it. `engage` is false for the two codes a
// transcode cannot fix — re-encoding a file the network could not deliver
// only burns a CPU to fail the same way.
function diagnose(err: MediaError | null): { engage: boolean; text: string } {
  switch (err?.code) {
    case MediaError.MEDIA_ERR_ABORTED:
      return { engage: false, text: "Playback was aborted." };
    case MediaError.MEDIA_ERR_NETWORK:
      return {
        engage: false,
        text: "Playback stopped: the connection to the server was lost.",
      };
    case MediaError.MEDIA_ERR_DECODE:
      return { engage: true, text: "This browser could not decode this file." };
    case MediaError.MEDIA_ERR_SRC_NOT_SUPPORTED:
      return {
        engage: true,
        text: "This browser does not support this file's container or codecs.",
      };
    default:
      // No MediaError at all is unusual but not impossible; treat it the
      // same as an unsupported source rather than stranding the viewer.
      return { engage: true, text: "This browser could not play this file." };
  }
}

function noticeFor(reason: Reason, cause: string): string {
  const why =
    reason === "stall"
      ? "This file stopped responding in this browser"
      : reason === "audio"
        ? "This browser played this file without its audio"
        : reason === "video"
          ? "This browser played this file without its picture"
        : reason === "slow"
          ? "This connection could not keep up with this file"
          : cause.replace(/\.$/, "");
  // Deliberately does not claim a resolution unconditionally: the server
  // stream-copies whatever it can, and a file that failed only on its
  // container is passed through untouched at full resolution. Only the
  // re-encode path is capped.
  return (
    `${why}, so the server is transcoding it live. ` +
    "Seeking still works, but starting and skipping take a moment, and any " +
    "video that has to be re-encoded is capped at 1080p."
  );
}

// canPlayHlsNatively is Safari (and iOS anything). It plays an HLS
// playlist in a plain <video>, so the library is never fetched there.
function canPlayHlsNatively(v: HTMLVideoElement): boolean {
  return v.canPlayType("application/vnd.apple.mpegurl") !== "";
}

/**
 * useHlsFallback watches one <video> and takes over its source if the file
 * fails to play directly.
 *
 * `enabled` is the caller's veto: a file with no known duration has no
 * timeline, so the server cannot segment it and there is nothing to fall
 * back to.
 */
export function useHlsFallback(opts: {
  videoRef: React.RefObject<HTMLVideoElement | null>;
  directURL: string;
  playlistURL: string;
  enabled: boolean;
  // Whether the viewer currently wants playback. The watchdog only runs
  // while they do: a paused player that never loaded is not a bug the
  // viewer is waiting on, and a watchdog ticking against it would engage a
  // transcode nobody asked for.
  playing: boolean;
  // Whether the *index* says this file carries an audio track. The
  // silent-audio check is a comparison between what the file has and what
  // this browser got — never a judgement about the codec itself, which is
  // the same rule every other trigger here follows.
  expectsAudio: boolean;
  // Whether the index says this file carries a video track — the same
  // comparison, for the picture.
  expectsVideo: boolean;
}): Fallback {
  const { videoRef, directURL, playlistURL, enabled, playing, expectsAudio, expectsVideo } = opts;

  const [mode, setMode] = useState<FallbackMode>("direct");
  const [notice, setNotice] = useState("");
  // The constructor, once imported. Held in state rather than a ref
  // because the attach effect has to re-run when it arrives.
  const [Ctor, setCtor] = useState<{ v: HlsCtor } | null>(null);

  // Reset when the element is pointed at a different file. Player is keyed
  // by file id and remounts, so this is belt and braces — but a fallback
  // that leaked across files would transcode a file that plays fine.
  const modeRef = useRef(mode);
  modeRef.current = mode;
  const [offered, setOffered] = useState(false);
  // Dismissal is final for this file: an offer that keeps coming back is a
  // nag, and the viewer has already told us they are content to wait.
  const offerDeclined = useRef(false);
  const resumeRef = useRef(false);
  // Where to put the playhead once the fallback's source is loaded.
  //
  // ⚠️ This has to be captured here rather than left to useVideoRecovery,
  // which exists to do exactly this job and cannot. Swapping the source
  // empties the element, and an emptied element reports `currentTime` 0
  // and fires `timeupdate` saying so — which reaches recovery's
  // `noteTime` and overwrites the position it was holding with zero,
  // before its own restore ever runs. Measured: seeking an AC-3 file to
  // 1:40, hanging, and falling back landed the viewer at 0:00.
  const resumeAt = useRef(0);
  const progressAt = useRef(0);

  // While the transcode is playing, the notice is only news the first time:
  // over a folder of files that all need it, a banner that stays is a nag. It
  // goes by itself after NOTICE_MS (as on the native clients). A failure is the
  // only thing on screen that explains itself, so it stays.
  const transcoding = (mode === "native" || mode === "mse") && notice !== "";
  const dismissNotice = useCallback(() => setNotice(""), []);
  useEffect(() => {
    if (!transcoding) return;
    const timer = window.setTimeout(dismissNotice, NOTICE_MS);
    return () => window.clearTimeout(timer);
  }, [transcoding, notice, dismissNotice]);

  const fail = useCallback((text: string) => {
    setMode("failed");
    setNotice(text);
  }, []);

  const engage = useCallback(
    async (reason: Reason, cause: string) => {
      if (!enabled || modeRef.current !== "direct") return;
      const v = videoRef.current;
      if (!v) return;
      // Claim the transition synchronously: the error event and the
      // watchdog can both fire before the dynamic import resolves, and two
      // concurrent engagements would attach two hls.js instances to one
      // element.
      modeRef.current = "native";
      resumeRef.current = !v.paused;
      resumeAt.current = v.currentTime;

      if (canPlayHlsNatively(v)) {
        setMode("native");
        setNotice(noticeFor(reason, cause));
        return;
      }
      try {
        // The one dynamic import. Nothing above this line pulls hls.js
        // into the main bundle.
        const mod = await import("hls.js");
        if (!mod.default.isSupported()) {
          fail(`${cause} Its transcode fallback needs Media Source Extensions, which this browser does not have.`);
          return;
        }
        setCtor({ v: mod.default });
        modeRef.current = "mse";
        setMode("mse");
        setNotice(noticeFor(reason, cause));
      } catch {
        fail(`${cause} The transcode fallback could not be loaded.`);
      }
    },
    [enabled, videoRef, fail]
  );

  const onError = useCallback(
    (v: HTMLVideoElement) => {
      // Under MSE the element's errors are hls.js's to handle and report;
      // re-entering engage here would loop.
      if (modeRef.current !== "direct") return;
      const { engage: should, text } = diagnose(v.error);
      if (!should) {
        setNotice(text);
        return;
      }
      if (!enabled) {
        setNotice(`${text} It has no known duration, so it cannot be transcoded either; re-scan the library.`);
        return;
      }
      void engage("error", text);
    },
    [enabled, engage]
  );

  // The missing-picture check for a file that is over before that check looks:
  // one shorter than AUDIO_CHECK_SECONDS, or one of which the browser decodes
  // nothing at all. Brave on Linux puts an iPhone HEVC clip whose first audio
  // track is Apple's spatial audio at its end at once, with no error.
  const onEnded = useCallback(
    (v: HTMLVideoElement): boolean => {
      if (!enabled || !expectsVideo || modeRef.current !== "direct") return false;
      // Only the 0-wide picture, not hasDecodedVideo's frame count: a short file
      // played in a background tab may end with no frame decoded.
      if (v.videoWidth !== 0) return false;
      void engage("video", "This browser could not decode this file's video track.");
      // Set after engage, which took the position and the paused state of a
      // player at its end: the viewer asked to watch this, from the start.
      resumeAt.current = 0;
      resumeRef.current = true;
      return true;
    },
    [enabled, expectsVideo, engage]
  );

  const onProgress = useCallback(() => {
    progressAt.current = Date.now();
  }, []);

  const acceptOffer = useCallback(() => {
    setOffered(false);
    void engage("slow", "This connection cannot keep up with this file.");
  }, [engage]);

  const dismissOffer = useCallback(() => {
    offerDeclined.current = true;
    setOffered(false);
  }, []);

  // bufferedEnd is how far the download has reached past the playhead —
  // the end of the range the playhead currently sits in, not the furthest
  // range anywhere, because a range on the far side of a seek says nothing
  // about whether playback here can continue.
  const bufferedEnd = (v: HTMLVideoElement): number => {
    for (let i = 0; i < v.buffered.length; i++) {
      if (v.buffered.start(i) <= v.currentTime + 0.25 && v.buffered.end(i) >= v.currentTime) {
        return v.buffered.end(i);
      }
    }
    return v.currentTime;
  };

  // The "this link cannot carry this file" detector.
  //
  // Watches how far the download stays ahead of the playhead, and offers
  // only when that lead is **shrinking fast enough to run out**. Projecting
  // to empty rather than thresholding the rate is what tolerates a browser
  // that downloads in bursts: a lead that dips and recovers never reaches
  // zero, and only a trend that does is worth interrupting someone over.
  //
  // ⚠️ A seek is not a shrinking lead, even though it looks like one: it
  // moves the playhead to wherever the browser has not necessarily
  // buffered yet, so `lead` can fall from a healthy number to ~0 in one
  // tick with nothing wrong at all. Measured: seeking 20+ minutes into a
  // file that had been playing fine compared that stale pre-seek lead
  // against the post-seek ~0 and computed a near-instant "run dry" —
  // offering a transcode for a file the connection was carrying easily.
  // `seeking` discards the in-flight window so the next judgement starts
  // clean, from wherever the seek landed.
  //
  // ⚠️ A backgrounded/unfocused window isn't a shrinking lead either, for a
  // related reason — see the same discard inside the interval below.
  useEffect(() => {
    if (!enabled || mode !== "direct" || !playing) return;
    if (offered || offerDeclined.current) return;
    const v0 = videoRef.current;
    let since: { wall: number; lead: number } | null = null;
    const onSeeking = () => {
      since = null;
    };
    v0?.addEventListener("seeking", onSeeking);
    const id = setInterval(() => {
      const v = videoRef.current;
      if (!v) return;
      // A backgrounded or unfocused window is not a network signal, even
      // though it looks exactly like one: Chromium-family browsers throttle
      // how far ahead of playback they pre-buffer once a tab isn't visible
      // or the window isn't focused, to save memory/bandwidth on a tab
      // nobody is watching. That slows bufferedEnd's own growth with no
      // change in the actual link, which this loop cannot tell apart from
      // a real shrinking lead — so, like a seek, it discards the in-flight
      // window rather than let browser-side buffering pace be read as the
      // connection losing the race. Found on a fast local Mac (loopback,
      // no possible bandwidth constraint) offering a transcode purely from
      // switching windows away from the tab mid-playback.
      if (document.hidden || !document.hasFocus()) {
        since = null;
        return;
      }
      // See PACE_IDLE_MS: this is the same false signal as the
      // hidden/unfocused veto above, just triggered by the browser's own
      // ahead-buffer cap instead of tab visibility — a foregrounded tab on
      // a fast link hits that cap and pauses fetching too, and bufferedEnd
      // alone cannot tell that apart from the connection actually stalling.
      if (Date.now() - progressAt.current > PACE_IDLE_MS) {
        since = null;
        return;
      }
      const end = bufferedEnd(v);
      // A fully downloaded file has nothing left to lose. Its lead shrinks
      // by one second per second and it is completely fine.
      const total = v.duration || 0;
      if (total > 0 && end >= total - 1) {
        since = null;
        return;
      }
      const lead = end - v.currentTime;
      const now = Date.now();
      if (!since) {
        since = { wall: now, lead };
        return;
      }
      const elapsed = (now - since.wall) / 1000;
      if (elapsed < OFFER_WINDOW_MS / 1000) return;
      const shrinkPerSecond = (since.lead - lead) / elapsed;
      since = null;
      if (shrinkPerSecond <= 0) return; // holding its own, or gaining
      if (lead / shrinkPerSecond < OFFER_EMPTY_SECONDS) setOffered(true);
    }, 1000);
    return () => {
      clearInterval(id);
      v0?.removeEventListener("seeking", onSeeking);
    };
  }, [enabled, mode, playing, offered, videoRef]);

  // The stall watchdog. Runs only while direct play is in use and the
  // viewer wants playback.
  useEffect(() => {
    if (!enabled || mode !== "direct" || !playing) return;
    const v = videoRef.current;
    if (!v) return;
    let lastTime = v.currentTime;
    let aliveAt = Date.now();
    const id = setInterval(() => {
      const el = videoRef.current;
      if (!el) return;
      if (el.currentTime !== lastTime) {
        // The picture is moving. Nothing is wrong.
        lastTime = el.currentTime;
        aliveAt = Date.now();
        return;
      }
      // Frozen — but bytes are still arriving, so this is a buffer, not a
      // hang. This is the check that keeps a slow link from being
      // mistaken for an unplayable file.
      if (Date.now() - progressAt.current < STALL_MS) return;
      if (Date.now() - aliveAt < STALL_MS) return;
      void engage("stall", "This browser stopped responding on this file.");
    }, 1000);
    return () => clearInterval(id);
  }, [enabled, mode, playing, videoRef, engage]);

  // The silent-audio check.
  //
  // Unlike the stall watchdog this is not a race against a timeout: the
  // condition is permanent, so it is checked once playback has clearly
  // happened and then left alone. It is also the one trigger that fires
  // for a file which is playing perfectly well by every other measure —
  // which is exactly why nothing else catches it.
  useEffect(() => {
    if (!enabled || mode !== "direct" || !playing || !expectsAudio) return;
    const id = setInterval(() => {
      const v = videoRef.current;
      if (!v || v.currentTime < AUDIO_CHECK_SECONDS) return;
      // Only a definite "no": null means the browser would not say, and a
      // transcode must never be started on a guess.
      if (hasDecodedAudio(v) !== false) {
        clearInterval(id);
        return;
      }
      clearInterval(id);
      void engage("audio", "This browser could not decode this file's audio track.");
    }, 500);
    return () => clearInterval(id);
  }, [enabled, mode, playing, expectsAudio, videoRef, engage]);

  // The missing-picture check: the silent-audio check's mirror image, run
  // the same way — once enough media has played that a present track would
  // have produced frames, then left alone.
  useEffect(() => {
    if (!enabled || mode !== "direct" || !playing || !expectsVideo) return;
    const id = setInterval(() => {
      const v = videoRef.current;
      if (!v || v.currentTime < AUDIO_CHECK_SECONDS) return;
      clearInterval(id);
      if (hasDecodedVideo(v) !== false) return;
      void engage("video", "This browser could not decode this file's video track.");
    }, 500);
    return () => clearInterval(id);
  }, [enabled, mode, playing, expectsVideo, videoRef, engage]);

  // Attach hls.js. This runs *after* React has committed `src: undefined`
  // and removed the attribute — which is why the mode is set first and the
  // attach happens here rather than inline in engage. Attaching before the
  // commit would have React remove the blob URL hls.js just installed.
  useEffect(() => {
    if (mode !== "mse" || !Ctor) return;
    const v = videoRef.current;
    if (!v) return;
    const hls = new Ctor.v({ fragLoadingTimeOut: FRAG_TIMEOUT_MS });
    hls.on(Ctor.v.Events.ERROR, (_event, data) => {
      if (!data.fatal) return;
      // hls.js recovers non-fatal errors itself. A fatal one is worth
      // showing the server's own words for: "already transcoding as many
      // videos as it can at once" is an answer the viewer can act on, and
      // a bare "playback failed" is not.
      const body = data.response?.data;
      let msg = "";
      if (typeof body === "string") {
        try {
          msg = String(JSON.parse(body).error ?? "");
        } catch {
          msg = body.length < 200 ? body : "";
        }
      }
      if (!msg && data.response?.code) {
        msg = `the server answered ${data.response.code}${
          data.response.text ? " " + data.response.text : ""
        }`;
      }
      hls.destroy();
      fail(
        msg
          ? `This browser could not play this file, and the transcode fallback failed: ${msg}`
          : "This browser could not play this file, and the transcode fallback failed."
      );
    });
    hls.attachMedia(v);
    hls.loadSource(playlistURL);
    return () => hls.destroy();
  }, [mode, Ctor, playlistURL, videoRef, fail]);

  const onLoadedMetadata = useCallback((v: HTMLVideoElement) => {
    if (modeRef.current === "direct" || modeRef.current === "failed") return;
    // Above 1s only, for the same reason recovery uses that bound: a file
    // that failed at the very start has nothing to restore, and seeking a
    // freshly attached MSE source to ~0 only costs a fragment reload.
    if (resumeAt.current > 1) {
      v.currentTime = resumeAt.current;
      resumeAt.current = 0;
    }
    if (!resumeRef.current) return;
    resumeRef.current = false;
    void v.play().catch(() => {});
  }, []);

  // `failed` gets no src at all: re-pointing the element at a file we
  // have just proved it cannot play would refetch it to fail again.
  const src =
    mode === "direct" ? directURL : mode === "native" ? playlistURL : undefined;

  return {
    mode,
    src,
    notice,
    // Set only for the dismissible kind of notice, not for a failure.
    dismissNotice: transcoding ? dismissNotice : undefined,
    onError,
    onProgress,
    onEnded,
    onLoadedMetadata,
    // Withdrawn the moment anything else engages: an offer to fix a
    // problem that is already being fixed is noise.
    offered: offered && mode === "direct",
    acceptOffer,
    dismissOffer,
  };
}
