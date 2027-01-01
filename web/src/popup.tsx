import { useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { api, mediaVersion } from "./api";
import type { MediaFile, SearchParams } from "./api";
import { boostDB, useBoost } from "./leveling";
import { useQueue } from "./queue";
import type { PlaySession } from "./routes";

// The pop-up audio player: one <audio> element that outlives every route.
//
// THE PROBLEM THIS SOLVES, and why it is not simply "render the player
// higher up":
//
// `AudioPlayer` mounts inside the detail route, so navigating anywhere
// destroyed it and the audio with it — listening and browsing were
// mutually exclusive, which is the whole complaint. Fixing that means one
// element that is never unmounted, and there are three obvious ways to do
// it and two of them do not work:
//
//   - Remounting the element wherever it is needed restarts the download
//     and audibly gaps, even from cache.
//   - Handing `currentTime` between two elements gaps for the same reason
//     and adds a seek.
//   - A React portal whose *container* changes remounts its child, so
//     `createPortal(audio, whicheverSlotIsMounted)` is the first option
//     wearing a hat.
//
// What works is a portal to a **moving host**: the container is one
// detached <div> created once and never replaced, so React never unmounts
// the <audio> inside it, and the host itself is moved through the DOM with
// plain `appendChild`. Re-parenting a node does not interrupt media
// playback — that is the property the whole design rests on.
//
// ⚠️ **It holds only while the element stays in the document.** Firefox
// pauses one that is out of it for a moment, and the page's slot goes a
// render before the bar's arrives. So a slot that unmounts parks the host in
// a hidden corner of the page (`parkingLot`) rather than taking it along.

// The session behind the pop-up: what is playing, and the queue it came
// from. A **copy** of that queue, so browsing on afterwards cannot move
// what is playing — free, because a queue here is a cursor (source params,
// seed, index) and never a materialized list.
export interface AudioSession {
  file: MediaFile;
  // The queue this track came from, if it came from one at all. Absent
  // for a bare `#/file/{id}` link — which then has no prev/next, exactly
  // as the detail page has always behaved without a session.
  source?: Source;
  // Whether the user has actually started it. An element sitting loaded on
  // a detail page is not "playing something", and must not raise a pop-up
  // bar or claim the transport away from a real session.
  started: boolean;
}

export interface AudioControl {
  session: AudioSession | undefined;
  // The element itself, to be rendered exactly once by App.
  portal: React.ReactNode;
  // Where the shared element currently wants to live.
  Slot: () => React.ReactElement;
  // True once something is genuinely playing and the detail page is not
  // the thing showing it — i.e. the bar should be up.
  showBar: boolean;
  // Claimed by the detail page while it is the one displaying this file.
  // ⚠️ **Exactly one slot may be mounted at a time.** Both the page and the
  // bar host the element by appending it, so with both mounted whichever
  // ran its layout effect last silently won — which left the element in
  // the bar while its own detail page sat empty beside it.
  setPageHosts: (hosting: boolean) => void;
  // Take the element for `file` without starting it. Used when a detail
  // page opens and nothing is playing, so the page behaves exactly as it
  // always has: native controls, ready to press.
  preview: (file: MediaFile, source?: Source) => void;
  // Start `file`, replacing whatever session was in flight. The explicit
  // act — the only thing that takes the transport over.
  play: (file: MediaFile, source?: Source) => void;
  stop: () => void;
  step: (dir: number) => Promise<void>;
  // Relative seek on the shared element, for the detail page's ±20s
  // buttons — they no longer own an element of their own to poke.
  seekBy: (delta: number) => void;
  total: number;
  atStart: boolean;
  atEnd: boolean;
}

export interface Source {
  params: SearchParams;
  collection?: string;
  index: number;
}

export function useAudioSession(
  isPlayable: (f: MediaFile) => boolean,
  autoAdvance: boolean,
  // Whether a collection has Volume Leveling on.
  levels: (collection: string) => boolean
): AudioControl {
  const [session, setSession] = useState<AudioSession | undefined>();
  // Whether a detail page is currently displaying the playing file. The bar
  // stands down when it is — see `setPageHosts`.
  const [pageHosts, setPageHosts] = useState(false);

  // Created once, never replaced. This is the portal's container, and its
  // stability is what keeps React from ever unmounting the <audio>.
  const hostRef = useRef<HTMLDivElement | null>(null);
  if (!hostRef.current && typeof document !== "undefined") {
    hostRef.current = document.createElement("div");
    hostRef.current.className = "audio-host";
  }
  const host = hostRef.current;

  const elRef = useRef<HTMLAudioElement>(null);

  // The queue behind the pop-up. Its own, not the browse view's — the two
  // are separate on purpose, so a detail page's arrows browse while these
  // controls skip tracks.
  // ⚠️ Only when there is a real source. A session with no queue behind it
  // must not build one: `useQueue({params: {}})` is a search for the whole
  // server, which would cost a request per audio page opened and report a
  // "1 of 14000" position for a queue that does not exist.
  const play: PlaySession | undefined = useMemo(() => {
    const src = session?.source;
    return src
      ? { params: src.params, collection: src.collection, index: src.index }
      : undefined;
  }, [session?.source]);
  const queue = useQueue(play);

  const stop = useCallback(() => {
    const el = elRef.current;
    if (el) el.pause();
    setSession(undefined);
  }, []);

  const preview = useCallback((file: MediaFile, source?: Source) => {
    setSession((prev) => {
      // ⚠️ Never over something that is already playing. Arriving on a
      // screen must not take the transport — that is the user's call, and
      // they make it by pressing play.
      if (prev?.started) return prev;
      if (prev && prev.file.id === file.id) return prev;
      return { file, source, started: false };
    });
  }, []);

  const start = useCallback((file: MediaFile, source?: Source) => {
    setSession({ file, source, started: true });
  }, []);

  const step = useCallback(
    async (dir: number) => {
      const src = session?.source;
      if (!session || !src) return;
      const landed = await queue.step(src.index, dir, isPlayable);
      if (!landed) return;
      // Deliberately does not navigate: skipping a track must not yank the
      // page the user is reading out from under them.
      setSession({
        file: landed.file,
        source: { ...src, index: landed.index },
        started: true,
      });
    },
    [session, queue, isPlayable]
  );

  const onEnded = useCallback(() => {
    if (autoAdvance) void step(1);
  }, [autoAdvance, step]);

  // Fixed per track, so a newer record of the same one does not restart it.
  const src = useMemo(
    () => (session ? api.streamURL(session.file.id, mediaVersion(session.file)) : ""),
    [session?.file.id]
  );

  // Only for a song playing from a collection. The numbers are the ones the
  // song started with: new ones wait for its next start, so its level never
  // jumps by itself, while the setting takes effect at once.
  const from = session?.source?.collection;
  const applyBoost = useBoost(
    elRef,
    session && from && levels(from) ? boostDB(session.file.loudness) : 0,
    session?.file.id
  );

  const portal =
    host && session
      ? createPortal(
          <audio
            ref={elRef}
            key="tc-audio"
            src={src}
            controls
            autoPlay={session.started}
            preload="metadata"
            onPlay={() => {
              applyBoost();
              setSession((prev) => (prev && !prev.started ? { ...prev, started: true } : prev));
            }}
            onEnded={onEnded}
            style={{ width: "100%" }}
          />,
          host
        )
      : null;

  const seekBy = useCallback((delta: number) => {
    const el = elRef.current;
    if (el) el.currentTime = Math.max(0, el.currentTime + delta);
  }, []);

  const Slot = useCallback(() => <AudioSlot host={host} />, [host]);

  return {
    session,
    portal,
    Slot,
    showBar: !!session?.started && !pageHosts,
    setPageHosts,
    preview,
    play: start,
    stop,
    step,
    seekBy,
    total: session?.source ? queue.total : 0,
    atStart: !session?.source || session.source.index === 0,
    atEnd:
      !session?.source ||
      (queue.total > 0 && session.source.index >= queue.total - 1),
  };
}

let parking: HTMLDivElement | undefined;
function parkingLot(): HTMLDivElement {
  if (!parking) {
    parking = document.createElement("div");
    parking.hidden = true;
    document.body.appendChild(parking);
  }
  return parking;
}

// Where the shared element currently lives. Rendering this moves the host
// node here; whichever slot rendered it last wins, and only one is ever
// mounted at a time.
function AudioSlot({ host }: { host: HTMLDivElement | null }) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    if (host && ref.current && host.parentNode !== ref.current) {
      // `appendChild` MOVES the node. That is the point — it keeps playing
      // across the move, where removing and re-adding it would not.
      ref.current.appendChild(host);
    }
  });
  // Runs before React removes this slot's DOM, so the host never leaves the
  // document. A slot mounting in the same commit claims it straight after.
  useLayoutEffect(() => {
    const slot = ref.current; // React clears the ref before the cleanup runs
    return () => {
      if (host && host.parentNode === slot) parkingLot().appendChild(host);
    };
  }, [host]);
  return <div className="audio-slot" ref={ref} />;
}

// The bar itself: present while something is playing, absent otherwise.
//
// Deliberately a small pop-up rather than a full-width persistent dock —
// a permanent bar spends layout on something you are not always doing.
export function PopupPlayer({
  audio,
  onOpen,
}: {
  audio: AudioControl;
  onOpen: (file: MediaFile) => void;
}) {
  const s = audio.session;
  if (!s || !audio.showBar) return null;
  const subtitle = [s.file.artist, s.file.album].filter(Boolean).join(" · ");
  return (
    <div className="popup-player">
      <button
        className="popup-title"
        onClick={() => onOpen(s.file)}
        title="Open this file"
      >
        <span className="popup-name">{s.file.title || s.file.path.split("/").pop()}</span>
        {subtitle && <span className="popup-sub">{subtitle}</span>}
      </button>
      {audio.total > 0 && s.source && (
        <span className="popup-pos muted">
          {s.source.index + 1} of {audio.total}
        </span>
      )}
      <button
        className="popup-nav"
        disabled={audio.atStart}
        onClick={() => void audio.step(-1)}
        aria-label="Previous track"
        title="Previous track"
      >
        ‹
      </button>
      {/* The element itself, moved here whenever the detail page is not
          the one showing it. Its native controls are the transport. */}
      <audio.Slot />
      <button
        className="popup-nav"
        disabled={audio.atEnd}
        onClick={() => void audio.step(1)}
        aria-label="Next track"
        title="Next track"
      >
        ›
      </button>
      <button
        className="popup-close"
        onClick={audio.stop}
        aria-label="Stop playback"
        title="Stop playback"
      >
        ✕
      </button>
    </div>
  );
}
