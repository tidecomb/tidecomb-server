// "Artwork Lookup…" for one audio file (TC-0228 stage 6): the file page's
// Tools entry. The dialog's options (Auto-apply, Fill), then the catalogs'
// candidates as covers with what each would write beside the file's current
// values, a "replace" tick for a value the file already has, and "Use this",
// which applies at once. With a tier chosen, a qualifying best candidate is
// applied straight away and the list shows only when none qualifies. The
// decisions are in artworklookup.ts, kept pure so they can be asserted
// without a browser.
//
// Candidate covers are loaded by the browser from the catalogs' image hosts
// (as docs/user/artwork-lookup.md says); the server fetches the larger
// picture only when one is applied.
import { useEffect, useRef, useState } from "react";
import {
  api,
  ApiError,
  ArtworkApplyResult,
  ArtworkCandidates,
  ArtworkFillField,
  ArtworkLookupState,
  formatElapsed,
  MediaFile,
} from "./api";
import {
  applyBody,
  AUTO_APPLY_OPTIONS,
  AutoApply,
  autoPickFor,
  CHANGE_LABELS,
  changeViews,
  choicesKey,
  DEFAULT_ONE,
  describeFailure,
  Failure,
  FILL_LABELS,
  fillOf,
  isPlaceholderAlbum,
  newCandidates,
  searchNote,
  SearchTerms,
  SOURCE_LABELS,
  FILL_ORDER,
  loadChoices,
  saveChoices,
  tickedFill,
  untickedOf,
  wroteSentence,
} from "./artworklookup";
import { ArtworkSearchForm } from "./artworksearch";

// ---- whether to offer the entry at all ----

// INTEGRATIONS_EVENT is dispatched on window when Settings > Setup changes
// the lookup switch or its fill fields, so an open file page re-reads
// whether to offer the entry without a reload.
export const INTEGRATIONS_EVENT = "tc-integrations";

// One read per page load, shared by every page: the capability (from
// /api/version, so a server without the feature is never asked) and then
// GET /api/integrations, which answers every signed-in user on or off.
// null is "no such feature here": no capability, or the read failed.
let cached: Promise<ArtworkLookupState | null> | undefined;

function readArtworkFeature(): Promise<ArtworkLookupState | null> {
  cached ??= api
    .version()
    .then((v) => ((v.capabilities ?? []).includes("artwork.lookup") ? api.integrations() : null))
    .then((i) => i?.artwork_lookup ?? null)
    .catch(() => {
      cached = undefined; // a failed read is retried on the next page
      return null;
    });
  return cached;
}

// readLookupState is the state when lookups are on, else null: what the
// menu entries need, since they stay hidden while off.
function readLookupState(): Promise<ArtworkLookupState | null> {
  return readArtworkFeature().then((s) => (s?.enabled ? s : null));
}

// invalidateArtworkLookupState drops the cached read and tells mounted
// pages to read again; Setup calls it after a save.
export function invalidateArtworkLookupState() {
  cached = undefined;
  window.dispatchEvent(new Event(INTEGRATIONS_EVENT));
}

// useArtworkFeature is the lookup state whether on or off (Tools › Album
// art shows and explains the feature while off), or null where the server
// has no such feature; undefined while the first read is in flight.
export function useArtworkFeature(wanted: boolean): ArtworkLookupState | null | undefined {
  const [state, setState] = useState<ArtworkLookupState | null | undefined>(undefined);
  useEffect(() => {
    if (!wanted) {
      setState(null);
      return;
    }
    let live = true;
    const read = () => readArtworkFeature().then((s) => live && setState(s));
    read();
    window.addEventListener(INTEGRATIONS_EVENT, read);
    return () => {
      live = false;
      window.removeEventListener(INTEGRATIONS_EVENT, read);
    };
  }, [wanted]);
  return state;
}

// ARTWORK_RESULTS_EVENT is dispatched when the results may have changed: a
// run or an Apply chosen finished, or a decision was made on the page. The
// sidebar's to-review count re-reads on it, and on mount; it is never
// polled (Revision §5).
export const ARTWORK_RESULTS_EVENT = "tc-artwork-results";

export function notifyArtworkResults() {
  window.dispatchEvent(new Event(ARTWORK_RESULTS_EVENT));
}

// watchArtworkRun carries on watching a run whose dialog was closed, so the
// list left behind still shows the new covers when it ends. It stops at the
// end of the run, or on any failure.
export function watchArtworkRun(runId: string | undefined) {
  const timer = window.setInterval(async () => {
    try {
      const j = await api.artworkLookupStatus();
      if (j.state === "running" && (!runId || j.run === runId)) return;
      notifyArtworkResults();
    } catch {
      // signed out or unreachable: the next load shows it
    }
    window.clearInterval(timer);
  }, 3000);
}

// useArtworkRefresh re-reads, in place, the listed tracks that had no
// artwork when a run or a decision ends: no reload, so the scroll position,
// the pages loaded and the selection stay.
export function useArtworkRefresh(files: MediaFile[], update: (fresh: Map<string, MediaFile>) => void) {
  const latest = useRef({ files, update });
  latest.current = { files, update };
  useEffect(() => {
    const onChange = async () => {
      const ids = latest.current.files.filter((f) => f.type === "audio" && !f.has_cover).map((f) => f.id);
      const fresh = new Map<string, MediaFile>();
      // A few at a time: a page of results can be a couple of hundred rows.
      for (let i = 0; i < ids.length; i += 6) {
        await Promise.all(
          ids.slice(i, i + 6).map((id) =>
            api.file(id).then(
              (f) => void (f.has_cover && fresh.set(id, f)),
              () => {}
            )
          )
        );
      }
      if (fresh.size > 0) latest.current.update(fresh);
    };
    window.addEventListener(ARTWORK_RESULTS_EVENT, onChange);
    return () => window.removeEventListener(ARTWORK_RESULTS_EVENT, onChange);
  }, []);
}

// useArtworkReviewCount is the number of rows waiting for a decision, read
// on mount and on ARTWORK_RESULTS_EVENT; 0 while `enabled` is false (the
// count is hidden while lookups are off) or the read fails.
export function useArtworkReviewCount(enabled: boolean): number {
  const [n, setN] = useState(0);
  useEffect(() => {
    if (!enabled) {
      setN(0);
      return;
    }
    let live = true;
    const read = () =>
      api
        .artworkResultsCount()
        .then((r) => live && setN(r.review))
        .catch(() => live && setN(0));
    read();
    window.addEventListener(ARTWORK_RESULTS_EVENT, read);
    return () => {
      live = false;
      window.removeEventListener(ARTWORK_RESULTS_EVENT, read);
    };
  }, [enabled]);
  return n;
}

// useArtworkLookup is the lookup state when the file page should offer
// "Artwork Lookup…", else null. `wanted` keeps it from asking at all on a
// page that could not offer it (not audio, no write access).
export function useArtworkLookup(wanted: boolean): ArtworkLookupState | null {
  const [state, setState] = useState<ArtworkLookupState | null>(null);
  useEffect(() => {
    if (!wanted) {
      setState(null);
      return;
    }
    let live = true;
    const read = () => readLookupState().then((s) => live && setState(s));
    read();
    window.addEventListener(INTEGRATIONS_EVENT, read);
    return () => {
      live = false;
      window.removeEventListener(INTEGRATIONS_EVENT, read);
    };
  }, [wanted]);
  return state;
}

// ---- the dialog ----

type Step = "options" | "looking" | "list" | "applying" | "done";

const KIND_LABELS: Record<string, string> = {
  album: "Album",
  ep: "EP",
  single: "Single",
  compilation: "Compilation",
};

function failureOf(e: unknown): Failure {
  if (e instanceof ApiError) return describeFailure(e.status, e.body, e.message);
  return describeFailure(undefined, {}, String((e as Error)?.message ?? e));
}

export function ArtworkLookupDialog({
  file,
  state,
  username,
  onClose,
  onApplied,
}: {
  file: MediaFile;
  state: ArtworkLookupState;
  username?: string;
  onClose: () => void;
  // The re-read record after an apply, so the page shows the new cover and
  // tags without a second fetch.
  onApplied: (f: MediaFile) => void;
}) {
  const key = choicesKey("one", username);
  const [initial] = useState(() => loadChoices(safeStorage(), key, DEFAULT_ONE));
  const [auto, setAuto] = useState<AutoApply>(initial.auto);
  const [fill, setFill] = useState<ArtworkFillField[]>(() => tickedFill(state.fill, initial.unticked));
  const [step, setStep] = useState<Step>("options");
  const [answer, setAnswer] = useState<ArtworkCandidates>();
  // Whether `answer` came from asking the catalogs just now; without it, a
  // `result` means the file's stored row answered.
  const [fresh, setFresh] = useState(false);
  // Per candidate index, the fields its "replace" ticks name.
  const [replace, setReplace] = useState<Record<number, string[]>>({});
  const [failure, setFailure] = useState<Failure>();
  const [applied, setApplied] = useState<{ result: ArtworkApplyResult; index: number; auto: boolean }>();
  const [runBusy, setRunBusy] = useState(false);
  const [searching, setSearching] = useState(false);
  const live = useRef(true);
  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
    };
  }, []);

  // A bulk run holds the catalogs' one limiter, so this lookup waits its
  // turn between the run's requests. Read once, when the dialog opens: no
  // polling timer, the dashboard's rule.
  useEffect(() => {
    api
      .artworkLookupStatus()
      .then((r) => live.current && setRunBusy(r.state === "running"))
      .catch(() => {});
  }, []);

  const busy = step === "looking" || step === "applying";
  const close = () => {
    if (!busy) onClose();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") close();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  // The fields apply may fill: the ticks, inside the ceiling the answer
  // reports (an admin may have narrowed it since the page loaded).
  const effectiveFill = (a?: ArtworkCandidates) =>
    FILL_ORDER.filter((f) => fill.includes(f) && (a ? a.fill.includes(f) : true));

  const apply = async (a: ArtworkCandidates, index: number, isAuto: boolean) => {
    setStep("applying");
    setFailure(undefined);
    const cand = a.candidates[index];
    try {
      const result = await api.artworkApply(
        file.id,
        applyBody(cand, effectiveFill(a), isAuto ? [] : replace[index] ?? [])
      );
      if (!live.current) return;
      setApplied({ result, index, auto: isAuto });
      setStep("done");
      onApplied(result.file);
      if (a.result) notifyArtworkResults(); // its row became applied
    } catch (e) {
      if (!live.current) return;
      setFailure(failureOf(e));
      setStep("list");
    }
  };

  const lookUp = async (askFresh: boolean) => {
    saveChoices(safeStorage(), key, { auto, unticked: untickedOf(state.fill, fill) });
    setStep("looking");
    setFailure(undefined);
    setReplace({});
    try {
      const a = await api.artworkCandidates(file.id, askFresh);
      if (!live.current) return;
      setAnswer(a);
      setApplied(undefined);
      setFresh(askFresh);
      const i = autoPickFor(a, auto);
      if (i >= 0) {
        await apply(a, i, true);
      } else {
        setStep("list");
      }
    } catch (e) {
      if (!live.current) return;
      setFailure(failureOf(e));
      setStep(answer ? "list" : "options");
    }
  };

  // A custom search adds to the list, so the indexes in use do not move, and
  // never applies by itself.
  const search = async (terms: SearchTerms) => {
    const found = await api.artworkCandidates(file.id, false, { ...terms } as Record<string, string>);
    const added = newCandidates(answer?.candidates ?? [], found.candidates);
    if (live.current) {
      setAnswer((a) => (a ? { ...a, skipped: false, candidates: [...a.candidates, ...added] } : found));
      setFailure(undefined);
      setStep("list");
    }
    const note = added.length ? `Added ${added.length} cover${added.length === 1 ? "" : "s"} at the end.` : "No new covers found.";
    return searchNote(added.length, note, found.errors);
  };

  const toggleFill = (f: ArtworkFillField, on: boolean) =>
    setFill((prev) => FILL_ORDER.filter((x) => (x === f ? on : prev.includes(x))));
  const toggleReplace = (i: number, field: string, on: boolean) =>
    setReplace((prev) => {
      const cur = prev[i] ?? [];
      return { ...prev, [i]: on ? [...cur, field] : cur.filter((x) => x !== field) };
    });

  const stored = !!answer?.result && !fresh;
  const fillNow = effectiveFill(answer);

  return (
    <div className="modal-overlay" onClick={close}>
      <div className="modal artwork-lookup" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Artwork Lookup</span>
          <div className="modal-actions">
            {step === "options" && <button onClick={() => lookUp(false)}>Look up</button>}
            {/* An auto-applied cover may be the wrong one: the list is still
                there to pick another, which replaces it (the one-file rule). */}
            {step === "done" && answer && answer.candidates.length > 1 && (
              <button onClick={() => setStep("list")}>Choose another</button>
            )}
            <button onClick={close} disabled={busy}>
              {step === "done" ? "OK" : "Cancel"}
            </button>
          </div>
        </div>
        <div className="modal-body">
          {step === "options" && (
            <>
              <label className="field">
                <span>Auto-apply</span>
                <select value={auto} onChange={(e) => setAuto(e.target.value as AutoApply)}>
                  {AUTO_APPLY_OPTIONS.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
                <span className="hint">
                  {AUTO_APPLY_OPTIONS.find((o) => o.value === auto)?.hint}
                  {auto !== "ask" && ": applied without asking. Otherwise the candidates are shown."}
                </span>
              </label>
              <div className="field">
                <span>Fill</span>
                {state.fill.length === 0 ? (
                  <span className="hint">The picture only: the server's admin allows no other fields.</span>
                ) : (
                  <div className="artwork-fill">
                    {FILL_ORDER.filter((f) => state.fill.includes(f)).map((f) => (
                      <label key={f} className="ack">
                        <input
                          type="checkbox"
                          checked={fill.includes(f)}
                          onChange={(e) => toggleFill(f, e.target.checked)}
                        />{" "}
                        {FILL_LABELS[f]}
                      </label>
                    ))}
                  </div>
                )}
                <span className="hint">
                  Album, genre and year are filled only where the file has none (or a placeholder such
                  as "Unknown Album"); a value it has is replaced only if you tick "replace" on the
                  candidate you use. The picture is always replaced.
                </span>
              </div>
              <p className="hint">
                Sends this file's artist, album and title (or its stored catalog id) to iTunes and
                MusicBrainz.
              </p>
            </>
          )}

          {runBusy && (step === "options" || step === "looking") && (
            <div className="bulk-note warn">
              {step === "looking"
                ? "Waiting for the catalog: a lookup run is in progress."
                : "A lookup run is in progress, so this lookup may wait for it: the catalogs are asked one request at a time for the whole server."}
            </div>
          )}

          {step === "looking" && <div className="empty">Asking the catalogs…</div>}
          {step === "applying" && <div className="empty">Applying…</div>}

          {failure && (
            <div className="bulk-note warn">
              {failure.message}
              {step === "options" && !searching && (
                <>
                  {" "}
                  <button className="linklike" onClick={() => setSearching(true)}>
                    Custom search
                  </button>
                </>
              )}
              {failure.lookUpAgain && (
                <>
                  {" "}
                  <button className="linklike" onClick={() => lookUp(false)}>
                    Look up again
                  </button>
                </>
              )}
            </div>
          )}

          {/* One place for both steps, so typed text survives the move from a
              failed lookup to its results. */}
          {searching && (step === "list" || step === "options") && (
            <ArtworkSearchForm
              single={!file.album || isPlaceholderAlbum(file.album)}
              artist={file.artist ?? ""}
              album={file.album ?? ""}
              title={file.title ?? ""}
              disabled={false}
              onSearch={search}
            />
          )}

          {step === "done" && applied && answer && (
            <Done answer={answer} applied={applied} />
          )}

          {step === "list" && answer && (
            <>
              <div className="artwork-answer-head">
                <span className="muted">
                  {stored
                    ? `Found ${formatElapsed(answer.result!.looked_up_at)}${stateNote(answer)}.`
                    : answer.candidates.length
                      ? auto === "ask"
                        ? "Choose a cover."
                        : "No candidate reached the auto-apply setting; choose one, or none."
                      : ""}{" "}
                  {answer.file.has_cover ? "The file has artwork now; using one replaces it." : "The file has no artwork."}
                </span>
                <button onClick={() => setSearching(!searching)} aria-expanded={searching}>
                  Custom search {searching ? "▾" : "▸"}
                </button>
                <button
                  onClick={() => {
                    setSearching(false);
                    lookUp(true);
                  }}
                >
                  Search again
                </button>
              </div>
              {answer.skipped && (
                <div className="bulk-note">
                  Nothing was sent: the file has no artist (or, without an album, no title) and no
                  stored catalog id to look up.
                </div>
              )}
              {(answer.errors ?? []).map((e, i) => (
                <div key={i} className="bulk-note warn">
                  {e}
                </div>
              ))}
              {answer.candidates.length === 0 && !answer.skipped && (
                <div className="bulk-note">No candidates were found.</div>
              )}
              <div className="artwork-cands">
                {answer.candidates.map((c, i) => {
                  const views = changeViews(c.changes, fillNow, replace[i] ?? []);
                  // This dialog's own apply wins over the stored row's.
                  const wasApplied = applied
                    ? applied.index === i
                    : answer.result?.state === "applied" && answer.result.applied === i;
                  return (
                    <div key={c.ref} className={"artwork-cand" + (wasApplied ? " applied" : "")}>
                      <div className="artwork-cover">
                        {c.thumb_url ? (
                          <img src={c.thumb_url} alt="" loading="lazy" referrerPolicy="no-referrer" />
                        ) : (
                          <span className="noimg">no preview</span>
                        )}
                      </div>
                      <div className="artwork-cand-main">
                        <div className="artwork-cand-title" title={c.album}>
                          {c.album}
                        </div>
                        <div className="muted">
                          {c.artist}
                          {c.title ? ` — ${c.title}` : ""}
                        </div>
                        <div className="muted">
                          {[KIND_LABELS[c.kind] ?? c.kind, c.year, SOURCE_LABELS[c.source] ?? c.source]
                            .filter(Boolean)
                            .join(" · ")}{" "}
                          · {c.score.toFixed(2)}
                          {c.by_id ? " · by stored id" : ""}
                          {wasApplied ? " · applied" : ""}
                        </div>
                        {views.length > 0 && (
                          <ul className="artwork-changes">
                            {views.map((v) => (
                              <li key={v.field} className={v.written ? "" : "unwritten"}>
                                {CHANGE_LABELS[v.field]}: {v.current || "—"} → {v.value}
                                {v.replaceable && (
                                  <label className="artwork-replace">
                                    <input
                                      type="checkbox"
                                      checked={(replace[i] ?? []).includes(v.field)}
                                      onChange={(e) => toggleReplace(i, v.field, e.target.checked)}
                                    />{" "}
                                    replace
                                  </label>
                                )}
                                {!fillNow.includes(fillOf(v.field)) && <span className="muted"> (not filled)</span>}
                              </li>
                            ))}
                          </ul>
                        )}
                        <button className="artwork-use" onClick={() => apply(answer, i, false)}>
                          Use this
                        </button>
                      </div>
                    </div>
                  );
                })}
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  );
}

function stateNote(a: ArtworkCandidates): string {
  switch (a.result?.state) {
    case "applied":
      return "; one was applied";
    case "skipped":
      return "; it was skipped";
    case "nothing":
      return "; nothing was found then";
    default:
      return "";
  }
}

// Done says what landed: which candidate, whether it was applied without
// asking (and at what setting), what was written, and what was kept.
function Done({
  answer,
  applied,
}: {
  answer: ArtworkCandidates;
  applied: { result: ArtworkApplyResult; index: number; auto: boolean };
}) {
  const c = answer.candidates[applied.index];
  const { wrote, kept } = applied.result;
  return (
    <div className="artwork-cand applied">
      <div className="artwork-cover">
        {c?.thumb_url ? <img src={c.thumb_url} alt="" referrerPolicy="no-referrer" /> : null}
      </div>
      <div className="artwork-cand-main">
        <div className="artwork-cand-title">{c?.album}</div>
        <div className="muted">
          {applied.auto ? "Applied without asking: it reached the auto-apply setting." : "Applied."}
        </div>
        <div className="bulk-note">{wroteSentence(wrote)}</div>
        {kept.length > 0 && (
          <div className="bulk-note">
            Kept the file's own {kept.map((k) => (k === "date" ? "year" : k)).join(", ")} (tick "replace"
            on a candidate to overwrite).
          </div>
        )}
      </div>
    </div>
  );
}

// safeStorage is localStorage, or nothing where reading it throws (blocked
// storage, a private window in some browsers): the dialog then simply
// starts from its defaults.
function safeStorage(): Storage | undefined {
  try {
    return window.localStorage;
  } catch {
    return undefined;
  }
}
