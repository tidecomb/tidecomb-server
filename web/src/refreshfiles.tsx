import { useEffect, useState } from "react";
import { api, RefreshItem, RefreshResult, RefreshSummary, Selector } from "./api";

// Human-readable labels for the machine status codes the server returns
// for a file that will not be re-read.
const STATUS_LABELS: Record<string, string> = {
  blocked: "cannot be re-read",
};

const statusLabel = (it: RefreshItem) =>
  it.reason ? it.reason : STATUS_LABELS[it.status] ?? it.status;

// RefreshModal previews which selected files would be re-read from disk,
// then (on confirm) re-extracts their metadata — for the case a scan's own
// witness cannot help with: a file manually replaced or repaired (e.g.
// restored from a backup after being flagged incomplete) with its
// modification time and size preserved, which an ordinary scan would never
// notice changed. Same two-step summary→apply flow as the other bulk
// actions.
export function RefreshModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: (changedAny: boolean) => void;
}) {
  const [summary, setSummary] = useState<RefreshSummary>();
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<RefreshResult>();

  useEffect(() => {
    api
      .refreshSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  // Once files have been re-read, dismissing must refresh (onDone) rather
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
      const res = await api.refresh(selector);
      console.info("refresh result", res);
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
            {result ? "Refresh metadata — some files failed" : "Refresh metadata from file"}
          </span>
          <div className="modal-actions">
            {!result && (
              <button onClick={run} disabled={running || !summary || planned === 0}>
                {running ? "Refreshing…" : `Refresh ${planned} file${planned === 1 ? "" : "s"}`}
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
          <RefreshOutcome result={result} />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {planned > 0
                ? `${planned} of ${summary.count} selected file(s) will be re-read from disk.`
                : `None of the ${summary.count} selected file(s) can be re-read — see the reasons below.`}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the change is rejected.)"}
            </div>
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

function RefreshOutcome({ result }: { result: RefreshResult }) {
  return (
    <div className="edit-form">
      <div className="bulk-note">
        Refreshed <b>{result.updated}</b> of {result.requested} file(s).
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
