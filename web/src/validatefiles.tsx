import { useEffect, useState } from "react";
import { api, formatSize, RefreshItem, RefreshSummary, Selector, ValidateResult } from "./api";

const statusLabel = (it: RefreshItem) =>
  it.reason ? it.reason : it.status === "blocked" ? "cannot be validated" : it.status;

// ValidateModal is the library page's "Check files for damage…" for a
// selection: files whose content changed since they were indexed are re-read
// from disk, the rest are checked for truncation. Same two-step
// summary→apply flow as Refresh, except the result is always shown — what
// the check found is the point, even when nothing failed.
export function ValidateModal({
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
  const [result, setResult] = useState<ValidateResult>();

  useEffect(() => {
    api
      .validateSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  const dismiss = () => (result ? onDone(result.changed > 0) : onClose());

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
      setResult(await api.validate(selector));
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
          <span className="modal-title">Validate (check for damage)</span>
          <div className="modal-actions">
            {!result && (
              <button onClick={run} disabled={running || !summary || planned === 0}>
                {running ? "Checking…" : `Check ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {result && <button onClick={dismiss}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <ValidateOutcome result={result} />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {planned > 0
                ? `Reads part of ${planned === 1 ? "this file" : `each of ${planned} files`} to find ` +
                  "damaged or incomplete media and edits made outside the app. A file whose " +
                  "content changed has its metadata re-read from disk — which replaces the " +
                  "tags the library recorded with the file's own."
                : `None of the ${summary.count} selected file(s) can be validated — see the reasons below.`}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the check is rejected.)"}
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

// formatLoss renders lost playing time: "0.4 s", "8.8 s", "4 min 40 s".
function formatLoss(s: number): string {
  if (s < 60) return `${s.toFixed(1)} s`;
  const m = Math.floor(s / 60);
  return `${m} min ${Math.floor(s - m * 60)} s`;
}

function ValidateOutcome({ result }: { result: ValidateResult }) {
  const damaged = result.incomplete.length;
  const replaying = (result.edit_list_replays ?? []).length;
  const stray = result.trailing_data ?? [];
  return (
    <div className="edit-form">
      <div className="bulk-note">
        Checked {result.requested} file(s): <b>{result.unchanged}</b> unchanged,{" "}
        <b>{result.changed}</b> changed on disk and re-read
        {damaged > 0 && (
          <>
            , <b>{damaged}</b> incomplete
          </>
        )}
        {replaying + stray.length > 0 && (
          <>
            , <b>{replaying + stray.length}</b> need repair
          </>
        )}
        {damaged === 0 && replaying === 0 && stray.length === 0 ? ". No damage found." : "."}
      </div>
      {damaged > 0 && (
        <details open>
          <summary>{damaged} incomplete</summary>
          <div className="bulk-note">
            These were cut short, and the missing end is gone. <b>Repair file…</b> ends each one
            cleanly at what is there; only a backup brings back the rest.
          </div>
          <ul className="batch-list">
            {result.incomplete.map((f) => (
              <li key={f.id}>
                <a className="path-dim" href={`#/file/${f.id}`}>
                  {f.path}
                </a>{" "}
                —{" "}
                {f.missing_seconds && f.missing_seconds >= 0.05
                  ? `the last ${formatLoss(f.missing_seconds)} are missing`
                  : `missing ${formatSize(f.missing)} its container declares`}
              </li>
            ))}
          </ul>
        </details>
      )}
      {(result.edit_list_replays ?? []).length > 0 && (
        <details open>
          <summary>{result.edit_list_replays.length} with an edit list that replays media</summary>
          <div className="bulk-note">
            These play (and would encode) longer than they really are. Open each file and use{" "}
            <b>Repair file…</b> — nothing is re-encoded.
          </div>
          <ul className="batch-list">
            {result.edit_list_replays.map((f) => (
              <li key={f.id}>
                <a className="path-dim" href={`#/file/${f.id}`}>
                  {f.path}
                </a>
              </li>
            ))}
          </ul>
        </details>
      )}
      {stray.length > 0 && (
        <details open>
          <summary>{stray.length} with stray data after the media</summary>
          <div className="bulk-note">
            Another program left a few bytes after the end of these files. Nothing is missing, but
            the stray data blocks some edits. <b>Repair file…</b> removes it.
          </div>
          <ul className="batch-list">
            {stray.map((f) => (
              <li key={f.id}>
                <a className="path-dim" href={`#/file/${f.id}`}>
                  {f.path}
                </a>{" "}
                — {formatSize(f.bytes)}
              </li>
            ))}
          </ul>
        </details>
      )}
      {result.skipped.length > 0 && (
        <details>
          <summary>{result.skipped.length} skipped</summary>
          <ul className="batch-list">
            {result.skipped.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> — {s.reason}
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
