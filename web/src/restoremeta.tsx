import { useEffect } from "react";
import { RestoreMetaResult } from "./api";

// The confirm text for "Set file metadata from database". Its second half is
// the part that matters: the index only still holds the old tags until
// something re-reads the replaced file, and a re-read replaces them with the
// file's own.
export const RESTORE_META_CONFIRM =
  "Write the title, rating, keywords, date and other tags the library has " +
  "recorded for this file back into the file — plus its chapters, if the " +
  "file's length hasn't changed. Tags the file has that the library doesn't " +
  "are left alone.\n\n" +
  "Use this right after replacing the file with a version edited in another " +
  "app, before Validate, Refresh or the next scan re-reads it: re-reading " +
  "replaces the recorded tags with the file's own.";

// RestoreMetaState is the result modal's state: open and waiting, finished,
// or failed.
export type RestoreMetaState =
  | { running: true }
  | { result: RestoreMetaResult }
  | { error: string };

const FIELD_LABELS: Record<string, string> = {
  title: "Title",
  artist: "Artist",
  album: "Album",
  album_artist: "Album artist",
  genre: "Genre",
  comment: "Comment",
  date: "Date",
  track: "Track",
  rating: "Rating",
  keywords: "Keywords",
  gps: "Location",
};

const label = (field: string) => FIELD_LABELS[field] ?? field;

function formatValue(field: string, value: string | number | string[]): string {
  if (field === "rating" && typeof value === "number") {
    return value === 0 ? "unrated (0)" : "★".repeat(value) + "☆".repeat(Math.max(0, 5 - value));
  }
  if (Array.isArray(value)) return value.join(", ");
  return String(value);
}

// RestoreMetaModal shows the outcome of "Set file metadata from database"
// the moment OK is clicked: a busy line while the request runs (usually gone
// before it registers), then what was written, what happened to the
// chapters, and anything the file did not keep. The request is synchronous —
// there is no job to follow.
export function RestoreMetaModal({
  state,
  onClose,
}: {
  state: RestoreMetaState;
  onClose: () => void;
}) {
  const running = "running" in state;
  const close = () => {
    if (!running) onClose();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") close();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  return (
    <div className="modal-overlay" onClick={close}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Set file metadata from database</span>
          <div className="modal-actions">
            <button onClick={close} disabled={running}>
              OK
            </button>
          </div>
        </div>
        {running ? (
          <div className="empty">Writing metadata…</div>
        ) : "error" in state ? (
          <div className="edit-form">
            <div className="bulk-note">{state.error}</div>
            <div className="bulk-note">The file's tags were not written.</div>
          </div>
        ) : (
          <RestoreOutcome result={state.result} />
        )}
      </div>
    </div>
  );
}

function RestoreOutcome({ result }: { result: RestoreMetaResult }) {
  const { written, chapters, not_retained: notKept, notes } = result;
  return (
    <div className="edit-form">
      {written.length > 0 ? (
        <>
          <div className="bulk-note">
            Wrote {written.length} tag{written.length === 1 ? "" : "s"} into the file:
          </div>
          <ul className="batch-list">
            {written.map((w) => (
              <li key={w.field}>
                <b>{label(w.field)}</b> — {formatValue(w.field, w.value)}
              </li>
            ))}
          </ul>
        </>
      ) : (
        // A server note (e.g. nothing recorded to restore) already says why.
        notKept.length === 0 &&
        (chapters || notes.length === 0) && <div className="bulk-note">No tags were written.</div>
      )}
      {chapters && (
        <div className="bulk-note">
          <b>Chapters</b> —{" "}
          {chapters.written
            ? `${chapters.written} chapter${chapters.written === 1 ? "" : "s"} written`
            : `skipped: ${chapters.skipped}`}
        </div>
      )}
      {notKept.length > 0 && (
        <div className="bulk-note">
          <b>Not kept by the file:</b> {notKept.map(label).join(", ")} — the file's format could
          not hold {notKept.length === 1 ? "this tag" : "these tags"}, so the library now shows the
          file's own value.
        </div>
      )}
      {notes.map((n, i) => (
        <div key={i} className="bulk-note">
          {n}
        </div>
      ))}
    </div>
  );
}
