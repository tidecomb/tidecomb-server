import { useCallback, useEffect, useLayoutEffect, useRef } from "react";
import type { MediaFile } from "./api";

// Volume Leveling (TC-0266): how much to raise a song that is much quieter
// than the rest of its collection. One fixed boost for the whole song, and
// only ever up. Every client uses the same rule and numbers.
const MINIMUM_LUFS = -11;
const PEAK_CEILING_DBTP = -1;
const MAXIMUM_BOOST_DB = 12;

// boostDB is 0 for a song to play as it is: one with no numbers, one loud
// enough, or one whose peak leaves no room.
export function boostDB(l: MediaFile["loudness"]): number {
  if (l?.status !== "measured" || l.integrated_lufs == null || l.true_peak_dbtp == null) return 0;
  const wanted = Math.min(MINIMUM_LUFS - l.integrated_lufs, PEAK_CEILING_DBTP - l.true_peak_dbtp);
  return Number.isFinite(wanted) ? Math.min(Math.max(wanted, 0), MAXIMUM_BOOST_DB) : 0;
}

// ⚠️ Not on an iPhone or iPad. Audio routed through Web Audio can stop when
// the screen locks there, and leveling is on by default. An iPad reports
// itself as a Mac, hence the touch check.
const canBoost =
  typeof AudioContext !== "undefined" &&
  !/iPhone|iPad|iPod/.test(navigator.userAgent) &&
  !(/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);

interface Graph {
  ctx: AudioContext;
  el: HTMLMediaElement;
  gain?: GainNode; // set once the element is routed through ctx
}

// useBoost plays the element `db` louder. An element's own volume stops at
// 1.0, so the boost is a GainNode after it.
//
// ⚠️ Routing an element through Web Audio cannot be undone, and a context
// that is not running makes it silent. So nothing is created until a song is
// to be raised and has been started, and the element is only routed once the
// context runs. A page that never raises a song plays exactly as before.
//
// Returns the function to call when the element starts playing.
export function useBoost(
  ref: React.RefObject<HTMLMediaElement | null>,
  db: number,
  song: string | undefined
): () => void {
  const graph = useRef<Graph | undefined>(undefined);
  const wanted = useRef(1);
  wanted.current = 10 ** (db / 20);

  const apply = useCallback(() => {
    const el = ref.current;
    let g = graph.current;
    if (g && g.el !== el) {
      // Playback was stopped and the element is gone.
      void g.ctx.close();
      g = graph.current = undefined;
    }
    if (g?.gain) g.gain.gain.value = wanted.current;
    if (!el || el.paused || !canBoost) return;
    if (!g) {
      if (wanted.current === 1) return;
      const made: Graph = { ctx: new AudioContext(), el };
      g = graph.current = made;
      const route = () => {
        if (made.gain || made.ctx.state !== "running" || graph.current !== made) return;
        made.gain = made.ctx.createGain();
        made.gain.gain.value = wanted.current;
        made.ctx.createMediaElementSource(el).connect(made.gain).connect(made.ctx.destination);
      };
      made.ctx.onstatechange = route;
      route();
    }
    // The browser may start it suspended, or suspend it later.
    if (g.ctx.state !== "running") void g.ctx.resume().catch(() => {});
  }, [ref]);

  // Before the new song's first sound, and at once when the setting changes.
  useLayoutEffect(apply, [apply, db, song]);
  useEffect(
    () => () => {
      void graph.current?.ctx.close();
      graph.current = undefined;
    },
    []
  );
  return apply;
}
