import { useEffect, useState } from "react";
import { api, Selector, SetDateItem, SetDateResult, SetDateSummary } from "./api";

// Human-readable labels for the machine status codes the server returns
// for a file that will not change.
const STATUS_LABELS: Record<string, string> = {
  unchanged: "already set to the file time",
  blocked: "cannot be written",
};

const statusLabel = (it: SetDateItem) =>
  it.reason ? it.reason : STATUS_LABELS[it.status] ?? it.status;

// SetDateModal previews the date each selected file would take from its
// own modification time, then (on confirm) writes it into the "planned"
// files and updates their stored dates. It reuses the two-step
// summary→apply flow of the organize modal.
export function SetDateModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: (changedAny: boolean) => void;
}) {
  const [summary, setSummary] = useState<SetDateSummary>();
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<SetDateResult>();

  useEffect(() => {
    api
      .setDateSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  // Once dates have been written, dismissing must refresh (onDone) rather
  // than discard; before that it just closes.
  const dismiss = () => (result ? onDone(result.updated > 0) : onClose());

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const run = async () => {
    setRunning(true);
    setError("");
    try {
      const res = await api.setDate(selector);
      console.info("set-date result", res);
      if (res.failed.length > 0) {
        setResult(res);
      } else {
        onDone(res.updated > 0);
      }
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setRunning(false);
    }
  };

  const planned = summary?.planned ?? 0;
  const items = summary?.items ?? [];

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {result ? "Set date — some files failed" : "Set date from file time"}
          </span>
          <div className="modal-actions">
            {!result && (
              <button onClick={run} disabled={running || !summary || planned === 0}>
                {running ? "Setting…" : `Set date on ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {result && <button onClick={() => onDone(result.updated > 0)}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <SetDateOutcome result={result} />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {planned > 0
                ? `${planned} of ${summary.count} selected file(s) will get a date from their file's modification time.`
                : `None of the ${summary.count} selected file(s) will change — see the reasons below.`}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the change is rejected.)"}
            </div>
            <ul className="batch-list organize-list">
              {items.map((it) => (
                <li key={it.id} className={it.status === "planned" ? "" : "muted"}>
                  <span className="path-dim">{it.path}</span>
                  {it.status === "planned" ? (
                    <>
                      {" — "}
                      <span>{it.current || "(none)"}</span>
                      {" → "}
                      <span>{it.next}</span>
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

function SetDateOutcome({ result }: { result: SetDateResult }) {
  return (
    <div className="edit-form">
      <div className="bulk-note">
        Set the date on <b>{result.updated}</b> of {result.requested} file(s).
      </div>
      {result.skipped.length > 0 && (
        <details>
          <summary>{result.skipped.length} skipped</summary>
          <ul className="batch-list">
            {result.skipped.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> —{" "}
                {STATUS_LABELS[s.reason] ?? s.reason}
              </li>
            ))}
          </ul>
        </details>
      )}
      {result.failed.length > 0 && (
        <details open>
          <summary>{result.failed.length} failed</summary>
          <ul className="batch-list">
            {result.failed.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> — {s.reason}
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}
