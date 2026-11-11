import { useEffect, useRef, useState } from "react";
import {
  api,
  ConvertItem,
  ConvertJob,
  ConvertResult,
  ConvertSummary,
  formatSize,
  PhotoFormat,
  Selector,
} from "./api";
import { BatchOutcome, JobQueueHint } from "./components";

// Human-readable labels for the machine status codes the server returns
// for a file it will not convert.
const STATUS_LABELS: Record<string, string> = {
  already_target: "already in this format",
  not_photo: "not a photo",
  dest_exists: "a file with the target name already exists",
  no_backend: "no photo converter installed on the server",
  no_access: "no write access",
  offline: "library is offline",
  not_writable: "library is read-only",
  error: "could not be resolved",
};

const statusLabel = (it: ConvertItem) =>
  it.reason ? it.reason : (STATUS_LABELS[it.status] ?? it.status);

export const FORMAT_LABELS: Record<PhotoFormat, string> = {
  heic: "HEIC",
  jpeg: "JPEG",
};

// Quality presets. A raw 1–100 number field invites fiddling with a value
// almost nobody can predict the effect of; three named points cover the
// actual decision, which is how much of the original to keep.
//
// The sizes are what these produced on an 18 MP Canon CR2 of a duck on
// water — sharp feather detail against a smooth gradient, which is the
// content that actually separates these settings. They are a sense of
// scale, not a promise: a noisy or highly textured photo costs several
// times more. See TC-0162.
const QUALITY_PRESETS: { value: number; label: string }[] = [
  { value: 92, label: "High — keeps the most detail (~3 MB)" },
  { value: 85, label: "Medium — recommended (~1.7 MB)" },
  { value: 75, label: "Low — smallest files (~0.2 MB)" },
];

// How often to ask the server how the pass is going. Files take seconds
// each, so a second between polls is responsive without being chatty.
const POLL_MS = 1000;

// ConvertModal previews what each selected photo would convert to, then
// (on confirm) starts the conversion and follows it to completion.
//
// Unlike every other bulk action this one is **detached**: a RAW develop is
// seconds per file, so the apply returns a job and the outcome arrives by
// polling. The modal stays open for the duration and shows progress —
// closing it does not stop the pass, it only stops watching.
//
// It is also the only lossy action in the app: the original is re-encoded,
// not moved or retagged. That is why the plan is shown before anything
// runs, why files already in the target format are refused rather than
// re-encoded, and why the wording says where the originals go.
export function ConvertModal({
  selector,
  format,
  onClose,
  onDone,
}: {
  selector: Selector;
  format: PhotoFormat;
  onClose: () => void;
  onDone: (convertedAny: boolean) => void;
}) {
  const [summary, setSummary] = useState<ConvertSummary>();
  const [quality, setQuality] = useState(85);
  const [error, setError] = useState("");
  const [job, setJob] = useState<ConvertJob>();
  const [result, setResult] = useState<ConvertResult>();
  const polling = useRef<number>();

  useEffect(() => {
    api
      .convertSummary(selector, format)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector, format]);

  // Stop polling when the modal goes away, so a closed dialog does not keep
  // requesting on a page the user has moved on from.
  useEffect(() => () => window.clearInterval(polling.current), []);

  // Once files have been converted, dismissing must refresh (onDone) rather
  // than discard; before that it just closes.
  const dismiss = () => (result ? onDone(result.converted > 0) : onClose());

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
      setJob(await api.convert(selector, format, quality));
    } catch (e) {
      setError(String((e as Error).message ?? e));
      return;
    }
    polling.current = window.setInterval(async () => {
      try {
        const j = await api.convertStatus();
        setJob(j);
        if (j.state !== "running") {
          window.clearInterval(polling.current);
          // A pass that never started work still ends: fall back to an
          // empty tally so the outcome view always has something to show.
          setResult(
            j.result ?? { requested: 0, converted: 0, skipped: [], failed: [] },
          );
          if (j.error) setError(j.error);
        }
      } catch (e) {
        window.clearInterval(polling.current);
        setError(String((e as Error).message ?? e));
      }
    }, POLL_MS);
  };

  const planned = summary?.planned ?? 0;
  const items = summary?.items ?? [];
  const running = !!job && !result;
  const label = FORMAT_LABELS[format];

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {result ? `Convert to ${label} — finished` : `Convert to ${label}`}
          </span>
          <div className="modal-actions">
            {!result && (
              <button
                onClick={run}
                disabled={running || !summary || planned === 0}
              >
                {running
                  ? `Converting ${job?.done ?? 0} of ${job?.total ?? planned}…`
                  : `Convert ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {result && (
              <button onClick={() => onDone(result.converted > 0)}>Done</button>
            )}
            <button
              className="modal-close"
              onClick={dismiss}
              aria-label="Close"
            >
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <BatchOutcome
            verb="Converted"
            count={result.converted}
            requested={result.requested}
            skipped={result.skipped}
            failed={result.failed}
            labels={STATUS_LABELS}
          >
            {" "}
            The originals are in the library's trash — empty it to reclaim the
            space.
          </BatchOutcome>
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {planned > 0 ? (
                <>
                  {planned} of {summary.count} selected file(s),{" "}
                  {formatSize(summary.bytes)} today, will be re-encoded to{" "}
                  {label}. Each original moves to the library's trash, keeping
                  its place in any collection. <b>This is lossy</b> — the new
                  file is a fresh encode, not a copy.
                </>
              ) : (
                `None of the ${summary.count} selected file(s) can be converted — see the reasons below.`
              )}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the change is rejected.)"}
            </div>
            <label className="edit-field">
              <span>Quality</span>
              <select
                value={quality}
                disabled={running}
                onChange={(e) => setQuality(Number(e.target.value))}
              >
                {QUALITY_PRESETS.map((q) => (
                  <option key={q.value} value={q.value}>
                    {q.label}
                  </option>
                ))}
              </select>
            </label>
            {summary.backend && (
              <div className="bulk-note muted">Encoder: {summary.backend}</div>
            )}
            {running && <JobQueueHint />}
            <ul className="batch-list organize-list">
              {items.map((it) => (
                <li
                  key={it.id}
                  className={it.status === "planned" ? "" : "muted"}
                >
                  <span className="path-dim">{it.path}</span>
                  {it.status === "planned" ? (
                    <>
                      {" → "}
                      <span>{it.to}</span>
                    </>
                  ) : (
                    <> — {statusLabel(it)}</>
                  )}
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </div>
  );
}
