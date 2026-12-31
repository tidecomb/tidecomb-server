import { useCallback, useEffect, useRef, useState } from "react";
import type { SyntheticEvent } from "react";

// useBusyRetry keeps an <img> from treating a busy server as a broken image.
//
// The server answers a cold render it has no slot for with 503 and
// Retry-After (its render budget is shared and per-user). An <img> sees
// neither: every failure is just `error`. So on an error this asks once,
// with fetch(), what the failure was:
//
//   - 503 with Retry-After: wait it (capped, jittered) and reload;
//   - 200: the render finished meanwhile, so reload now;
//   - anything else (404 for audio with no artwork, an unmounted library):
//     permanent, and onGiveUp runs exactly as the old onError did.
//
// Probing instead of blindly retrying matters: a genuine failure is not
// cached server-side, so blind retries would re-run its ffmpeg each time.
// One probe per failure is the whole cost. After MAX_RETRIES reloads it
// gives up whatever the status.
//
// The reload adds `retry=<n>` to the URL. The server ignores it (like
// `v=`); it only makes the browser issue a new request, since setting an
// <img> back to the same src it failed on does nothing.
//
// An <img> with a srcset passes each candidate through the returned `retry`,
// so a reload changes all of them, and the probe asks for the candidate the
// browser had chosen: probing `src` instead would render a size nobody shows.

const MAX_RETRIES = 4;
const MAX_WAIT_MS = 10_000;
const DEFAULT_WAIT_S = 2;

export function withRetry(src: string, attempt: number): string {
  return `${src}${src.includes("?") ? "&" : "?"}retry=${attempt}`;
}

// probeBusy asks the server why an image at src failed to load: how long to
// wait before reloading it (ms, capped and jittered) when the server was
// busy (503 with Retry-After), 0 when it loads now, or null when the
// failure is permanent and waiting will not help. A network failure, or
// signal aborting the probe, is null too.
export async function probeBusy(src: string, signal?: AbortSignal): Promise<number | null> {
  let waitMs: number | null = null;
  try {
    const res = await fetch(src, { credentials: "same-origin", signal });
    const retryAfter = res.headers.get("Retry-After");
    if (res.status === 503 && retryAfter !== null) {
      // A 503 without Retry-After means "a tool is not installed" —
      // waiting will not fix it, so it falls through to giving up.
      const s = Number(retryAfter);
      waitMs = Math.min((s > 0 ? s : DEFAULT_WAIT_S) * 1000, MAX_WAIT_MS);
    } else if (res.ok) {
      waitMs = 0;
    }
    // Only the status was wanted; don't download the image twice.
    res.body?.cancel().catch(() => {});
  } catch {
    // Network failure or aborted: treat as permanent, as an <img> error always was.
  }
  return waitMs === null ? null : waitMs * (0.75 + Math.random() * 0.5);
}

// enabled=false makes onError plain onGiveUp: for images whose failures
// are mostly genuine (audio cover art, usually absent), where a probe would
// only double the cost of every miss.
export function useBusyRetry(
  src: string,
  onGiveUp: () => void,
  enabled = true,
): {
  src: string;
  retry: (url: string) => string;
  onError: (e?: SyntheticEvent<HTMLImageElement>) => void;
} {
  // Keyed by src so a new image starts from attempt 0 without an effect.
  const [state, setState] = useState({ for: src, attempt: 0 });
  const attempt = state.for === src ? state.attempt : 0;

  const live = useRef(src);
  live.current = src;
  const giveUp = useRef(onGiveUp);
  giveUp.current = onGiveUp;
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(timer.current), [src]);

  const onError = useCallback(async (e?: SyntheticEvent<HTMLImageElement>) => {
    const forSrc = src;
    // Read before the await: React clears currentTarget after the handler.
    const img = e?.currentTarget;
    const failed = (img?.srcset && img.currentSrc) || forSrc;
    if (!enabled || attempt >= MAX_RETRIES) {
      giveUp.current();
      return;
    }
    const waitMs = await probeBusy(failed);
    if (live.current !== forSrc) return; // moved on to another image
    if (waitMs === null) {
      giveUp.current();
      return;
    }
    timer.current = window.setTimeout(
      () => setState({ for: forSrc, attempt: attempt + 1 }),
      waitMs,
    );
  }, [src, attempt, enabled]);

  const retry = (url: string) => (attempt === 0 ? url : withRetry(url, attempt));
  return { src: retry(src), retry, onError };
}
