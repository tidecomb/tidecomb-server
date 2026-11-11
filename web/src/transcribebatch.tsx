import { useEffect, useRef, useState } from "react";
import {
  api,
  Selector,
  TranscribeBatchItem,
  TranscribeBatchJob,
  TranscribeBatchResult,
  TranscribeBatchSummary,
} from "./api";
import { BatchOutcome, JobQueueHint } from "./components";

// Human-readable labels for the machine status codes the server returns
// for a file it will not transcribe.
const STATUS_LABELS: Record<string, string> = {
  not_supported: "not an MP4-family file — convert it first",
  no_backend: "speech-to-text is not available on this server",
  no_access: "no write access",
  offline: "library is offline",
  not_writable: "library is read-only",
  error: "could not be resolved",
};

const statusLabel = (it: TranscribeBatchItem) =>
  it.reason ? it.reason : (STATUS_LABELS[it.status] ?? it.status);

// How often to ask the server how the pass is going — same interval as
// convertfiles.tsx and transcribe.tsx.
const POLL_MS = 1000;

// TranscribeBatchModal previews and runs a serial speech-to-text pass over
// a selection: convertfiles.tsx's summary→start→poll shape, with a Cancel
// button (transcribe.tsx's single-file modal has one too, for the same
// reason — a pass over many files can run far longer than anyone wants to
// sit and watch).
//
// It is deliberately **not** mutually exclusive with the single-file
// action: the batch pass runs at a lower priority server-side
// (internal/nice.BatchLevel), so transcribing one urgent file from its own
// detail page works normally while a pass is chugging through a selection
// in the background — closing this dialog does not stop the pass, only
// stops watching it, the same policy every other detached action here
// takes.
export function TranscribeBatchModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: (transcribedAny: boolean) => void;
}) {
  const [summary, setSummary] = useState<TranscribeBatchSummary>();
  const [error, setError] = useState("");
  const [job, setJob] = useState<TranscribeBatchJob>();
  const [result, setResult] = useState<TranscribeBatchResult>();
  const polling = useRef<number>();

  useEffect(() => {
    api
      .transcribeBatchSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  useEffect(() => () => window.clearInterval(polling.current), []);

  const dismiss = () => (result ? onDone(result.transcribed > 0) : onClose());

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const run = async () => {
    setError("");
    try {
      setJob(await api.transcribeBatch(selector));
    } catch (e) {
      setError(String((e as Error).message ?? e));
      return;
    }
    polling.current = window.setInterval(async () => {
      try {
        const j = await api.transcribeBatchStatus();
        setJob(j);
        if (j.state !== "running") {
          window.clearInterval(polling.current);
          setResult(
            j.result ?? { requested: 0, transcribed: 0, skipped: [], failed: [] },
          );
          if (j.error) setError(j.error);
        }
      } catch (e) {
        window.clearInterval(polling.current);
        setError(String((e as Error).message ?? e));
      }
    }, POLL_MS);
  };

  const cancel = async () => {
    try {
      setJob(await api.transcribeBatchCancel());
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  const planned = summary?.planned ?? 0;
  const items = summary?.items ?? [];
  const running = !!job && !result;
  const currentPath = job?.current_file
    ? items.find((it) => it.id === job.current_file)?.path
    : undefined;

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {result ? "Transcribe speech to text — finished" : "Transcribe speech to text"}
          </span>
          <div className="modal-actions">
            {!result && !running && (
              <button onClick={run} disabled={!summary || planned === 0 || !summary.ready}>
                {`Transcribe ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {running && (
              <>
                <button disabled>
                  {`Transcribing ${job?.done ?? 0} of ${job?.total ?? planned}…`}
                </button>
                <button onClick={() => void cancel()}>Cancel</button>
              </>
            )}
            {result && <button onClick={() => onDone(result.transcribed > 0)}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <BatchOutcome
            verb="Transcribed"
            count={result.transcribed}
            requested={result.requested}
            skipped={result.skipped}
            failed={result.failed}
            labels={STATUS_LABELS}
          >
            {" "}
            Each file was rewritten in place with a subtitle track.
          </BatchOutcome>
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {!summary.ready ? (
                "Speech-to-text is not available on this server — install a model from Settings > Setup."
              ) : planned > 0 ? (
                <>
                  {planned} of {summary.count} selected file(s) will be transcribed, one at a
                  time. This rewrites each file in place and runs at a lower priority than
                  transcribing a single file from its own page, so it will not compete with
                  one you start interactively — it can take anywhere from minutes to hours
                  depending on the selection, and closing this dialog does not stop it.
                </>
              ) : (
                `None of the ${summary.count} selected file(s) can be transcribed — see the reasons below.`
              )}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the change is rejected.)"}
            </div>
            {running && (
              <div className="bulk-note muted">
                {`Now transcribing: ${currentPath ?? "…"}`}
              </div>
            )}
            {running && <JobQueueHint />}
            <ul className="batch-list organize-list">
              {items.map((it) => (
                <li key={it.id} className={it.status === "planned" ? "" : "muted"}>
                  <span className="path-dim">{it.path}</span>
                  {it.status !== "planned" && <> — {statusLabel(it)}</>}
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </div>
  );
}
