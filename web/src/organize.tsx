import { useEffect, useState } from "react";
import { api, OrganizeMove, OrganizeResult, OrganizeSummary, Selector } from "./api";
import { BatchOutcome } from "./components";

// Human-readable labels for the machine status codes the server returns
// for a file that will not move.
const STATUS_LABELS: Record<string, string> = {
  already_in_place: "already in place",
  to_inbox: "set aside in the inbox — its metadata cannot say where it belongs",
  dest_exists: "a different file is already there",
  no_structure: "library has no structure template",
  no_access: "no write access",
  offline: "library is offline",
  not_writable: "library is read-only",
  error: "could not compute a destination",
};

const statusLabel = (m: OrganizeMove) =>
  m.status === "error" && m.reason ? m.reason : STATUS_LABELS[m.status] ?? m.status;

// OrganizeModal previews where the selected files would move under their
// library's structure template, then (on confirm) moves the "planned"
// ones on disk and updates their stored paths. It reuses the two-step
// summary→apply flow of the bulk-edit modal.
export function OrganizeModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: (movedAny: boolean) => void;
}) {
  const [summary, setSummary] = useState<OrganizeSummary>();
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<OrganizeResult>();

  useEffect(() => {
    api
      .organizeSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  // Once files have moved, dismissing must refresh (onDone) rather than
  // discard; before that it just closes.
  const dismiss = () => (result ? onDone(result.moved > 0) : onClose());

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
      const res = await api.organize(selector);
      console.info("organize result", res);
      if (res.failed.length > 0) {
        setResult(res);
      } else {
        onDone(res.moved > 0);
      }
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setRunning(false);
    }
  };

  const planned = summary?.planned ?? 0;
  const moves = summary?.moves ?? [];
  // Files heading for the inbox are counted apart from the rest. They are
  // real moves and are applied with them, but "set aside because we cannot
  // tell where it goes" is a different thing to approve than "filed where
  // the template says" — and on a library that has never been organized it
  // can be most of the selection.
  const toInbox = moves.filter((m) => m.status === "to_inbox").length;
  const isMove = (status: string) => status === "planned" || status === "to_inbox";

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {result ? "Organize — some files failed" : "Organize selected files"}
          </span>
          <div className="modal-actions">
            {!result && (
              <button onClick={run} disabled={running || !summary || planned === 0}>
                {running ? "Moving…" : `Move ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {result && <button onClick={() => onDone(result.moved > 0)}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <BatchOutcome
            verb="Moved"
            count={result.moved}
            requested={result.requested}
            skipped={result.skipped}
            failed={result.failed}
            labels={STATUS_LABELS}
          />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {planned > 0
                ? `${planned} of ${summary.count} selected file(s) will move into their library layout. Only the fields you have tagged are used.`
                : `None of the ${summary.count} selected file(s) can move — see the reasons below.`}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the move is rejected.)"}
            </div>
            {toInbox > 0 && (
              <div className="bulk-note warn">
                {toInbox} of them {toInbox === 1 ? "has" : "have"} too little metadata to
                place, and will be moved into the library&rsquo;s inbox instead of being
                filed. Tag them there and organize again.
              </div>
            )}
            <ul className="batch-list organize-list">
              {moves.map((m) => (
                <li key={m.id} className={isMove(m.status) ? "" : "muted"}>
                  <span className="path-dim">{m.from}</span>
                  {isMove(m.status) ? (
                    <>
                      {" → "}
                      <span>{m.to}</span>
                      {m.status === "to_inbox" && (
                        <span className="path-dim"> (no metadata to file it by)</span>
                      )}
                    </>
                  ) : (
                    <> — {statusLabel(m)}</>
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
