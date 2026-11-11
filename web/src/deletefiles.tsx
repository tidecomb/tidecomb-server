import { useEffect, useState } from "react";
import { api, DeleteItem, DeleteResult, DeleteSummary, formatSize, Selector } from "./api";
import { BatchOutcome } from "./components";

// Human-readable labels for the machine status codes the server returns
// for a file it will not delete.
const STATUS_LABELS: Record<string, string> = {
  no_access: "no write access",
  offline: "library is offline",
  not_writable: "library is read-only",
  already_trashed: "already in the trash",
  error: "could not be resolved",
};

const statusLabel = (it: DeleteItem) =>
  it.status === "error" && it.reason ? it.reason : STATUS_LABELS[it.status] ?? it.status;

// DeleteModal previews which of the selected files can be deleted, then
// (on confirm) moves the "planned" ones into their library's trash and
// purges their records.
//
// The confirmation carries the count on purpose: the server applies no
// guard to a "select all matching" query beyond the 2000-file cap, so this
// modal is the only thing standing between a broad filter and a bulk
// delete. A query-mode selection additionally requires an explicit
// acknowledgement, because those files were never listed on screen.
export function DeleteModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: (result: DeleteResult) => void;
}) {
  const [summary, setSummary] = useState<DeleteSummary>();
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<DeleteResult>();
  const [acknowledged, setAcknowledged] = useState(false);

  useEffect(() => {
    api
      .deleteSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  // Once files are gone, dismissing must refresh (onDone) rather than
  // discard; before that it just closes.
  const dismiss = () => (result ? onDone(result) : onClose());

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
      const res = await api.deleteFiles(selector);
      console.info("delete result", res);
      if (res.failed.length > 0) {
        setResult(res);
      } else {
        onDone(res);
      }
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setRunning(false);
    }
  };

  const planned = summary?.planned ?? 0;
  const items = summary?.items ?? [];
  // A query selection is files the user never saw listed, so the count
  // alone is not informed consent.
  const needsAck = !!selector.query;
  const capped = summary?.capped ?? false;
  const blocked = running || !summary || planned === 0 || capped || (needsAck && !acknowledged);

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {result ? "Delete — some files failed" : "Delete selected files"}
          </span>
          <div className="modal-actions">
            {!result && (
              <button className="danger" onClick={run} disabled={blocked}>
                {running ? "Deleting…" : `Delete ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {result && <button onClick={() => onDone(result)}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <BatchOutcome
            verb="Deleted"
            count={result.deleted}
            requested={result.requested}
            skipped={result.skipped}
            failed={result.failed}
            labels={STATUS_LABELS}
          />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            {capped ? (
              // The summary of an oversized selection shows a plausible
              // plan the apply would refuse, so do not offer the button.
              <div className="bulk-note danger">
                Selection too large — narrow the filter. Delete acts on at most{" "}
                {summary.count} files at a time.
              </div>
            ) : (
              <div className="bulk-note danger">
                {planned > 0 ? (
                  <>
                    <b>{planned}</b> of {summary.count} selected file(s) ({formatSize(summary.bytes)}
                    ) will be moved to their library's trash (<code>.mm-trash/</code>) and
                    removed from the index and from any collections. The trash sits inside each
                    library, so this does not free disk space until you empty it from the Trash
                    section of Settings &gt; Libraries.
                  </>
                ) : (
                  `None of the ${summary.count} selected file(s) can be deleted — see the reasons below.`
                )}
              </div>
            )}
            {needsAck && !capped && planned > 0 && (
              <label className="ack">
                <input
                  type="checkbox"
                  checked={acknowledged}
                  onChange={(e) => setAcknowledged(e.target.checked)}
                />{" "}
                I understand that {planned} file{planned === 1 ? "" : "s"} matching the current
                filter will be deleted.
              </label>
            )}
            <ul className="batch-list organize-list">
              {items.map((it) => (
                <li key={it.id} className={it.status === "planned" ? "" : "muted"}>
                  <span className="path-dim">{it.path}</span>
                  {it.status === "planned" ? (
                    it.missing ? (
                      <> — already missing; the record will be removed</>
                    ) : null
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
