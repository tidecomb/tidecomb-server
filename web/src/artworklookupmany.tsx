// "Artwork Lookup…" for many files (TC-0228 stage 7): the selection bar's
// entry when more than one file is selected (one file opens the stage 6
// dialog instead; routeLookup decides). Options (Auto-apply, default Exact
// for many; Fill; "Look these up again", off), then the summary from POST
// /api/artwork/lookups/summary (how many will be looked up, what is left
// out and why, the time estimate), then Start. The run applies at the
// chosen tier as it goes; its progress is the Job Queue's `artwork` row,
// watched here while the dialog stays open. The last screen says how it
// ended (a stop reads as a stop, never as a plain success). Review, there
// and while running, closes the dialog and opens Tools › Album art filtered
// to the run, on the tab that has its results (resultsTab), with a way back to the view it was started from.
//
// Only tracks with no artwork are looked up: replacing art in bulk is not
// offered in v1 (Revision §2, open question Q3).
import { useEffect, useRef, useState } from "react";
import {
  api,
  ArtworkFillField,
  ArtworkLookupState,
  ArtworkLookupSummary,
  ArtworkRun,
  Selector,
} from "./api";
import {
  albumArtHash,
  AUTO_APPLY_OPTIONS,
  AutoApply,
  choicesKey,
  DEFAULT_MANY,
  FILL_LABELS,
  FILL_ORDER,
  formatEstimate,
  leftOut,
  loadChoices,
  lookedUpRoute,
  resultsTab,
  runOutcome,
  saveChoices,
  tickedFill,
  untickedOf,
} from "./artworklookup";
import { notifyArtworkResults, watchArtworkRun } from "./artworklookupdialog";
import { JobQueueHint } from "./components";
import { Progress } from "./setup";

// The house cadence for "poll a status GET while something is running".
const POLL_MS = 1000;

function safeStorage(): Storage | undefined {
  try {
    return window.localStorage;
  } catch {
    return undefined;
  }
}

export function ArtworkLookupManyDialog({
  selector,
  state,
  username,
  onClose,
  onDone,
}: {
  selector: Selector;
  state: ArtworkLookupState;
  username?: string;
  onClose: () => void;
  // After a run finished while watched: the caller re-reads its list (the
  // applied tracks now have artwork).
  onDone: () => void;
}) {
  const key = choicesKey("many", username);
  const [initial] = useState(() => loadChoices(safeStorage(), key, DEFAULT_MANY));
  const [auto, setAuto] = useState<AutoApply>(initial.auto);
  const [fill, setFill] = useState<ArtworkFillField[]>(() => tickedFill(state.fill, initial.unticked));
  const [again, setAgain] = useState(false);
  const [summary, setSummary] = useState<ArtworkLookupSummary>();
  const [summaryError, setSummaryError] = useState("");
  const [error, setError] = useState("");
  const [run, setRun] = useState<ArtworkRun>();
  const [finished, setFinished] = useState<ArtworkRun>();
  const [starting, setStarting] = useState(false);
  // The wire does not tell a cancelled run from a finished one, so a Stop
  // pressed here is remembered to say so.
  const [stopAsked, setStopAsked] = useState(false);
  const polling = useRef<number>();
  const live = useRef(true);
  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
      window.clearInterval(polling.current);
    };
  }, []);

  const body = () => ({
    selector,
    accept: auto,
    fill: FILL_ORDER.filter((f) => fill.includes(f) && state.fill.includes(f)),
    again,
  });

  // The summary depends only on the selection and "again" (the tier and
  // fill change what is applied, not what is looked up).
  useEffect(() => {
    let ok = true;
    setSummary(undefined);
    setSummaryError("");
    api
      .artworkLookupSummary({ selector, accept: "exact", fill: [], again })
      .then((s) => ok && setSummary(s))
      .catch((e) => ok && setSummaryError(String((e as Error).message ?? e)));
    return () => {
      ok = false;
    };
  }, [selector, again]);

  const running = !!run && !finished;
  const dismiss = () => {
    if (finished) return onDone();
    if (run) watchArtworkRun(run.run);
    onClose();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const poll = (runId?: string) => {
    polling.current = window.setInterval(async () => {
      try {
        const j = await api.artworkLookupStatus();
        if (!live.current) return;
        // Idle with nothing (a run this caller cannot see, or a restart):
        // stop watching; the Job Queue's Recent list has the outcome.
        if (j.state !== "running" || (runId && j.run && j.run !== runId)) {
          window.clearInterval(polling.current);
          setFinished(j.run === runId || !runId ? j : { state: "idle" });
          notifyArtworkResults();
          return;
        }
        setRun(j);
      } catch (e) {
        window.clearInterval(polling.current);
        if (live.current) setError(String((e as Error).message ?? e));
      }
    }, POLL_MS);
  };

  const start = async () => {
    saveChoices(safeStorage(), key, { auto, unticked: untickedOf(state.fill, fill) });
    setError("");
    setStarting(true);
    try {
      const j = await api.artworkLookupStart(body());
      if (!live.current) return;
      setRun(j);
      poll(j.run);
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setStarting(false);
    }
  };

  const cancel = async () => {
    if (!confirm("Stop the lookup run? Everything applied so far stays applied.")) return;
    setStopAsked(true);
    try {
      await api.artworkLookupCancel();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  // The dialog closes first: the browse view's copy outlives a route
  // change, and would sit on top of the page it just opened.
  const review = (to: Parameters<typeof albumArtHash>[0]) => {
    const from = window.location.hash || "#/";
    dismiss();
    window.location.hash = albumArtHash({ ...to, from });
  };

  const toggleFill = (f: ArtworkFillField, on: boolean) =>
    setFill((prev) => FILL_ORDER.filter((x) => (x === f ? on : prev.includes(x))));

  const files = summary?.files ?? 0;
  const lookedUp = summary?.looked_up_rows ?? [];
  const omitted = summary ? leftOut(summary, state.keep_days, lookedUp) : [];
  const runId = finished?.run ?? run?.run;
  const tab = resultsTab(finished ? finished.result : run?.result);

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal artwork-lookup" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">{finished ? "Artwork Lookup — finished" : "Artwork Lookup"}</span>
          <div className="modal-actions">
            {!run && (
              <button onClick={start} disabled={!summary || files === 0 || starting}>
                {starting ? "Starting…" : `Start (${files} file${files === 1 ? "" : "s"})`}
              </button>
            )}
            {running && <button onClick={() => void cancel()}>Stop</button>}
            {runId && tab && (finished || running) && (
              <button onClick={() => review({ run: runId, state: tab })}>Review</button>
            )}
            {!run && lookedUp.length > 0 && (
              <button onClick={() => review(lookedUpRoute(lookedUp))}>Review</button>
            )}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>
        <div className="modal-body">
          {error && <div className="bulk-note warn">{error}</div>}

          {!run && (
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
                  {auto === "ask"
                    ? ": nothing is applied; every result waits on the Album art page."
                    : ": applied as the run goes. The rest wait on the Album art page."}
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
                  Only where a track has none (or a placeholder such as "Unknown Album"); a run never
                  replaces a value a track has.
                </span>
              </div>
              <label className="ack">
                <input type="checkbox" checked={again} onChange={(e) => setAgain(e.target.checked)} /> Look
                these up again
                <span className="hint">
                  {" "}
                  (tracks looked up in the last {state.keep_days} day{state.keep_days === 1 ? "" : "s"} are
                  otherwise left out; their results are on the Album art page)
                </span>
              </label>

              <div className="bulk-note">
                {summaryError ? (
                  summaryError
                ) : !summary ? (
                  "Counting…"
                ) : files === 0 ? (
                  "Nothing to look up in this selection."
                ) : (
                  <>
                    Looks up <b>{files}</b> track{files === 1 ? "" : "s"} without artwork in{" "}
                    {summary.groups} lookup{summary.groups === 1 ? "" : "s"} ({summary.groups - summary.singles}{" "}
                    album{summary.groups - summary.singles === 1 ? "" : "s"}, {summary.singles} single
                    {summary.singles === 1 ? "" : "s"}): {formatEstimate(summary.estimate_seconds)}. The catalogs
                    allow about 20 lookups a minute.
                  </>
                )}
              </div>
              {omitted.length > 0 && (
                <div className="bulk-note muted">
                  Left out of the {summary?.selected} selected:
                  <ul className="batch-list">
                    {omitted.map((l) => (
                      <li key={l}>{l}</li>
                    ))}
                  </ul>
                </div>
              )}
              <p className="hint">
                Sends each track's artist and album, or artist and title (or a stored catalog id), to iTunes
                and MusicBrainz.
              </p>
            </>
          )}

          {running && run && (
            <>
              <Progress
                done={run.done ?? 0}
                total={run.total ?? 0}
                renderLabel={(d, t, pct) =>
                  `${pct}% — ${d} of ${t} lookups` +
                  (run.estimate_seconds ? ` · ${formatEstimate(run.estimate_seconds)} left` : "")
                }
              />
              <JobQueueHint />
            </>
          )}

          {finished && <RunDone run={finished} cancelled={stopAsked} />}
          {runId && tab && (finished || running) && (
            <p className="hint">
              <b>Review</b> shows what was applied, what waits for a choice, and what found nothing. It is
              also under Tools › Album art.
            </p>
          )}
        </div>
      </div>
    </div>
  );
}

function RunDone({ run, cancelled }: { run: ArtworkRun; cancelled: boolean }) {
  if (!run.result) {
    return <div className="bulk-note">The run finished; its outcome is in the Job Queue's Recent list.</div>;
  }
  const o = runOutcome(run.result, run.error ? "failed" : cancelled ? "cancelled" : "completed", run.error);
  return (
    <div className={"bulk-note" + (o.warn ? " warn" : "")}>
      {o.headline}
      {(run.result.stopped || run.error || cancelled) && (
        <div>
          {run.result.applied_files} file{run.result.applied_files === 1 ? "" : "s"} applied before it stopped;
          the "needs thumbnail" filter shows what is left.
        </div>
      )}
    </div>
  );
}
