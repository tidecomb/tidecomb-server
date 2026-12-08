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
