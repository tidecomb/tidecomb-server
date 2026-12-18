import { useEffect, useState } from "react";
import { api, MovConvertItem, MovConvertResult, MovConvertSummary, Selector } from "./api";

// Human-readable labels for the machine status codes the server returns
// for a file that will not convert.
const STATUS_LABELS: Record<string, string> = {
  blocked: "cannot be converted",
};

const statusLabel = (it: MovConvertItem) =>
  it.reason ? it.reason : STATUS_LABELS[it.status] ?? it.status;

// MovConvertModal previews which selected .mov/.mkv files would remux to
// .mp4,
// then (on confirm) converts them — video and audio stream-copied, never
// re-encoded. Exists because ffmpeg's "mov" muxer flavor cannot carry an
// embedded cover-art stream at all, so a .mov's only path to "Pick
// Thumbnail" is converting it first. Title, artist, date, keywords,
// rating and GPS all survive the remux; a real device .mov's Apple-only
// companion streams (spatial audio, opaque metadata tracks) do not —
// ffmpeg's MP4 muxer cannot represent them at all. An .mkv keeps its first
// audio track and its text subtitles; the plan row names anything else it
// drops, and AC-3/DTS audio a browser may not decode. Same two-step
// summary→apply flow as the other bulk actions (see RefreshModal).
export function MovConvertModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: (changedAny: boolean) => void;
}) {
  const [summary, setSummary] = useState<MovConvertSummary>();
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<MovConvertResult>();

  useEffect(() => {
    api
      .movConvertSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  // Once files have been converted, dismissing must refresh (onDone)
  // rather than discard; before that it just closes.
  const dismiss = () => (result ? onDone(result.converted > 0) : onClose());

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
      const res = await api.movConvert(selector);
      console.info("mov convert result", res);
      if (res.failed.length > 0) {
        setResult(res);
      } else {
        onDone(res.converted > 0);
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
            {result ? "Convert to MP4 — some files failed" : "Convert to MP4"}
          </span>
          <div className="modal-actions">
            {!result && (
              <button onClick={run} disabled={running || !summary || planned === 0}>
                {running ? "Converting…" : `Convert ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {result && <button onClick={() => onDone(result.converted > 0)}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <MovConvertOutcome result={result} />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {planned > 0
                ? `${planned} of ${summary.count} selected file(s) will be remuxed to .mp4 — video and audio copied, never re-encoded.`
                : `None of the ${summary.count} selected file(s) can be converted — see the reasons below.`}
              {summary.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the change is rejected.)"}
            </div>
            <div className="bulk-note">
              Tags, rating, date, chapters, GPS location, every audio
              track and the text of text subtitles all survive (ASS/SSA
              styling does not). Only what an MP4
              cannot hold is dropped — a .mov's Apple-only companion
              streams (spatial audio), an extra audio track in a codec MP4
              does not support, bitmap subtitles — and each file below
              says so when it has any. The original is retired to the
              library's trash, not deleted.
            </div>
            <ul className="batch-list organize-list">
              {items.map((it) => (
                <li key={it.id} className={it.status === "planned" ? "" : "muted"}>
                  <span className="path-dim">{it.path}</span>
                  {it.status !== "planned" ? (
                    <> — {statusLabel(it)}</>
                  ) : (
                    // A planned row's reason is a note, not a refusal: a
                    // dropped audio or bitmap subtitle track, or audio some
                    // players cannot decode (convert.Plan.Notes).
                    it.reason && <> — {it.reason}</>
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

function MovConvertOutcome({ result }: { result: MovConvertResult }) {
  return (
    <div className="edit-form">
      <div className="bulk-note">
        Converted <b>{result.converted}</b> of {result.requested} file(s).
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
