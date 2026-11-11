import { useRef } from "react";

// useVideoRecovery guards against a browser behavior where a <video> that
// sits paused and idle for a few minutes has its decode buffer silently
// evicted to reclaim memory: seeks stop visibly updating the frame, and
// the next play() fully reinitializes the resource, resetting the
// playhead to 0. There's no error event for this - we detect the
// reinit (a second `loadstart` after the first) and restore the last
// known/target position once metadata reloads.
//
// `managed` says the element's buffer belongs to someone else — hls.js,
// under the transcode fallback. Two of this hook's behaviours are wrong
// there: `load()` would tear down the MediaSource hls.js installed, and a
// readyState of 0 after a seek is *expected* while the server produces the
// segment, which on the re-encode path takes seconds rather than
// milliseconds. hls.js does its own buffer recovery, so the reinit guard
// is simply switched off rather than reimplemented.
export function useVideoRecovery(managed = false) {
  const lastTime = useRef(0);
  const loadCount = useRef(0);
  const seekGen = useRef(0);
  // Read inside the timeout, which outlives the render that scheduled it.
  const managedRef = useRef(managed);
  managedRef.current = managed;

  return {
    // Call from onTimeUpdate to keep the recovery target current during
    // normal playback.
    noteTime(t: number) {
      lastTime.current = t;
    },
    // Wire to onLoadStart.
    onLoadStart() {
      loadCount.current++;
    },
    // Wire to onLoadedMetadata (pass e.currentTarget). Restores position
    // after a silent reinit; a no-op on the element's first load.
    recoverOnLoadedMetadata(v: HTMLVideoElement) {
      if (loadCount.current > 1 && lastTime.current > 1) {
        v.currentTime = lastTime.current;
      }
    },
    // Best current estimate of the playhead for computing a relative skip:
    // the last position we asked for, not the live currentTime, which may
    // not have caught up yet mid-seek - reading currentTime directly here
    // makes rapid clicks compound off a stale base and race each other.
    position(_v: HTMLVideoElement) {
      return lastTime.current;
    },
    // Seek helper for skip/seekTo/seekChapter/seekFromBar.
    seek(v: HTMLVideoElement, target: number) {
      const t = Math.max(0, target);
      lastTime.current = t;
      v.currentTime = t;
      // readyState dips to HAVE_NOTHING briefly during any ordinary seek
      // to an unbuffered position - that alone isn't evidence of the
      // eviction bug. Only force a reinit if it's still stuck after a
      // real grace period. The generation guard means a fast burst of
      // clicks only ever runs this check for the last one, so it can't
      // pile up concurrent load() calls mid-burst.
      const gen = ++seekGen.current;
      if (managedRef.current) return;
      setTimeout(() => {
        if (gen !== seekGen.current) return;
        if (v.readyState === 0) v.load();
      }, 1500);
    },
  };
}
