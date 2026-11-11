import { useEffect, useRef, useState } from "react";
import { api, TranscribeJob } from "./api";

// How often to ask the server how the pass is going. Whisper reports once
// per 30-second chunk of audio, so a second between polls is responsive
// without being chatty — same interval as convertfiles.tsx.
const POLL_MS = 1000;

// TranscribeModal runs speech-to-text on one file and follows it to
// completion. It is convertfiles.tsx's shape — start, then poll
// GET /api/files/{id}/transcribe until the job leaves "running" — adapted
// for an action that names exactly one file rather than a selection, and
// that can be cancelled mid-run.
//
// Two things set it apart from every other detached action in the app:
//
//   - The slot is server-wide, not owned by this dialog. Only one
//     transcription runs at a time, keyed by file id but limited globally,
//     so reopening this modal for the same file must pick a run already in
//     progress back up rather than assuming it is the one that started it.
//     Hence the unconditional GET on mount, whether or not this instance
//     ever pressed Transcribe.
//   - An error is not terminal. Unlike a convert or refresh outcome, which
//     is a tally over many files, a failed transcription has nothing left
//     to show but "try again" — so it leaves the Transcribe button in
//     place instead of replacing it with a Done-only result view, the same
//     retry-on-error convention refreshfiles.tsx uses.
export function TranscribeModal({
  fileId,
  path,
  onClose,
  onDone,
}: {
  fileId: string;
  path: string;
  onClose: () => void;
  onDone: (transcribed: boolean) => void;
}) {
  const [job, setJob] = useState<TranscribeJob>();
  const [error, setError] = useState("");
  const [starting, setStarting] = useState(false);
  const polling = useRef<number>();

  const poll = () => {
    window.clearInterval(polling.current);
    polling.current = window.setInterval(async () => {
      try {
        const j = await api.transcribeStatus(fileId);
        setJob(j);
        if (j.state !== "running") window.clearInterval(polling.current);
      } catch (e) {
        window.clearInterval(polling.current);
        setError(String((e as Error).message ?? e));
      }
    }, POLL_MS);
  };

  // Pick up a job already running on this file (the modal was closed
  // mid-run and reopened), and stop polling when the modal goes away so a
  // closed dialog does not keep requesting on a page the user has moved on
  // from — closing never stops the pass itself, only the watching.
  useEffect(() => {
    api
      .transcribeStatus(fileId)
      .then((j) => {
        setJob(j);
        if (j.state === "running") poll();
      })
      .catch((e) => setError(String((e as Error).message ?? e)));
    return () => window.clearInterval(polling.current);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [fileId]);

  // A run that finished cleanly — the one case with an outcome to show
  // instead of another Transcribe button. Distinct from "never run"
  // (finished_at unset) and from a failed run (error set), both of which
  // stay actionable rather than becoming a terminal result view.
  const succeeded = job?.state === "idle" && !!job.finished_at && !job.error;
  const running = job?.state === "running";

  // Only a clean success is something to refresh the page for; closing on
  // any other state (never run, cancelled, failed) leaves nothing changed.
  const dismiss = () => onDone(succeeded);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const start = async () => {
    setError("");
    setStarting(true);
    try {
      setJob(await api.transcribe(fileId));
      poll();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setStarting(false);
    }
  };

  const cancel = async () => {
    window.clearInterval(polling.current);
    try {
      setJob(await api.transcribeCancel(fileId));
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {succeeded ? "Transcribe speech to text — finished" : "Transcribe speech to text"}
          </span>
          <div className="modal-actions">
            {running ? (
              <>
                <button disabled>{`Transcribing… ${job?.percent ?? 0}%`}</button>
                <button onClick={() => void cancel()}>Cancel</button>
              </>
            ) : succeeded ? (
              <button onClick={() => onDone(true)}>Done</button>
            ) : (
              <button onClick={() => void start()} disabled={starting || !job}>
                {starting
                  ? "Starting…"
                  : job?.finished_at
                    ? "Transcribe again"
                    : "Transcribe"}
              </button>
            )}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {!job ? (
          <div className="empty">Loading…</div>
        ) : running ? (
          <div className="bulk-note">
            Transcribing <span className="path-dim">{path}</span>. This
            rewrites the file in place, so it can take anywhere from seconds
            to many minutes depending on length and hardware — closing this
            dialog does not stop it.
          </div>
        ) : succeeded ? (
          job.written ? (
            <div className="bulk-note">
              Wrote {job.cues} cue{job.cues === 1 ? "" : "s"}
              {job.language ? ` (${job.language})` : ""} into the file as a
              subtitle track.
            </div>
          ) : (
            <div className="bulk-note">
              No speech was found in <span className="path-dim">{path}</span>{" "}
              — nothing was written.
            </div>
          )
        ) : job.error ? (
          <div className="bulk-note">{job.error}</div>
        ) : (
          <div className="bulk-note">
            Runs the server's local speech recognizer on{" "}
            <span className="path-dim">{path}</span> and writes the result
            into the file as a subtitle track. This is a full rewrite of the
            file, and only one transcription runs at a time server-wide.
          </div>
        )}
      </div>
    </div>
  );
}
