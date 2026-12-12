// The playback cursor behind a list-aware media view.
//
// A queue is a *cursor*, not a list. Nothing materializes the ordering —
// not here, not on the server. The whole session is (source params, seed,
// index), which is what the URL carries, so item i is one page fetch away
// and a reload resumes exactly where it was. A window of items around the
// cursor is held so next/prev are instant.
//
// There is deliberately no "up next" list: knowing what is coming is the
// one thing that ruins random playback. Position ("3 of 47") is all the
// UI shows. Prev is fine — that is history, not prophecy.
import { useCallback, useEffect, useRef, useState } from "react";
import { api, MediaFile, SearchParams } from "./api";
import { PlaySession } from "./routes";

// How many items to hold around the cursor. Big enough that next/prev
// almost never waits on the network, small enough to be nothing.
const WINDOW = 20;

export interface Queue {
  total: number;
  loading: boolean;
  error: string;
  // at is the synchronous lookup, for when the loaded window already
  // covers `index`. Stepping can then render the new file immediately
  // rather than leaving the previous one on screen — title, metadata and
  // all — until a fetch by id lands.
  at: (index: number) => MediaFile | undefined;
  // replace swaps in a newer record of a file the window holds, so stepping
  // back to it does not draw what it was before a write.
  replace: (file: MediaFile) => void;
  // resolve returns the file at `index`, or undefined past either end.
  resolve: (index: number) => Promise<MediaFile | undefined>;
  // step walks from `from` in `dir` (+1/-1) to the next item `playable`
  // accepts, and reports where it landed.
  step: (
    from: number,
    dir: number,
    playable: (f: MediaFile) => boolean
  ) => Promise<{ index: number; file: MediaFile } | undefined>;
}

export function useQueue(session: PlaySession | undefined): Queue {
  const params = session?.params;
  const collection = session?.collection;
  const index = session?.index ?? 0;

  const [items, setItems] = useState<MediaFile[]>([]);
  const [base, setBase] = useState(0); // index of items[0] in the queue
  const [total, setTotal] = useState(0);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(!!session);

  // A collection comes back whole in one request, so it has no pages;
  // pinning its page number keeps advancing the cursor from re-fetching
  // the same payload.
  const page = collection ? 0 : Math.floor(index / WINDOW);
  const sourceKey = !session
    ? ""
    : collection
      ? `c:${collection}:${params?.seed ?? ""}:${params?.kind ?? ""}`
      : JSON.stringify(params);

  // Latest window and source for resolve()/step(), which are called from
  // event handlers and timers long after the render that created them.
  // Keeping them in a ref is what lets both keep a stable identity, so an
  // effect can depend on them without re-running every render.
  const live = useRef({ items, base, total, params, collection });
  live.current = { items, base, total, params, collection };

  useEffect(() => {
    if (!session) {
      setItems([]);
      setBase(0);
      setTotal(0);
      setError("");
      setLoading(false);
      return;
    }
    let alive = true;
    setLoading(true);
    const done = (list: MediaFile[], offset: number, count: number) => {
      if (!alive) return;
      setItems(list);
      setBase(offset);
      setTotal(count);
      setError("");
      setLoading(false);
    };
    const fail = (e: Error) => {
      if (!alive) return;
      setError(String(e.message ?? e));
      setLoading(false);
    };

    if (collection) {
      api
        .collectionItems(collection, params?.seed)
        .then((r) => {
          // The endpoint returns every member of every kind; a queue is
          // kind-scoped. Filtering a total order leaves it in order, so
          // the shuffle survives the narrowing.
          const list = params?.kind
            ? r.results.filter((f) => f.type === params.kind)
            : r.results;
          done(list, 0, list.length);
        })
        .catch(fail);
    } else {
      const offset = page * WINDOW;
      api
        .search({ ...params, limit: String(WINDOW), offset: String(offset) })
        .then((r) => done(r.results, offset, r.total))
        .catch(fail);
    }
    return () => {
      alive = false;
    };
    // sourceKey covers params; page is the only other input.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sourceKey, page]);

  const at = useCallback(
    (i: number) => live.current.items[i - live.current.base],
    []
  );

  const replace = useCallback((file: MediaFile) => {
    setItems((prev) => prev.map((f) => (f.id === file.id ? file : f)));
  }, []);

  const resolve = useCallback(async (i: number): Promise<MediaFile | undefined> => {
    const { items, base, total, params, collection } = live.current;
    if (i < 0 || i >= total) return undefined;
    const hit = items[i - base];
    if (hit) return hit;
    // A collection is fetched whole, so a miss inside its bounds means
    // the fetch has not landed yet rather than that the window moved.
    if (collection) return undefined;
    // Stepping across the window edge needs the neighbour's id *before*
    // the URL can be rewritten, and the window covering it has not been
    // fetched yet. One row is cheaper than stalling on a whole page; the
    // effect pulls the surrounding window once the index lands.
    const r = await api.search({ ...params, limit: "1", offset: String(i) });
    return r.results[0];
  }, []);

  const step = useCallback(
    async (from: number, dir: number, playable: (f: MediaFile) => boolean) => {
      // A queue can span an unmounted library, whose bytes cannot be
      // fetched at all, so those items are skipped. The bound matters:
      // walking a whole disconnected library one request at a time is
      // worse than stopping and letting the view say so.
      for (let n = 1; n <= WINDOW; n++) {
        const i = from + dir * n;
        const file = await resolve(i);
        if (!file) return undefined;
        if (playable(file)) return { index: i, file };
      }
      return undefined;
    },
    [resolve]
  );

  return { total, loading, error, at, replace, resolve, step };
}

// firstItem resolves the opening item of a session: the first one that is
// actually playable, so a queue never opens on a file whose library is
// disconnected.
//
// It is a plain function rather than part of the hook because both its
// callers are asking about an ordering that is *not* the one currently
// loaded — the #/play entry URL has no cursor yet, and the shuffle toggle
// has just re-rolled the seed.
export async function firstItem(
  session: PlaySession,
  playable: (f: MediaFile) => boolean
): Promise<{ index: number; file: MediaFile } | undefined> {
  const { params, collection } = session;
  let list: MediaFile[];
  if (collection) {
    const r = await api.collectionItems(collection, params.seed);
    list = params.kind ? r.results.filter((f) => f.type === params.kind) : r.results;
  } else {
    const r = await api.search({ ...params, limit: String(WINDOW), offset: "0" });
    list = r.results;
  }
  // Bounded on purpose, like step(): if the first WINDOW items are all
  // offline, say so rather than paging through the whole library.
  const i = list.findIndex(playable);
  return i < 0 ? undefined : { index: i, file: list[i] };
}

// playSourceLabel names what a session is playing, for the back link.
export function playSourceLabel(params: SearchParams, collection?: string): string {
  if (collection) return "Back to collection";
  return params.library ? "Back to results" : "Back";
}
