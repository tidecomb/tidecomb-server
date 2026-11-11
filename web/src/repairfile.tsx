import { useEffect, useState } from "react";
import { api, MediaFile, RepairIssue, RepairResult } from "./api";

// RepairModal backs "Repair file…" on the file page: it asks the server what
// is wrong with the file right now (checked live, not from diagnostics),
// shows it, and fixes it on request. The fix is made to a copy that replaces
// the original, and nothing is re-encoded — see docs/user/repair.md.
type Phase =
  | { step: "checking" }
  | { step: "issues"; issues: RepairIssue[] }
  | { step: "repairing" }
  | { step: "done"; result: RepairResult }
  | { step: "error"; error: string; repairing: boolean };

export function RepairModal({
  id,
  onClose,
  onRepaired,
}: {
  id: string;
  onClose: () => void;
  onRepaired: (file: MediaFile) => void;
}) {
  const [phase, setPhase] = useState<Phase>({ step: "checking" });
  const busy = phase.step === "checking" || phase.step === "repairing";

  useEffect(() => {
    api
      .repairIssues(id)
      .then((r) => setPhase({ step: "issues", issues: r.issues }))
      .catch((e) => setPhase({ step: "error", error: String(e.message ?? e), repairing: false }));
  }, [id]);

  const close = () => {
    if (busy) return;
    if (phase.step === "done") onRepaired(phase.result.file);
    onClose();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") close();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const repair = () => {
    setPhase({ step: "repairing" });
    api
      .repairFile(id)
      .then((result) => setPhase({ step: "done", result }))
      .catch((e) => setPhase({ step: "error", error: String(e.message ?? e), repairing: true }));
  };

  const canRepair = phase.step === "issues" && phase.issues.length > 0;
  return (
    <div className="modal-overlay" onClick={close}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Repair file</span>
          <div className="modal-actions">
            {canRepair && <button onClick={repair}>Repair</button>}
            <button onClick={close} disabled={busy}>
              {phase.step === "done" ? "OK" : "Cancel"}
            </button>
          </div>
        </div>
        {phase.step === "checking" && <div className="empty">Checking the file…</div>}
        {phase.step === "repairing" && <div className="empty">Repairing…</div>}
        {phase.step === "issues" &&
          (phase.issues.length === 0 ? (
            <div className="edit-form">
              <div className="bulk-note">Nothing to repair: no known problem was found in this file.</div>
            </div>
          ) : (
            <div className="edit-form">
              <div className="bulk-note">
                Repair fixes these without re-encoding. The fix is made to a copy that then replaces
                the file, so the original is untouched if anything goes wrong. Tags and rating are
                kept. A file that was cut short stays short: Repair keeps everything that is there.
              </div>
              <ul className="batch-list">
                {phase.issues.map((i) => (
                  <li key={i.kind}>{i.summary}</li>
                ))}
              </ul>
            </div>
          ))}
        {phase.step === "done" && (
          <div className="edit-form">
            {phase.result.repaired.length > 0 && (
              <>
                <div className="bulk-note">Repaired:</div>
                <ul className="batch-list">
                  {phase.result.repaired.map((r) => (
                    <li key={r.kind}>{r.detail}</li>
                  ))}
                </ul>
              </>
            )}
            {phase.result.notes.map((n, i) => (
              <div key={i} className="bulk-note">
                {n}
              </div>
            ))}
          </div>
        )}
        {phase.step === "error" && (
          <div className="edit-form">
            <div className="bulk-note">{phase.error}</div>
            {phase.repairing && !phase.error.includes("repaired but") && (
              <div className="bulk-note">The file was not changed.</div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
