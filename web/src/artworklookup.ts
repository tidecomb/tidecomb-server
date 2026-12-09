// The "Artwork Lookup…" dialog's decisions, kept apart from React so they can
// be asserted without a browser (TC-0228 stage 6). Nothing here fetches or
// touches the DOM; browser storage is reached only through the Storage
// handed in, so a caller (or a test) chooses which one.
//
// The rules, from the tracker item's Revision 2026-12-07 §2/§3:
// - Auto-apply is one picker of tiers named by what they accept. The server
//   labels each candidate with the strictest tier that would take it
//   (`tier`), so the client compares tiers, never scores: the numbers live
//   in one place, the server's tier table.
// - One file defaults to Always ask. With a tier chosen, the best candidate
//   is applied directly when it qualifies; otherwise the list is shown.
// - Fill offers the admin's fields, ticked. A present value is written only
//   when the user ticks "replace" for that field on the candidate they use.
// - The last choices are remembered per user, per one/many (stage 7 adds
//   "many" under its own key).
import type {
  ArtworkCandidate,
  ArtworkChange,
  ArtworkFillField,
  ArtworkTier,
  ArtworkWrote,
} from "./api";

// AutoApply is the dialog's picker: a candidate tier, or "ask" (never).
export type AutoApply = Exclude<ArtworkTier, ""> | "ask";

// AUTO_APPLY_OPTIONS is the picker, strictest first, as the item's tier
// table names them, with the number shown.
export const AUTO_APPLY_OPTIONS: { value: AutoApply; label: string; hint: string }[] = [
  {
    value: "exact",
    label: "Exact matches (0.95+)",
    hint: "the same artist and album, or the artist's own release of the title",
  },
  {
    value: "compilation",
    label: "Also compilations (0.85+)",
    hint: "also the exact title found only on a compilation",
  },
  { value: "best", label: "Best match", hint: "the best candidate, unless it is only noise" },
  { value: "ask", label: "Always ask", hint: "show the candidates to choose from" },
];

// The tiers in order of strictness; a candidate at a stricter tier also
// qualifies for every looser one.
const TIER_RANK: Record<Exclude<ArtworkTier, "">, number> = {
  exact: 0,
  compilation: 1,
  best: 2,
};

// qualifies reports whether a candidate labelled `tier` would be applied
// without asking at the chosen setting. "" (below the Best match floor) and
// "ask" never qualify.
export function qualifies(tier: ArtworkTier, chosen: AutoApply): boolean {
  if (chosen === "ask" || tier === "") return false;
  return TIER_RANK[tier] <= TIER_RANK[chosen];
}

// autoPick is the index of the candidate to apply without asking, or -1.
// Only the best candidate (the server's first; it ranks ties) is considered:
// when it does not qualify, the user chooses, rather than the dialog
// quietly applying a lower-ranked one that happens to carry a better tier.
export function autoPick(cands: Pick<ArtworkCandidate, "tier">[], chosen: AutoApply): number {
  return cands.length > 0 && qualifies(cands[0].tier, chosen) ? 0 : -1;
}

// autoPickFor is autoPick for one answer, with the stored-row rule: an
// answer from the file's results row whose candidate was already applied is
// shown, not applied again. Re-applying it would rewrite the same picture
// for nothing; the user opened the dialog on a file this lookup already
// settled, and the list (marked "applied") is the useful answer.
export function autoPickFor(
  answer: { candidates: Pick<ArtworkCandidate, "tier">[]; result?: { state: string; applied: number } },
  chosen: AutoApply
): number {
  const i = autoPick(answer.candidates, chosen);
  if (i >= 0 && answer.result?.state === "applied" && answer.result.applied === i) return -1;
  return i;
}

// FILL_ORDER is the server's canonical order (db.ArtworkFillFields).
export const FILL_ORDER: ArtworkFillField[] = ["album", "genre", "date", "ids"];

export const FILL_LABELS: Record<ArtworkFillField, string> = {
  album: "Album name",
  genre: "Genre",
  date: "Year",
  ids: "Catalog ids",
};

// fillOf is the fill field that governs a change: the two id fields are one
// "ids" fill.
export function fillOf(field: ArtworkChange["field"]): ArtworkFillField {
  return field === "musicbrainz_releasegroup_id" || field === "itunes_collection_id"
    ? "ids"
    : field;
}

export const CHANGE_LABELS: Record<ArtworkChange["field"], string> = {
  album: "album",
  genre: "genre",
  date: "year",
  musicbrainz_releasegroup_id: "MusicBrainz id",
  itunes_collection_id: "iTunes id",
};

// tickedFill is what the Fill checkboxes start as: every field the admin
// allows except the ones this user unticked last time. Remembering the
// unticked rather than the ticked means a field the admin allows later
// starts ticked, as the item says new fields should.
export function tickedFill(
  allowed: ArtworkFillField[],
  unticked: ArtworkFillField[]
): ArtworkFillField[] {
  return FILL_ORDER.filter((f) => allowed.includes(f) && !unticked.includes(f));
}

// ChangeView is one line of a candidate's "what it would write": the
// change, and what will happen to it with the current ticks.
export type ChangeView = ArtworkChange & {
  // written: apply would write it (in fill, and either fills or replace is
  // ticked). replaceable: a present value the user may tick to overwrite.
  written: boolean;
  replaceable: boolean;
};

// changeViews lays out a candidate's changes under the dialog's Fill ticks
// and this candidate's replace ticks. A change outside the ticked fill is
// still listed (the user unticked it, and sees it will not be written);
// only album, genre and date can be replaced (ids always follow the picture).
export function changeViews(
  changes: ArtworkChange[],
  fill: ArtworkFillField[],
  replace: string[]
): ChangeView[] {
  return changes.map((c) => {
    const inFill = fill.includes(fillOf(c.field));
    const replaceable = !c.fills && inFill && isReplaceField(c.field);
    return {
      ...c,
      replaceable,
      written: inFill && (c.fills || (replaceable && replace.includes(c.field))),
    };
  });
}

function isReplaceField(f: string): f is "album" | "genre" | "date" {
  return f === "album" || f === "genre" || f === "date";
}

// applyBody is POST .../apply's body for a candidate: the ticked fill in
// canonical order, and `replace` narrowed to what the server accepts (album,
// genre, date; ticked; inside fill; and only where the candidate's change
// actually needs it). Sending a replace for a field the candidate would
// fill anyway is harmless, but the narrowed list is what the user saw.
export function applyBody(
  cand: Pick<ArtworkCandidate, "ref" | "changes">,
  fill: ArtworkFillField[],
  replace: string[]
): { ref: string; fill: ArtworkFillField[]; replace: string[] } {
  const f = FILL_ORDER.filter((x) => fill.includes(x));
  const r = cand.changes
    .filter((c) => !c.fills && isReplaceField(c.field) && f.includes(c.field) && replace.includes(c.field))
    .map((c) => c.field);
  return { ref: cand.ref, fill: f, replace: [...new Set(r)] };
}

// ---- remembered choices ----

export type Choices = { auto: AutoApply; unticked: ArtworkFillField[] };

export const DEFAULT_ONE: Choices = { auto: "ask", unticked: [] };

// choicesKey names the storage key for one user's choices. "Per user" on a
// browser shared by two accounts means the username is in the key; a
// session with no username (open mode, the API token) shares one.
export function choicesKey(scope: "one" | "many", username?: string): string {
  return `tc-artwork-lookup:${scope}:${username ?? ""}`;
}

// loadChoices reads remembered choices, falling back to `def` for anything
// missing, malformed or no longer a valid value.
export function loadChoices(store: Pick<Storage, "getItem"> | undefined, key: string, def: Choices): Choices {
  let raw: unknown;
  try {
    raw = JSON.parse(store?.getItem(key) ?? "null");
  } catch {
    return def;
  }
  if (!raw || typeof raw !== "object") return def;
  const o = raw as Record<string, unknown>;
  const auto = AUTO_APPLY_OPTIONS.some((x) => x.value === o.auto) ? (o.auto as AutoApply) : def.auto;
  const unticked = Array.isArray(o.unticked)
    ? FILL_ORDER.filter((f) => (o.unticked as unknown[]).includes(f))
    : def.unticked;
  return { auto, unticked };
}

export function saveChoices(store: Pick<Storage, "setItem"> | undefined, key: string, c: Choices): void {
  try {
    store?.setItem(key, JSON.stringify(c));
  } catch {
    // storage full or blocked: the defaults come back next time, nothing more
  }
}

// untickedOf is what to remember from the Fill ticks: the allowed fields the
// user left unticked.
export function untickedOf(allowed: ArtworkFillField[], ticked: ArtworkFillField[]): ArtworkFillField[] {
  return FILL_ORDER.filter((f) => allowed.includes(f) && !ticked.includes(f));
}

// ---- what the server said ----

// catalogName is the catalog a host belongs to, as a person knows it. Apple's
// image host is iTunes, as the server's own stop message names it.
export function catalogName(host: string): string {
  const h = host.toLowerCase();
  if (h === "itunes.apple.com" || h.endsWith("mzstatic.com")) return "iTunes";
  if (h === "musicbrainz.org" || h.endsWith(".musicbrainz.org")) return "MusicBrainz";
  if (h === "coverartarchive.org" || h.endsWith("archive.org")) return "the Cover Art Archive";
  return host;
}

// Failure is a refusal turned into what the dialog shows: the sentence, and
// whether looking the file up again is the remedy (an expired candidate).
export type Failure = { message: string; lookUpAgain: boolean; wrote?: ArtworkWrote };

type GuardDiff = { field: string; before: string; after: string; expected?: string };

// describeFailure reads a refusal from candidates or apply. The server's
// message is always shown; the status decides what is added to it:
// - 429: the catalog by name, and that nothing changed;
// - 422: an expired or foreign candidate is "look it up again"; a refused
//   picture already says nothing was changed; a failed write carries `wrote`;
// - 500 with `guard`: the safety check stopped it, what was written before,
//   and which field moved;
// - 409 (off, or a file gate) and anything else: the message as it is.
export function describeFailure(status: number | undefined, body: Record<string, unknown>, message: string): Failure {
  const wrote = isWrote(body.wrote) ? body.wrote : undefined;
  if (status === 429) {
    const host = typeof body.rate_limited === "string" ? body.rate_limited : "";
    const name = host ? catalogName(host) : "A catalog";
    return {
      message: `${name} is refusing requests for now (rate limit). Nothing was changed; try again later.`,
      lookUpAgain: false,
    };
  }
  if (status === 422 && /look the file up again/i.test(message)) {
    return { message: "These results are out of date. Look the file up again.", lookUpAgain: true };
  }
  if (status === 500 && body.guard && typeof body.guard === "object") {
    const g = body.guard as { step?: string; diff?: GuardDiff[] };
    const moved = (g.diff ?? [])
      .map((d) =>
        d.expected !== undefined
          ? `${d.field}: expected "${d.expected}", found "${d.after}"`
          : `${d.field}: "${d.before}" became "${d.after}"`
      )
      .join("; ");
    return {
      message:
        `Stopped by the safety check after the ${g.step ?? "write"} step: the file changed in a way ` +
        `the write did not intend${moved ? ` (${moved})` : ""}. ${wroteSentence(wrote)}`,
      lookUpAgain: false,
      wrote,
    };
  }
  if (wrote) {
    return { message: `${message}. ${wroteSentence(wrote)}`, lookUpAgain: false, wrote };
  }
  return { message, lookUpAgain: false };
}

function isWrote(x: unknown): x is ArtworkWrote {
  return !!x && typeof x === "object" && Array.isArray((x as ArtworkWrote).fields);
}

// wroteSentence says what an apply wrote, in the dialog's words.
export function wroteSentence(w: ArtworkWrote | undefined): string {
  if (!w) return "Nothing was written.";
  const parts = [
    ...w.fields.map((f) => (f === "date" ? "year" : f)),
    ...(w.picture ? ["the picture"] : []),
    ...(w.ids.length ? ["the catalog id"] : []),
  ];
  return parts.length ? `Written: ${parts.join(", ")}.` : "Nothing was written.";
}

// ---- many files (TC-0228 stage 7) ----

// Many files default to Exact matches: a bulk run applies as it goes, so
// the strictest tier is the safe one (Revision §2's tier table). Remembered
// under choicesKey("many", …), apart from the one-file choices.
export const DEFAULT_MANY: Choices = { auto: "exact", unticked: [] };

// LookupRoute is which dialog the selection bar opens.
export type LookupRoute<F> = { kind: "one"; file: F } | { kind: "many" } | { kind: "none" };

// routeLookup decides what "Artwork Lookup…" opens for a selection. A
// selection of exactly one audio file is the one-file dialog (it looks up
// even when the file has artwork, and replaces it: Revision §2); anything
// larger is the many-file run (art-less only). "All matching" of exactly one
// is one file too, when that file is loaded. No audio file at all: nothing
// to offer. `loaded` is the rows the page holds.
export function routeLookup<F extends { id: string; type: string }>(
  sel: { mode: "ids"; ids: string[] } | { mode: "all"; count: number },
  loaded: F[]
): LookupRoute<F> {
  const chosen = sel.mode === "ids" ? loaded.filter((f) => sel.ids.includes(f.id)) : loaded;
  const count = sel.mode === "ids" ? sel.ids.length : sel.count;
  if (count === 0) return { kind: "none" };
  if (count === 1) {
    const f = chosen.length === 1 ? chosen[0] : undefined;
    if (f && f.type === "audio") return { kind: "one", file: f };
    if (f) return { kind: "none" };
    return { kind: "many" }; // not loaded: the server decides per file
  }
  // In "all matching" only the loaded rows are known; the server counts
  // what is not audio, so an all-matching selection is offered as long as
  // the page shows any audio (as transcribeCandidate does).
  return chosen.some((f) => f.type === "audio") ? { kind: "many" } : { kind: "none" };
}

// formatCount is the sidebar badge: nothing at 0, "99+" above 99.
export function formatCount(n: number | undefined): string {
  if (!n || n <= 0) return "";
  return n > 99 ? "99+" : String(n);
}

// formatEstimate renders the run's estimate as the dialog says it: "about
// 1 h 40 min", "about 5 min", "under a minute".
export function formatEstimate(seconds: number): string {
  if (seconds < 60) return "under a minute";
  const min = Math.round(seconds / 60);
  if (min < 60) return `about ${min} min`;
  const h = Math.floor(min / 60);
  const m = min % 60;
  return `about ${h} h${m ? ` ${m} min` : ""}`;
}

// The counts a summary or a run reports about the selection.
export type SelectionCounts = {
  selected: number;
  not_audio: number;
  has_artwork: number;
  other_libraries: number;
  already_looked_up: number;
  files: number;
  groups: number;
};

export type LookedUpRow = { row: number; state: ResultState; files: number };

const LOOKED_UP_WORDS: [ResultState, string][] = [
  ["review", "waiting for your choice"],
  ["nothing", "found nothing"],
  ["applied", "marked applied"],
  ["skipped", "skipped"],
];

// lookedUpWhere says where the left-out tracks are. Both numbers matter: an
// album's tracks share one result, and the sidebar counts results.
function lookedUpWhere(rows: LookedUpRow[]): string {
  const parts = LOOKED_UP_WORDS.flatMap(([state, words]) => {
    const mine = rows.filter((r) => r.state === state);
    if (mine.length === 0) return [];
    const files = mine.reduce((n, r) => n + r.files, 0);
    return [`${files} ${words} (${mine.length} result${mine.length === 1 ? "" : "s"})`];
  });
  return parts.length ? `: ${parts.join(", ")}` : "";
}

// The most rows a link names (the server's page limit); past it the link
// opens the whole tab.
const MAX_LINKED_ROWS = 200;

// lookedUpRoute is where Review goes for them: the first tab that holds
// any, narrowed to those results.
export function lookedUpRoute(rows: LookedUpRow[]): { state: ResultState; rows?: string } {
  const state = LOOKED_UP_WORDS.find(([s]) => rows.some((r) => r.state === s))?.[0] ?? "review";
  return { state, rows: rows.length <= MAX_LINKED_ROWS ? rows.map((r) => r.row).join(",") : undefined };
}

// leftOut lists what of the selection a run leaves out, and why, in the
// dialog's words (zero counts are not listed).
export function leftOut(c: SelectionCounts, keepDays: number, rows: LookedUpRow[] = []): string[] {
  const out: string[] = [];
  const n = (k: number, one: string, many: string) => (k === 1 ? one : many);
  if (c.has_artwork)
    out.push(`${c.has_artwork} already ${n(c.has_artwork, "has", "have")} artwork (a run fills only tracks without)`);
  if (c.not_audio) out.push(`${c.not_audio} ${n(c.not_audio, "is", "are")} not audio`);
  if (c.other_libraries)
    out.push(`${c.other_libraries} ${n(c.other_libraries, "is", "are")} in libraries you cannot change`);
  if (c.already_looked_up)
    out.push(
      `${c.already_looked_up} already looked up in the last ${keepDays} day${keepDays === 1 ? "" : "s"}` +
        lookedUpWhere(rows) +
        `. Review them, or tick "Look these up again"`
    );
  return out;
}

// resultsTab is the tab a lookup run's results open on: what waits for a
// choice, else what was applied, else what found nothing. Undefined when the
// run has saved no result to show. With no tally to read, To review.
export function resultsTab(
  t: { review?: number; applied?: number; nothing?: number; failed?: number } | undefined
): ResultState | undefined {
  if (!t) return "review";
  if (t.review) return "review";
  if (t.applied) return "applied";
  // A failed lookup is listed with nothing found, to be searched by hand.
  return t.nothing || t.failed ? "nothing" : undefined;
}

// RunOutcome is the one line a finished run leads with: a stop or a guard
// trip must never read as a plain success (stage 5: a stop finishes
// "completed" with only `stopped`/`message` to say otherwise).
export type RunOutcome = { headline: string; warn: boolean };

export type RunTally = {
  mode?: string;
  groups?: number;
  applied?: number;
  review?: number;
  nothing?: number;
  failed?: number;
  applied_files?: number;
  refused?: number;
  not_reached?: number;
  stopped?: string;
  message?: string;
  guard?: unknown;
};

export function runOutcome(r: RunTally, state: string, error?: string): RunOutcome {
  if (r.stopped) {
    return {
      headline:
        r.message ||
        (r.stopped === "turned_off"
          ? "Stopped: online artwork lookup was turned off."
          : "Stopped before the end; run again later on the rest."),
      warn: true,
    };
  }
  if (state === "failed" || r.guard) {
    return { headline: `Stopped by an error${error ? `: ${error}` : ""}. Nothing after it was written.`, warn: true };
  }
  if (state === "cancelled") return { headline: "Cancelled. What was applied stays applied.", warn: true };
  const parts = runTallyParts(r);
  return { headline: parts.length ? parts.join(" · ") : "Finished: nothing to do.", warn: !!r.refused || !!r.failed };
}

// runTallyParts is the tally as short phrases, for the outcome and the Job
// Queue's summary lines.
export function runTallyParts(r: RunTally): string[] {
  const out: string[] = [];
  const g = (n: number | undefined) => `${n ?? 0} ${(n ?? 0) === 1 ? "group" : "groups"}`;
  const files = (n: number | undefined) => `${n ?? 0} ${(n ?? 0) === 1 ? "file" : "files"}`;
  out.push(`${g(r.applied)} applied (${files(r.applied_files)})`);
  // An Apply chosen run has no lookups, so nothing to review or not found.
  if (r.mode !== "apply") {
    if (r.review) out.push(`${r.review} to review`);
    if (r.nothing) out.push(`${r.nothing} nothing found`);
    if (r.failed) out.push(`${r.failed} failed to look up`);
  }
  if (r.refused) out.push(`${files(r.refused)} refused`);
  if (r.not_reached) out.push(`${files(r.not_reached)} not reached`);
  return out;
}

// ---- Tools › Album art ----

export type ResultState = "review" | "applied" | "nothing" | "skipped";

export const RESULT_TABS: { state: ResultState; label: string }[] = [
  { state: "review", label: "To review" },
  { state: "applied", label: "Applied" },
  { state: "nothing", label: "Nothing found" },
  { state: "skipped", label: "Skipped" },
];

// tabOffersClear: "Clear all" is offered on every tab but To review.
// Clearing review rows wholesale would throw away the decisions the page
// exists for (and the next run would ask the catalogs again); a single
// review row can still be cleared, and "None of these" is the way to dismiss one.
export function tabOffersClear(state: ResultState): boolean {
  return state !== "review";
}

// rowOffersSkip: only a row waiting for a decision can be skipped (the
// server's rule).
export function rowOffersSkip(state: ResultState): boolean {
  return state === "review";
}

// expiryLabel says when a row goes: "expires in 3 days", "in 5 hours",
// "within the hour".
export function expiryLabel(expiresAt: number, nowSeconds: number): string {
  const s = expiresAt - nowSeconds;
  if (s <= 3600) return "expires within the hour";
  const h = Math.floor(s / 3600);
  if (h < 24) return `expires in ${h} hour${h === 1 ? "" : "s"}`;
  const d = Math.floor(h / 24);
  return `expires in ${d} day${d === 1 ? "" : "s"}`;
}

// The page's route: #/tools/artwork[?run=&state=&library=]. `run` is a
// filter only (rows from one run), set by the dialog's last screen and the
// Job Queue.
export const ALBUM_ART_HASH = "#/tools/artwork";

// `from` is the view a lookup dialog's Review button left, for the page's
// Back link. Only an in-app hash is accepted: it becomes an href, and the
// URL can be typed by anyone.
export type AlbumArtRoute = { run?: string; state: ResultState; library?: string; page: number; from?: string; rows?: string };

export function albumArtBackLabel(from: string): string {
  return from.startsWith("#/collections/") ? "Back to collection" : "Back to results";
}

export function parseAlbumArtRoute(hash: string): AlbumArtRoute | undefined {
  const m = hash.match(/^#\/tools\/artwork\/?(?:\?(.*))?$/);
  if (!m) return undefined;
  const q = new URLSearchParams(m[1] ?? "");
  const st = q.get("state");
  const page = Number(q.get("page"));
  return {
    run: q.get("run") || undefined,
    rows: /^\d+(,\d+)*$/.test(q.get("rows") ?? "") ? q.get("rows")! : undefined,
    state: RESULT_TABS.some((t) => t.state === st) ? (st as ResultState) : "review",
    library: q.get("library") || undefined,
    page: Number.isInteger(page) && page > 0 ? page : 0,
    from: q.get("from")?.startsWith("#/") ? q.get("from")! : undefined,
  };
}

export function albumArtHash(r: Partial<AlbumArtRoute> = {}): string {
  const q = new URLSearchParams();
  if (r.run) q.set("run", r.run);
  if (r.rows) q.set("rows", r.rows);
  if (r.state && r.state !== "review") q.set("state", r.state);
  if (r.library) q.set("library", r.library);
  if (r.page) q.set("page", String(r.page));
  if (r.from) q.set("from", r.from);
  const s = q.toString();
  return s ? `${ALBUM_ART_HASH}?${s}` : ALBUM_ART_HASH;
}

// The stand-ins a lookup may fill without "replace", mirrored from the
// server (internal/artlookup/match.go placeholders/genrePlaceholders;
// fillsWithoutReplace in internal/server/artworkapply.go). Only used to
// preview a row; the server decides what is written.
const ALBUM_PLACEHOLDERS = new Set(["", "unknown", "unknown album", "unknown artist", "no album", "no artist"]);
const GENRE_PLACEHOLDERS = new Set(["", "unknown", "unknown genre", "other", "genre"]);

function normTag(s: string): string {
  return s.toLowerCase().replace(/[^\p{L}\p{N}]+/gu, " ").trim();
}

export function isPlaceholderAlbum(s: string): boolean {
  return ALBUM_PLACEHOLDERS.has(normTag(s));
}

export function isPlaceholderGenre(s: string): boolean {
  return GENRE_PLACEHOLDERS.has(normTag(s));
}

// RowChange is one line of a results row's "what it would write": the
// field, the files' current value(s), the candidate's, and whether Apply
// chosen writes it: a missing or placeholder value always, a present one
// only when the page's "Replace existing" ticks name the field.
export type RowChange = { field: ReplaceField; current: string; value: string; written: boolean };

export function rowChanges(
  files: { album: string; genre: string; date: string }[],
  cand: { write_album: string; genre?: string; year?: string },
  fill: ArtworkFillField[],
  replace: ReplaceField[] = []
): RowChange[] {
  const out: RowChange[] = [];
  const add = (field: RowChange["field"], value: string | undefined, fills: (cur: string) => boolean) => {
    if (!value || !fill.includes(field)) return;
    const values = [...new Set(files.map((f) => f[field] ?? ""))];
    const current = values.length === 1 ? values[0] : values.filter(Boolean).length ? "(varies)" : "";
    if (current === value) return;
    const written = replace.includes(field) || files.some((f) => fills(f[field] ?? ""));
    out.push({ field, current, value, written });
  };
  add("album", cand.write_album, isPlaceholderAlbum);
  add("genre", cand.genre, isPlaceholderGenre);
  add("date", cand.year, (c) => c.trim() === "");
  return out;
}

// rowFill is what Apply writes for a row (the server's rowWants): the
// admin's fields, narrowed to what the lookup was asked to fill, plus any
// ticked under Replace existing.
export function rowFill(
  admin: ArtworkFillField[],
  row: ArtworkFillField[] | null | undefined,
  replace: ReplaceField[]
): ArtworkFillField[] {
  if (!row) return admin;
  return admin.filter((f) => row.includes(f) || (replace as ArtworkFillField[]).includes(f));
}

export type TrackChange = { label: string; text: string; written: boolean };

// trackChanges is everything an apply of cand would do to one track: the
// picture, each tag that differs (written or kept) and the catalog id.
export function trackChanges(
  file: {
    album: string;
    genre: string;
    date: string;
    has_cover: boolean;
    musicbrainz_releasegroup_id?: string;
    itunes_collection_id?: string;
  },
  cand: { source: string; id: string; write_album: string; genre?: string; year?: string },
  fill: ArtworkFillField[],
  replace: ReplaceField[]
): TrackChange[] {
  const labels = { album: "album", genre: "genre", date: "year" };
  const out: TrackChange[] = [
    { label: "picture", text: file.has_cover ? "replaces the current one" : "added", written: true },
  ];
  for (const c of rowChanges([file], cand, fill, replace)) {
    const note = !c.written ? " (kept)" : c.current && replace.includes(c.field) ? " (replaces)" : "";
    out.push({ label: labels[c.field], text: `${c.current || "—"} → ${c.value}${note}`, written: c.written });
  }
  const itunes = cand.source === "itunes";
  const current = (itunes ? file.itunes_collection_id : file.musicbrainz_releasegroup_id) ?? "";
  if (fill.includes("ids") && cand.id && cand.id !== current) {
    out.push({
      label: itunes ? "iTunes ID" : "MusicBrainz ID",
      text: `${current || "—"} → ${cand.id}`,
      written: true,
    });
  }
  return out;
}

// ---- the page's "Replace existing" (Apply chosen) ----

// ReplaceField is a tag Apply chosen may overwrite when the track already
// has a value (the server's artworkTagFields). Catalog ids always follow
// the picture, so they are not a choice here.
export type ReplaceField = "album" | "genre" | "date";
export const REPLACE_FIELDS: ReplaceField[] = ["album", "genre", "date"];

// Off by default: overwriting a tag the track has is a deliberate choice
// (many libraries carry wrong tags, so it is offered, and remembered per
// user like the dialog's choices).
export function replaceKey(username?: string): string {
  return `tc-artwork-lookup:replace:${username ?? ""}`;
}

export function loadReplace(store: Pick<Storage, "getItem"> | undefined, key: string): ReplaceField[] {
  try {
    const raw = JSON.parse(store?.getItem(key) ?? "null");
    return Array.isArray(raw) ? REPLACE_FIELDS.filter((f) => raw.includes(f)) : [];
  } catch {
    return [];
  }
}

export function saveReplace(store: Pick<Storage, "setItem"> | undefined, key: string, r: ReplaceField[]): void {
  try {
    store?.setItem(key, JSON.stringify(REPLACE_FIELDS.filter((f) => r.includes(f))));
  } catch {
    // blocked storage: off again next time
  }
}

// replaceFor is what Apply chosen sends: the ticked fields the admin lets
// lookups fill (the server refuses a replace outside fill).
export function replaceFor(ticked: ReplaceField[], fill: ArtworkFillField[]): ReplaceField[] {
  return REPLACE_FIELDS.filter((f) => ticked.includes(f) && fill.includes(f));
}

// --- decisions on Album art -------------------------------------------------

export const SOURCE_LABELS: Record<string, string> = { itunes: "iTunes", musicbrainz: "MusicBrainz" };

// NO_COVER is the "None of these" pick: the row is skipped.
export const NO_COVER = -1;

// splitPicks sorts the picks (row id -> candidate index or NO_COVER) into
// what is applied and what is skipped.
export function splitPicks(picks: Record<number, number>): {
  apply: { row: number; candidate: number }[];
  skip: number[];
} {
  const apply: { row: number; candidate: number }[] = [];
  const skip: number[] = [];
  for (const [row, candidate] of Object.entries(picks)) {
    if (candidate === NO_COVER) skip.push(Number(row));
    else apply.push({ row: Number(row), candidate });
  }
  return { apply, skip };
}

// submitLabel says what the one button will do.
export function submitLabel(apply: number, skip: number): string {
  if (apply && skip) return `Apply ${apply}, skip ${skip}`;
  if (apply) return `Apply ${apply}`;
  if (skip) return `Skip ${skip}`;
  return "Apply chosen";
}

// keptPicks drops only the picks the listed rows have no use for any more: a
// row that is gone, a cover now applied, a skip of a row no longer waiting.
// Everything else survives a reload, so acting on one row never costs the
// choices made on others.
export function keptPicks(
  picks: Record<number, number>,
  rows: { id: number; state: string; applied: number; candidates: unknown[] }[]
): Record<number, number> {
  const out: Record<number, number> = {};
  for (const r of rows) {
    const p = picks[r.id];
    if (p === undefined) continue;
    if (p === NO_COVER ? r.state !== "review" : p >= r.candidates.length) continue;
    if (r.state === "applied" && r.applied === p) continue;
    out[r.id] = p;
  }
  return out;
}

// --- custom search ----------------------------------------------------------

export interface SearchTerms {
  source: "itunes" | "musicbrainz";
  artist: string;
  // Exactly one is sent: what is searched for.
  album?: string;
  title?: string;
}

// cleanSearchText drops what keeps a catalog from finding a release: featured
// artists and mix, edit or version notes. It only pre-fills the search form,
// where the user sees and edits it; nothing is written. Text that is all notes
// is left as it was.
export function cleanSearchText(s: string): string {
  const t = s
    .replace(
      /\s*[([{][^)\]}]*\b(?:feat|ft|featuring|mix|remix|edit|version|remaster|remastered)(?![\p{L}\p{N}])[^)\]}]*[)\]}]/giu,
      ""
    )
    .replace(/\s+-\s+[^-]*\b(?:mix|remix|edit|version|remaster|remastered)\b[^-]*$/i, "")
    .replace(/\s+(?:feat\.?|ft\.|featuring)\s+.*$/i, "")
    .trim();
  return t || s.trim();
}

// newCandidates are the ones in found that have is missing, by release: the
// same album name from the other catalog is another candidate.
export function newCandidates<T extends { source: string; id?: string }>(have: T[], found: T[]): T[] {
  return found.filter((f) => !have.some((h) => h.source === f.source && h.id === f.id));
}

// searchNote is the line under a custom search. A catalog's failure with
// nothing added must not read as "there is no such cover".
export function searchNote(added: number, found: string, errors?: string[]): string {
  if (!errors?.length) return found;
  const failed = `${errors.join("; ")}.`;
  return added ? `${found} ${failed}` : `${failed} Try again in a little while.`;
}
