import { RefObject, useCallback, useEffect, useState } from "react";

// Load slots keep a list of pictures from starving the player above it.
//
// A cold chapter picture is an ffmpeg render, and it holds one of the six
// connections a browser opens to an HTTP/1.1 server until it is done. With
// loading="lazy" alone, opening the Chapters tab asked for a dozen at once:
// every connection was waiting on a render, and clicking a chapter took
// several seconds instead of a fraction of one, because the video's own
// request had to queue behind them. A low fetchpriority does not help; the
// connections are already taken.
//
// So at most MAX_LOADING load at a time, across the page, and only for rows
// that are on screen. A row that scrolls away before its picture arrived
// gives its slot up, so the rows being looked at never wait for it.
const MAX_LOADING = 2;

let loading = 0;
const queue: (() => void)[] = [];

// takeSlot calls grant once a slot is free, which may be at once, and returns
// the function that gives the slot back (or leaves the queue).
function takeSlot(grant: () => void): () => void {
  let state: "queued" | "held" | "done" = "queued";
  const start = () => {
    state = "held";
    loading++;
    grant();
  };
  if (loading < MAX_LOADING) start();
  else queue.push(start);
  return () => {
    if (state === "queued") queue.splice(queue.indexOf(start), 1);
    if (state === "held") {
      loading--;
      queue.shift()?.();
    }
    state = "done";
  };
}

// useLoadSlot says whether the picture `src` in `box` may be requested now.
// Call `settled` when it has loaded or failed for good: that frees the slot,
// and a loaded picture stays allowed from then on.
export function useLoadSlot(
  box: RefObject<Element>,
  src: string,
): { allowed: boolean; settled: () => void } {
  const [visible, setVisible] = useState(false);
  const [granted, setGranted] = useState(false);
  const [done, setDone] = useState<string>();
  const isDone = done === src;

  useEffect(() => {
    if (isDone || !box.current) return;
    const io = new IntersectionObserver((es) => setVisible(es[es.length - 1].isIntersecting));
    io.observe(box.current);
    return () => io.disconnect();
  }, [box, src, isDone]);

  useEffect(() => {
    if (!visible || isDone) return;
    const release = takeSlot(() => setGranted(true));
    return () => {
      release();
      setGranted(false);
    };
  }, [visible, src, isDone]);

  return { allowed: isDone || granted, settled: useCallback(() => setDone(src), [src]) };
}
