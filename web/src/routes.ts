// Hash-route parameter plumbing. Both the browse view and a playback
// session encode a search into the URL, so the key allow-list and the
// encode/decode pair live here rather than in whichever component needed
// them first — two copies of the allow-list would drift, and the
// allow-list is what keeps junk in a hand-edited URL from reaching the
// API.
import { SearchParams } from "./api";

// A browse view is "active" once a scope is chosen or any search/filter is
// set. Scope is `library`: unset means every library the caller can read,
// which the server has always supported and the UI now reaches through the
// "All libraries" row in the sidebar. A cross-library view has no library
// to inherit columns from and falls back to GLOBAL_COLUMNS.
//
// This list is also the definition of a saved search — the server's
// savedQueryKeys is its counterpart — so anything missing here is a filter
// that cannot be linked, shared, or saved.
export const QUERY_KEYS: (keyof SearchParams)[] = [
  "q", "library", "libraries", "path_prefix", "path", "genre", "album",
  "album_artist", "artist", "comment", "keyword", "min_rating", "missing",
  "bbox", "kind", "date_from", "date_to", "min_duration", "max_duration",
  "has_chapters", "has_subtitles", "codec",
];

export const hasActiveQuery = (p: SearchParams) => QUERY_KEYS.some((k) => p[k]);

// URL_KEYS are the params carried in the browse URL. limit/offset are
// deliberately excluded: paging is transient ("Load more" resets on any
// new query), so a pasted link should open page one.
export const URL_KEYS: (keyof SearchParams)[] = [...QUERY_KEYS, "sort", "order"];

// SAVED_KEYS are what a saved search stores: the same allow-list the URL
// carries, which is what makes "a saved search is a bookmark" literal
// rather than a metaphor — anything linkable is savable and vice versa.
// The server's savedQueryKeys is the counterpart, and rejects anything
// else, so the two lists must not drift.
export const SAVED_KEYS: (keyof SearchParams)[] = URL_KEYS;

// paramsToSavedQuery renders the criteria a saved search stores: a JSON
// object of wire params, in the same names and string values the URL and
// /api/search use. Empty values are dropped so the stored form stays the
// minimal description of the search.
export function paramsToSavedQuery(p: SearchParams): string {
  const out: Record<string, string> = {};
  for (const k of SAVED_KEYS) {
    const v = p[k];
    if (v) out[k] = v;
  }
  return JSON.stringify(out);
}

// savedQueryToParams parses stored criteria back into browse params, so
// opening a saved search hydrates the same filter bar a manual search
// uses. Unknown keys are dropped rather than trusted: this is the same
// allow-list defence paramsFromHash applies to a hand-edited URL, and a
// stored query is no more trustworthy than a pasted one.
export function savedQueryToParams(raw: string): SearchParams {
  if (!raw) return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return {};
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
  const src = parsed as Record<string, unknown>;
  const p: SearchParams = {};
  for (const k of SAVED_KEYS) {
    const v = src[k];
    if (typeof v === "string" && v) p[k] = v;
  }
  return p;
}

// PLAY_KEYS additionally carry the shuffle seed: a play session's whole
// state is (source params, seed, index), and the seed is what makes the
// order reproducible, so a pasted or reloaded play URL resumes the same
// sequence rather than re-rolling it.
export const PLAY_KEYS: (keyof SearchParams)[] = [...URL_KEYS, "seed"];

// INDEX_KEY carries the cursor. Its *presence* is what distinguishes a
// file URL that is part of a session from a bare one, so it is written
// even when it is 0 — see fileHash.
const INDEX_KEY = "i";

function encode(p: SearchParams, keys: (keyof SearchParams)[]): URLSearchParams {
  const qs = new URLSearchParams();
  for (const k of keys) {
    const v = p[k];
    if (v) qs.set(k, v);
  }
  return qs;
}

function decode(hash: string, keys: (keyof SearchParams)[]): SearchParams {
  const i = hash.indexOf("?");
  if (i < 0) return {};
  const qs = new URLSearchParams(hash.slice(i + 1));
  const p: SearchParams = {};
  for (const k of keys) {
    const v = qs.get(k);
    if (v) p[k] = v;
  }
  return p;
}

// paramsToHash renders the browse route, filters and all, so a search is
// linkable and survives a reload.
export function paramsToHash(p: SearchParams): string {
  const s = encode(p, URL_KEYS).toString();
  return s ? `#/?${s}` : "#/";
}

export function paramsFromHash(hash: string): SearchParams {
  return decode(hash, URL_KEYS);
}

// isBrowseRoute matches "#/" and "#/?<filters>" — the only route whose
// URL encodes params. Every other route owns its own path.
export const isBrowseRoute = (h: string) => h === "" || h === "#/" || h.startsWith("#/?");

export const sameParams = (a: SearchParams, b: SearchParams) =>
  URL_KEYS.every((k) => (a[k] ?? "") === (b[k] ?? ""));

// ---- playback sessions ----

// PlaySession is a whole playback session: the source that defines the
// queue, and where in it we are. Nothing else — no materialized list of
// ids, in the URL or anywhere else. The order is a pure function of
// (source, seed), so this is enough to resume, reload, or share it.
export interface PlaySession {
  // The search whose result set is the queue. Also carries `kind` (a
  // queue is always kind-scoped) and, when shuffled, sort=random + seed.
  params: SearchParams;
  // ...or the collection that is, instead of a search.
  collection?: string;
  index: number;
}

// FileRoute is every route that addresses one file. A session is
// optional: the media view is list-aware when it has one (prev/next, the
// shuffle and auto-advance toggles, "3 of 47") and is a plain detail page
// when it does not, which is what a bare #/file/{id} link still gets.
//
// The id names the file to display and the index names the cursor. Both
// are present because every step resolves the neighbour's id *before*
// rewriting the hash, so the two cannot drift; if a hand-edited URL makes
// them disagree, the id wins and the position is simply wrong until the
// next step.
export interface FileRoute {
  id: string;
  // Scopes the route to a collection (a path segment, not a param) so its
  // back link and chapter editor keep the collection context.
  collection?: string;
  session?: PlaySession;
  // The chapter editor for this file, rather than the file itself. It
  // carries the session too, so returning from it keeps your place.
  chapters?: boolean;
  // The thumbnail picker for this file — chapters' sibling, mutually
  // exclusive with it. Same reason to carry the session: opening the
  // picker mid-queue shouldn't cost you your place.
  thumbnail?: boolean;
  // The video cutter for this file — chapters' and thumbnail's third
  // sibling, mutually exclusive with both. Same reason to carry the
  // session: opening the cutter mid-queue shouldn't cost you your place.
  cut?: boolean;
  // The subtitle editor for this file — chapters'/thumbnail's/cut's
  // fourth sibling, mutually exclusive with all three. Same reason to
  // carry the session: opening it mid-queue shouldn't cost you your
  // place (enhance-subtitles item, stage 4).
  subtitles?: boolean;
}

// One pattern for all file routes — plain or collection-scoped, file or
// chapter editor or thumbnail picker or cutter or subtitle editor — so the
// shapes cannot drift apart. Group 1 is the optional collection id, 2 the
// file id, 3 the optional "/chapters", "/thumbnail", "/cut" or
// "/subtitles", 4 the optional query string.
const FILE_ROUTE_RE =
  /^#\/(?:collections\/([0-9a-f]{24})\/)?file\/([0-9a-fA-F]+)(\/chapters|\/thumbnail|\/cut|\/subtitles)?(?:\?(.*))?$/;

export function parseFileRoute(hash: string): FileRoute | undefined {
  const m = hash.match(FILE_ROUTE_RE);
  if (!m) return undefined;
  const [, collection, id, sub, query] = m;
  const qs = new URLSearchParams(query ?? "");
  const raw = qs.get(INDEX_KEY);
  const n = Number(raw);
  return {
    id,
    collection,
    chapters: sub === "/chapters",
    thumbnail: sub === "/thumbnail",
    cut: sub === "/cut",
    subtitles: sub === "/subtitles",
    // No `i` at all means no session — a bare link is a detail page, not
    // a one-item queue. A hand-edited index that isn't a non-negative
    // integer starts the session over rather than emptying the player.
    session:
      raw === null
        ? undefined
        : {
            params: decode(hash, PLAY_KEYS),
            collection,
            index: Number.isInteger(n) && n > 0 ? n : 0,
          },
  };
}

// fileHash renders a file route. The index is written even when it is 0,
// because its presence is what marks the URL as part of a session.
export function fileHash({
  id,
  collection,
  session,
  chapters,
  thumbnail,
  cut,
  subtitles,
}: FileRoute): string {
  const base = collection
    ? `#/collections/${collection}/file/${id}`
    : `#/file/${id}`;
  const path = chapters
    ? `${base}/chapters`
    : thumbnail
      ? `${base}/thumbnail`
      : cut
        ? `${base}/cut`
        : subtitles
          ? `${base}/subtitles`
          : base;
  if (!session) return path;
  const qs = encode(session.params, PLAY_KEYS);
  qs.set(INDEX_KEY, String(session.index));
  return `${path}?${qs}`;
}

// ---- the #/play entry point ----

// #/play is no longer a surface — it is the URL a "play this view" menu
// entry can build *before* anything has been fetched, since it cannot
// name a file id it has not looked up yet. The app resolves item 0 and
// replaces it with the canonical #/file/{id}?… URL.
export const isPlayRoute = (h: string) => h === "#/play" || h.startsWith("#/play?");

export function parsePlayRoute(hash: string): PlaySession {
  const i = hash.indexOf("?");
  const qs = new URLSearchParams(i < 0 ? "" : hash.slice(i + 1));
  const raw = Number(qs.get(INDEX_KEY));
  return {
    params: decode(hash, PLAY_KEYS),
    collection: qs.get("collection") ?? undefined,
    index: Number.isInteger(raw) && raw > 0 ? raw : 0,
  };
}

// newSeed picks the ordering seed client-side rather than letting the
// server pick one: the seed has to be in the URL from the first request,
// or a reload would silently reshuffle the queue underneath the listener.
export function newSeed(): string {
  // 48 bits — well inside JS's exact-integer range and the server's
  // int64 parse, and short enough to leave a pasted play URL readable.
  return String(Math.floor(Math.random() * 2 ** 48));
}

// startPlayHash builds the opening URL of a session over `source`,
// scoped to one media kind. Interleaving kinds is deliberately not
// possible: there is no mixed queue.
export function startPlayHash(
  source: { params?: SearchParams; collection?: string },
  kind: string,
  random: boolean
): string {
  const params = shuffleParams({ ...(source.params ?? {}), kind }, random);
  const qs = encode(params, PLAY_KEYS);
  if (source.collection) qs.set("collection", source.collection);
  return `#/play?${qs}`;
}

// shuffleParams switches a source between the seeded random order and the
// default one.
//
// Turning shuffle *off* returns to the server's default ordering rather
// than whatever sort the view had before: `sort` is the very key the
// shuffle overwrote, and nothing records its previous value. Since the
// toggle restarts the sequence anyway, remembering it would buy a new URL
// key for very little.
function shuffleParams(params: SearchParams, random: boolean): SearchParams {
  const next = { ...params };
  next.sort = random ? "random" : undefined;
  next.seed = random ? newSeed() : undefined;
  // "desc" is meaningless against a hash order, and the server ignores it
  // for sort=random; drop it so the URL doesn't imply otherwise.
  next.order = undefined;
  return next;
}

// reshuffle re-rolls a live session's ordering, restarting at the first
// item. It deliberately does not try to keep the current file on screen:
// that would need the server to report where a given file lands in the
// new order, and the toggle is a "give me a different sequence" action.
export function reshuffle(session: PlaySession, random: boolean): PlaySession {
  return { ...session, params: shuffleParams(session.params, random), index: 0 };
}

// ---- the duplicate finder ----

// DupMode is which duplicate finder: Identical (exact copies, from the
// index's content signatures, always current) or Similar (resized,
// re-encoded or converted copies, from the last saved scan).
export type DupMode = "identical" | "similar";
// DupNoun is the kind as the URL and the page name it; the API keys on
// the file's own kind (DUP_KIND).
export type DupNoun = "images" | "videos" | "audio";
export const DUP_KIND = { images: "photo", videos: "video", audio: "audio" } as const;

export const dupHash = (mode: DupMode, noun: DupNoun) => `#/tools/duplicates/${mode}/${noun}`;

const DUP_ROUTE_RE = /^#\/tools\/duplicates\/(identical|similar)\/(images|videos|audio)$/;
// The routes before the Identical/Similar split (#/tools/images …), and a
// bare #/tools/duplicates[/mode] — each lands on a real page rather than
// on the browse view.
const DUP_OLD_RE = /^#\/tools\/(images|videos|audio)$/;
const DUP_BARE_RE = /^#\/tools\/duplicates(?:\/(identical|similar))?\/?$/;

export function parseDupRoute(hash: string): { mode: DupMode; noun: DupNoun } | undefined {
  const m = hash.match(DUP_ROUTE_RE);
  return m ? { mode: m[1] as DupMode, noun: m[2] as DupNoun } : undefined;
}

// dupRedirect is where an old or partial tools route now lives, or
// undefined when the hash is not one. Old links are bookmarks of the exact
// finder, so they go to Identical.
export function dupRedirect(hash: string): string | undefined {
  const old = hash.match(DUP_OLD_RE);
  if (old) return dupHash("identical", old[1] as DupNoun);
  const bare = hash.match(DUP_BARE_RE);
  if (bare) return dupHash((bare[1] as DupMode | undefined) ?? "identical", "images");
  return undefined;
}
