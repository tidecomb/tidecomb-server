// Settings > Job Queue: the direct answer to "what is this server doing
// right now" — encodes, transcriptions, scans, component installs, all in
// one place, none of it reachable before this except from the page that
// started it
// (TC-0132).
//
// There is no pending state anywhere in the server (that item's finding
// 1), so this is a live view of currently running jobs only, not an
// enqueue-then-drain queue — "queue" is deliberately never used unqualified
// (finding 9); the single user-facing label is "Job Queue". Not
// admin-gated: a non-admin with write access on a library can start an
// encode, so they must be able to see it running and cancel it (stage 6,
// DELETE /api/jobs/{id} — cancellable tells this page which rows get a
// Cancel button, so a non-cancellable job like a scan shows no dead
// control).
//
// Below the live table, "Recent" lists finished jobs the server kept for
// its retention window (job history, TC-0152) —
// the answer to "what did the job I was watching just say" once it has
// already left the live list. Persisted server-side, so it survives a
// restart; Clear drops what the caller has write access to.
import { Fragment, useCallback, useEffect, useRef, useState } from "react";
import { api, chapterTime, formatElapsed, formatSize, formatSpan, Job, JobHistoryEntry } from "./api";
import { dupHash, DupNoun, DUP_KIND } from "./routes";
import { albumArtHash, resultsTab, runOutcome, RunTally, runTallyParts } from "./artworklookup";
import { notifyArtworkResults } from "./artworklookupdialog";
import { Progress } from "./setup";

// POLL_MS matches setup.tsx's SetupPage and settings.tsx's useScanStatus —
// the house cadence for "poll a status GET while something is running"
// (finding 11).
const POLL_MS = 1000;

// jobProgress derives the {done, total} pair Progress renders its bar
// from. Every batch-style kind already reports a file count; transcribe
// reports only whisper's own percent (there is no file count to give), so
// it is expressed as done-out-of-100 to reuse the same bar rather than
// forking one for a single kind.
//
// cut joins that same done-out-of-100 shape, but only once it actually has
// a percent to show: unlike transcribe's single always-reporting pass, a
// cut job's percent (job-queue item stage 7 follow-up) comes only from a
// smart cut's whole-range-encode fallback — the ordinary concat path and
// every plain lossless cut never call OnProgress at all, so percent stays
// 0/absent the whole run (the same "0 means unknown" convention
// remux.Spec.Duration and percentOf already use). Forcing total:100
// unconditionally for "cut" would freeze those jobs' bars at a literal 0%
// instead of Progress's own indeterminate fallback, which is the more
// honest rendering for a job that was never going to report a number.
//
// An encode's quality check (phase "quality_check") gets the same
// indeterminate fallback: the server holds done back and reports no
// percent while vidqc runs, so the bar would otherwise sit at a literal 0%
// for the whole check.
// A similar-media run (phase "scanning") is indeterminate throughout: its
// helper reports no progress to a pipe at all.
function jobProgress(j: Job): { done: number; total: number } {
  if (j.phase === "quality_check" || j.phase === "scanning") return { done: 0, total: 0 };
  if (j.kind === "transcribe") return { done: j.percent ?? 0, total: 100 };
  if (j.kind === "cut" && j.percent) return { done: j.percent, total: 100 };
  return { done: j.done ?? 0, total: j.total ?? 0 };
}

// jobProgressLabel is the bar's caption. Elapsed time is *always* part of
// it, not only when there is nothing else to show: `total` is a file
// count, not a duration flag, so on a real single-file (or single-file-
// remaining) encode whose source duration ffprobe could not determine
// (tech.Duration 0 — mediainfo.Probe's own "unknown" convention, common
// enough on real footage), `total` stays 1 the whole run and percent
// stays pinned at 0 for the file's entire encode — the batch's own Done
// only advances when a file *finishes*. A caption that only ever read
// "0% — 0 of 1" for a three-minute encode was indistinguishable from a
// frozen page; a first version of this label fell back to elapsed only
// when total was 0 at all, which — since a running batch's total is
// never 0 — never actually fired for the case it was written for. Always
// showing elapsed is what actually proves the page is still polling.
function jobProgressLabel(j: Job, done: number, total: number, pct: number): string {
  const elapsed = `started ${formatElapsed(j.started_at)}`;
  if (j.phase === "quality_check") return `Checking quality… · ${elapsed}`;
  if (j.phase === "scanning") return `Scanning… · ${elapsed}`;
  if (j.phase === "queued") {
    return `Queued — waiting for another ${j.kind === "loudness" ? "library" : "scan"} · ${elapsed}`;
  }
  if (!total) return elapsed;
  return `${pct}% — ${done} of ${total} · ${elapsed}`;
}

function jobLibraries(j: Job | JobHistoryEntry): string {
  if (j.library) return j.library;
  if (j.libraries && j.libraries.length > 0) return j.libraries.join(", ");
  return "—";
}

// cancelConfirmText is the one confirm message both the list row and the
// detail page's Cancel button share — stage 6's "behind a confirm".
function cancelConfirmText(j: Job): string {
  return `Cancel "${j.title}"? Anything already finished stays as it is.`;
}

// historyStateLabel is the one word a finished row leads with. A pass that
// completed with per-item failures still says so, rather than reading as a
// clean success.
function historyStateLabel(h: JobHistoryEntry): string {
  // An artwork run that stopped (rate limit, switched off) finishes
  // "completed"; only its summary says otherwise (TC-0228 stage 5).
  if (artworkStopped(h)) return "Stopped";
  if (h.state === "completed" && h.failed) return `Completed, ${h.failed} failed`;
  return h.state.charAt(0).toUpperCase() + h.state.slice(1);
}

// artworkStopped: an artwork run that stopped early without failing. Its
// summary is only there for a caller who can write its libraries; the
// others see "Completed", as for every kind whose summary they cannot read.
function artworkStopped(h: JobHistoryEntry): boolean {
  return h.kind === "artwork" && typeof h.summary?.stopped === "string" && !!h.summary.stopped;
}

// artworkRunOf is the run id a finished artwork row links Album art with.
function artworkRunOf(h: JobHistoryEntry | undefined): string | undefined {
  const r = h?.summary?.run;
  return typeof r === "string" && r ? r : undefined;
}

// artworkResultsOf is where a finished artwork row's results are. An Apply
// chosen's rows keep their lookup's run id, so it links to Applied unfiltered.
function artworkResultsOf(h: JobHistoryEntry) {
  if (h.summary?.mode === "apply") return { state: "applied" as const };
  return { run: artworkRunOf(h), state: resultsTab(h.summary as Parameters<typeof resultsTab>[0]) };
}

function historyStateClass(h: JobHistoryEntry): string | undefined {
  if (h.state === "failed" || (h.state === "completed" && h.failed) || artworkStopped(h)) return "lib-offline";
  return undefined;
}

function startedBy(h: JobHistoryEntry): string {
  if (h.scheduled) return "Scheduled";
  return h.started_by || "—";
}

// num reads a numeric summary field, 0 when absent — summaries are per-kind
// JSON the server shapes, so nothing here can assume a field exists.
function num(o: Record<string, unknown> | undefined, key: string): number {
  const v = o?.[key];
  return typeof v === "number" ? v : 0;
}

type BatchItem = { path: string; reason: string };

const QC_LEVEL_LABELS: Record<string, string> = { default: "Default", quick: "Quick" };

// qualityCheckLine reads an encode summary's quality_check — {level,
// status, seconds, error?}, present only when the pass asked for one. It
// carries no score by design: the report itself is the saved output. Its
// time is reported apart from encode_seconds because the row's own span
// covers both phases and cannot say which one took it.
function qualityCheckLine(qc: Record<string, unknown>): string {
  const level = QC_LEVEL_LABELS[String(qc.level)] ?? String(qc.level);
  const status = String(qc.status ?? "");
  if (status === "skipped") return `Quality check (${level}): skipped — the encode didn't apply`;
  const err = typeof qc.error === "string" && qc.error ? `: ${qc.error}` : "";
  return `Quality check (${level}): ${chapterTime(num(qc, "seconds"))} — ${status}${err}`;
}

function items(o: Record<string, unknown> | undefined, key: string): BatchItem[] {
  const v = o?.[key];
  return Array.isArray(v) ? (v as BatchItem[]) : [];
}

// summaryLines renders a finished job's per-kind summary as a few readable
// lines, plus any per-file failures/skips. An unrecognised kind (a newer
// server) falls back to the raw JSON rather than showing nothing.
// dropped (encode and smart cut) is result.notes: the tracks no MP4 could
// carry — the file did encode, so neither failed nor skipped.
function summaryLines(h: JobHistoryEntry): {
  lines: string[];
  failed: BatchItem[];
  skipped: BatchItem[];
  dropped?: BatchItem[];
} {
  const sum = h.summary;
  if (!sum) return { lines: [], failed: [], skipped: [] };
  const result = (sum.result as Record<string, unknown> | undefined) ?? undefined;
  switch (h.kind) {
    case "scan": {
      const lines = [`Mode: ${String(sum.mode ?? "pending")}`];
      if ("found" in sum) {
        lines.push(
          `${num(sum, "found")} found · ${num(sum, "added")} added · ${num(sum, "updated")} updated · ` +
            `${num(sum, "moved")} moved · ${num(sum, "purged")} purged`,
          `Metadata: ${num(sum, "meta_updated")} of ${num(sum, "meta_pending")} read, ` +
            `${num(sum, "meta_failed")} failed, ${num(sum, "meta_incomplete")} incomplete`,
          `Library size: ${formatSize(num(sum, "total_size"))}`,
        );
      }
      return { lines, failed: [], skipped: [] };
    }
    case "loudness": {
      // Audio files measured after a scan (TC-0266). The next scan carries on
      // with whatever this one left.
      const lines = [`${num(sum, "measured")} measured`];
      if (num(sum, "silent")) lines.push(`${num(sum, "silent")} silent, or too short to measure`);
      if (num(sum, "unreadable")) lines.push(`${num(sum, "unreadable")} could not be decoded`);
      if (num(sum, "skipped")) lines.push(`${num(sum, "skipped")} left for the next scan`);
      return { lines, failed: [], skipped: [] };
    }
    case "transcribe":
      if (h.state !== "completed") return { lines: [], failed: [], skipped: [] };
      return {
        lines: [
          sum.written
            ? `${num(sum, "cues")} cue(s)${sum.language ? ` · ${String(sum.language)}` : ""}`
            : "No speech found — the file was not changed",
        ],
        failed: [],
        skipped: [],
      };
    case "cut": {
      const lines = [sum.smart ? "Smart cut" : "Lossless cut"];
      // plan.description is the server's own one-line account of what was
      // copied and what re-encoded — and, on a fallback, why.
      const plan = sum.plan as Record<string, unknown> | undefined;
      if (typeof plan?.description === "string") lines.push(`Plan: ${plan.description}`);
      if (result?.new_path) lines.push(`Saved as new: ${String(result.new_path)}`);
      else if (result?.path) lines.push(`Saved: ${String(result.path)}`);
      // notes is one string here (a cut is one file), where encode's is a
      // per-file list: shown under the same "Dropped tracks" heading.
      const dropped =
        typeof result?.notes === "string" && result.notes
          ? [{ path: String(result.new_path || result.path), reason: result.notes }]
          : [];
      return { lines, failed: [], skipped: [], dropped };
    }
    case "encode": {
      const lines = [
        `Profile: ${String(sum.profile_name || sum.profile_id)} · ${String(sum.codec)} CRF ${num(sum, "crf")} · audio ${String(sum.audio_bitrate)}`,
      ];
      if (result) lines.push(`${num(result, "applied")} of ${num(result, "requested")} encoded`);
      if (result?.new_path) lines.push(`Saved as new: ${String(result.new_path)}`);
      // encode_seconds is absent on rows from before it existed.
      if (typeof sum.encode_seconds === "number") lines.push(`Encode: ${chapterTime(sum.encode_seconds)}`);
      const qc = sum.quality_check;
      if (qc && typeof qc === "object") lines.push(qualityCheckLine(qc as Record<string, unknown>));
      return {
        lines,
        failed: items(result, "failed"),
        skipped: items(result, "skipped"),
        dropped: items(result, "notes"),
      };
    }
    case "convert": {
      const lines = [`${String(sum.format).toUpperCase()} at quality ${num(sum, "quality")} via ${String(sum.backend)}`];
      if (result) lines.push(`${num(result, "converted")} of ${num(result, "requested")} converted`);
      return { lines, failed: items(result, "failed"), skipped: items(result, "skipped") };
    }
    case "transcribebatch":
      return {
        lines: [`${num(sum, "transcribed")} of ${num(sum, "requested")} transcribed`],
        failed: items(sum, "failed"),
        skipped: items(sum, "skipped"),
      };
    case "similar": {
      // Written only for a run that saved a report; it names no paths —
      // the report itself (Find duplicates › Similar) is the output.
      const lines = [`${num(sum, "groups")} groups · ${num(sum, "files")} files`];
      const scan = num(sum, "scan_seconds");
      if (scan) lines.push(`Scan took ${formatSpan(scan)}`);
      const unindexed = num(sum, "dropped_unindexed");
      if (unindexed) {
        const groups = num(sum, "dropped_groups");
        lines.push(
          `${unindexed} matched file(s) not in the index were left out` +
            (groups ? `, and ${groups} group(s) with them` : ""),
        );
      }
      const offline = sum.skipped_offline;
      if (Array.isArray(offline) && offline.length) lines.push(`Skipped offline: ${offline.join(", ")}`);
      return { lines, failed: [], skipped: [] };
    }
    case "scanall": {
      // One line per library in run order; each library's own scan row
      // carries the full tally, so this keeps to the headline counts.
      const lines = [`Mode: ${String(sum.mode ?? "pending")}`];
      const libs = Array.isArray(sum.libraries) ? (sum.libraries as Record<string, unknown>[]) : [];
      for (const o of libs) {
        const r = o.result as Record<string, unknown> | undefined;
        lines.push(
          `${String(o.library)}: ` +
            (o.state === "completed" && r
              ? `${num(r, "found")} found · ${num(r, "added")} added · ${num(r, "purged")} purged · ` +
                `${num(r, "meta_failed")} failed`
              : o.state === "failed"
                ? `failed — ${String(o.error)}`
                : `skipped — ${String(o.reason)}`),
        );
      }
      return { lines, failed: [], skipped: [] };
    }
    case "artwork": {
      // The run's tally (artworkRunResult). A stop leads with the server's
      // own sentence, which names the catalog and says to run again later.
      const r = sum as RunTally;
      const lines: string[] = [];
      const o = runOutcome(r, h.state, h.error);
      if (o.warn && (r.stopped || h.state !== "completed")) lines.push(o.headline);
      lines.push(runTallyParts(r).join(" · "));
      if (sum.mode !== "apply") {
        const left = [
          [num(sum, "has_artwork"), "already had artwork"],
          [num(sum, "not_audio"), "not audio"],
          [num(sum, "other_libraries"), "in libraries not writable"],
          [num(sum, "already_looked_up"), "already looked up"],
        ].filter(([n]) => n) as [number, string][];
        if (left.length) lines.push(`Left out: ${left.map(([n, w]) => `${n} ${w}`).join(", ")}`);
      }
      return { lines, failed: [], skipped: [] };
    }
    default:
      return { lines: [JSON.stringify(sum)], failed: [], skipped: [] };
  }
}

// canReadOutput is whether a history row's saved output can be opened.
// has_log is shown to anyone who can see the row, but the log route needs
// what summary does (it names library paths) — so summary being present is
// the signal that this caller may read it, and has_log alone would offer a
// link that 404s.
function canReadOutput(h: JobHistoryEntry): boolean {
  return !!h.has_log && !!h.summary;
}

// SavedOutput is a finished job's persisted output, fetched once per row —
// for an encode with a quality check, vidqc's plain-text report between
// its "=== Quality check ===" header and footer.
function SavedOutput({ id }: { id: number }) {
  const [text, setText] = useState<string>();
  const [error, setError] = useState("");
  useEffect(() => {
    let live = true;
    setText(undefined);
    setError("");
    api
      .jobHistoryLog(id)
      .then((t) => live && setText(t))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, [id]);
  if (error) return <div className="error">{error}</div>;
  return (
    <pre className="log-tail saved-output">
      {text === undefined
        ? "Loading…"
        : text || "(no output was saved — ffmpeg stays silent unless something goes wrong)"}
    </pre>
  );
}

// HistoryDetail is a finished job's expanded body — error, summary lines
// and per-file lists, plus "View output" when the row saved some. Shared by
// the Recent table and the detail page; the detail page passes
// outputButton={false} because it shows the saved output in place of its
// live log instead.
function HistoryDetail({ h, outputButton = true }: { h: JobHistoryEntry; outputButton?: boolean }) {
  const [showOutput, setShowOutput] = useState(false);
  const { lines, failed, skipped, dropped = [] } = summaryLines(h);
  const output = outputButton && canReadOutput(h) && (
    <>
      <button type="button" className="linklike" onClick={() => setShowOutput(!showOutput)}>
        {showOutput ? "Hide output" : "View output"}
      </button>
      {showOutput && <SavedOutput id={h.id} />}
    </>
  );
  const list = (label: string, xs: BatchItem[]) =>
    xs.length > 0 && (
      <>
        <div className="hint">{label}</div>
        <ul className="hint">
          {xs.map((x, i) => (
            <li key={i}>
              <span className="path-dim">{x.path}</span>
              {x.reason ? ` — ${x.reason}` : ""}
            </li>
          ))}
        </ul>
      </>
    );
  if (!h.error && lines.length === 0 && failed.length === 0 && skipped.length === 0 && dropped.length === 0) {
    return output || <div className="hint">No further detail recorded.</div>;
  }
  return (
    <div>
      {h.error && <div className="error">{h.error}</div>}
      {lines.map((l, i) => (
        <div key={i} className="hint">
          {l}
        </div>
      ))}
      {list(`Failed (${failed.length})`, failed)}
      {list(`Skipped (${skipped.length})`, skipped)}
      {list(`Dropped tracks (${dropped.length})`, dropped)}
      {h.kind === "artwork" && <AlbumArtLink {...artworkResultsOf(h)} />}
      {output}
    </div>
  );
}

// AlbumArtLink: an artwork run's results are rows on Tools › Album art,
// filtered to the run when its id is known. The Job Queue shows progress
// and outcome; decisions are made there.
function AlbumArtLink({ run, state }: { run?: string; state?: ReturnType<typeof resultsTab> }) {
  return (
    <div className="hint">
      Results: <a href={albumArtHash({ run, state })}>Tools › Album art</a>
    </div>
  );
}

// RecentJobs is the finished-job table under the live one.
function RecentJobs({
  history,
  days,
  onClear,
  clearing,
}: {
  history: JobHistoryEntry[];
  days: number;
  onClear: () => void;
  clearing: boolean;
}) {
  const [open, setOpen] = useState<number>();
  if (days === 0) {
    return (
      <>
        <h3>Recent</h3>
        <p className="hint">Finished jobs are not kept — job history is turned off in Settings &gt; Server.</p>
      </>
    );
  }
  return (
    <>
      <div className="detail-head">
        <h3>Recent</h3>
        {history.length > 0 && (
          <button type="button" className="linklike" disabled={clearing} onClick={onClear}>
            {clearing ? "Clearing…" : "Clear"}
          </button>
        )}
      </div>
      <p className="hint">
        Finished jobs from the last {days} day{days === 1 ? "" : "s"}. Click a row for its
        outcome.
      </p>
      {history.length === 0 ? (
        <div className="empty">Nothing finished recently.</div>
      ) : (
        <table className="files libraries">
          <thead>
            <tr>
              <th>Job</th>
              <th>Library</th>
              <th>Result</th>
              <th>Started by</th>
              <th>Took</th>
              <th>Finished</th>
            </tr>
          </thead>
          <tbody>
            {history.map((h) => (
              <Fragment key={h.id}>
                <tr
                  className="clickable"
                  onClick={() => setOpen(open === h.id ? undefined : h.id)}
                  aria-expanded={open === h.id}
                >
                  <td>
                    {open === h.id ? "▾ " : "▸ "}
                    {h.title}
                  </td>
                  <td className="path-dim cell-wrap">{jobLibraries(h)}</td>
                  <td className={historyStateClass(h)}>{historyStateLabel(h)}</td>
                  <td className="path-dim">{startedBy(h)}</td>
                  <td className="path-dim">{chapterTime(Math.max(0, h.finished_at - h.started_at))}</td>
                  <td className="path-dim" title={new Date(h.finished_at * 1000).toLocaleString()}>
                    {formatElapsed(h.finished_at)}
                  </td>
                </tr>
                {open === h.id && (
                  <tr>
                    <td colSpan={6}>
                      <HistoryDetail h={h} />
                    </td>
                  </tr>
                )}
              </Fragment>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

export function JobQueuePage() {
  const [jobs, setJobs] = useState<Job[]>();
  const [history, setHistory] = useState<JobHistoryEntry[]>([]);
  const [historyDays, setHistoryDays] = useState(0);
  const [clearing, setClearing] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");
  const [cancelling, setCancelling] = useState("");
  const live = useRef(true);
  const hadArtwork = useRef(false);

  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
    };
  }, []);

  const refresh = useCallback(async () => {
    try {
      const r = await api.jobs();
      if (live.current) {
        // An artwork run that was listed and is gone has finished: the
        // sidebar's to-review count re-reads (never polled on its own).
        if (hadArtwork.current && !r.jobs.some((j) => j.kind === "artwork")) notifyArtworkResults();
        hadArtwork.current = r.jobs.some((j) => j.kind === "artwork");
        setJobs(r.jobs);
        setHistory(r.history ?? []);
        setHistoryDays(r.history_days ?? 0);
        setError("");
      }
    } catch (e) {
      // Transient failure (a restart, a dropped connection): keep the
      // last known list and try again on the next tick rather than
      // blanking it or raising a scary error over a dropped poll
      // (finding 11, matching useScanStatus in settings.tsx).
      if (live.current) setError(String((e as Error).message ?? e));
    }
  }, []);

  useEffect(() => {
    refresh();
  }, [refresh]);

  // cancel stops one job, behind a confirm, then re-fetches the list
  // (rather than splicing the row out itself) — cancel doesn't always mean
  // gone: the three batch-style kinds keep reporting "running" until their
  // worker notices, so the honest next state is whatever the server says
  // it is now, not an assumption.
  const cancel = async (j: Job) => {
    if (!confirm(cancelConfirmText(j))) return;
    setCancelling(j.id);
    setError("");
    try {
      await api.cancelJob(j.id);
      await refresh();
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setCancelling("");
    }
  };

  // clearHistory drops what the server lets this caller manage; rows on a
  // library they only view stay, so the message says how many went rather
  // than implying the list is now empty.
  const clearHistory = async () => {
    if (!confirm("Clear finished jobs? Only rows on libraries you manage are removed.")) return;
    setClearing(true);
    setError("");
    setMsg("");
    try {
      const r = await api.clearJobHistory();
      setMsg(`Cleared ${r.removed} finished job${r.removed === 1 ? "" : "s"}.`);
      await refresh();
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setClearing(false);
    }
  };

  // Poll only while something is actually running. A settings page that
  // keeps a timer alive on an idle server is asking a question whose
  // answer cannot change (finding 11, setup.tsx:100-112).
  const running = (jobs ?? []).length > 0;
  useEffect(() => {
    if (!running) return;
    const t = window.setInterval(refresh, POLL_MS);
    return () => window.clearInterval(t);
  }, [running, refresh]);

  if (error && !jobs) {
    return (
      <div className="admin">
        <h2>Job Queue</h2>
        <div className="error">{error}</div>
      </div>
    );
  }
  if (!jobs) {
    return (
      <div className="admin">
        <h2>Job Queue</h2>
        <div className="empty">Loading…</div>
      </div>
    );
  }

  return (
    <div className="admin">
      <h2>Job Queue</h2>
      <p className="hint">
        Long-running work started elsewhere in the dashboard — encoding,
        transcription, scans, component installs. Nothing here has a pending
        state to wait in: a job is running, or it has finished and moved to
        Recent below.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      {jobs.length === 0 ? (
        <div className="empty">No jobs running.</div>
      ) : (
        <table className="files libraries">
          <thead>
            <tr>
              <th>Job</th>
              <th>Library</th>
              <th>Progress</th>
              <th>Current file</th>
              <th>Started</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {jobs.map((j) => {
              const { done, total } = jobProgress(j);
              return (
                <tr key={j.id}>
                  <td>
                    <a href={`#/settings/jobs/${encodeURIComponent(j.id)}`}>{j.title}</a>
                    {j.kind === "artwork" && (
                      <>
                        {" · "}
                        <a href={albumArtHash()}>Album art</a>
                      </>
                    )}
                  </td>
                  <td className="path-dim cell-wrap">{jobLibraries(j)}</td>
                  <td>
                    <Progress
                      done={done}
                      total={total}
                      pct={j.percent}
                      renderLabel={(d, t, pct) => jobProgressLabel(j, d, t, pct)}
                    />
                  </td>
                  <td className="path-dim cell-wrap">
                    {j.current_file ? j.current_file.split("/").pop() : "—"}
                  </td>
                  <td
                    className="path-dim"
                    title={new Date(j.started_at * 1000).toLocaleString()}
                  >
                    {formatElapsed(j.started_at)}
                  </td>
                  <td>
                    {j.cancellable && (
                      <button
                        className="danger"
                        disabled={cancelling === j.id}
                        onClick={() => cancel(j)}
                      >
                        Cancel
                      </button>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      <RecentJobs history={history} days={historyDays} onClear={clearHistory} clearing={clearing} />
    </div>
  );
}

// JobDetailPage is the per-job drill-in (#/settings/jobs/{id}), modelled on
// CollectionDetail (collections.tsx): a back crumb, a properties list, and
// — the thing this page exists for — the captured ffmpeg output in a
// scrollable <pre className="log-tail">, which already has the bounded
// max-height the notes asked for (styles.css) with no new CSS needed.
//
// There is no single-job GET, so this polls the same list JobQueuePage
// does and finds its own id in it — one aggregate endpoint rather than a
// second one that would have to duplicate its access rules. The log is
// fetched alongside it, through the non-JSON path api.jobLog takes (like
// api.serverLog), while the job is still running.
// similarNoun reads which report a similar run fills from its title,
// "Find similar <images|videos|audio>" (similarKindNoun, similarjob.go):
// the job row carries no media kind of its own.
function similarNoun(title: string): DupNoun {
  const last = title.split(" ").pop() ?? "";
  return last in DUP_KIND ? (last as DupNoun) : "images";
}

export function JobDetailPage({ id }: { id: string }) {
  // A job id is "<kind>:<scope>" (jobs.go), so the kind is known before
  // the first poll answers.
  const kind = id.split(":")[0];
  // "loading" until the first response arrives; "active" while the job
  // shows up in the list; "finished" once it stops appearing *after*
  // having appeared at least once (the aggregate only ever lists running
  // jobs — job-queue item stage 3 — so this is the honest way to
  // distinguish "it just finished" from "that id never existed"); "gone"
  // for the latter.
  const [status, setStatus] = useState<"loading" | "active" | "finished" | "gone">("loading");
  const [job, setJob] = useState<Job>();
  const [log, setLog] = useState<string>();
  const [error, setError] = useState("");
  const [cancelling, setCancelling] = useState(false);
  // outcome is this job's history row once it has finished — matched on
  // the live id plus the start time we saw, so an earlier run of the same
  // id (the previous scan of this library, say) is never mistaken for it.
  const [outcome, setOutcome] = useState<JobHistoryEntry>();
  const live = useRef(true);
  const everFound = useRef(false);
  const startedAt = useRef<number>();
  // The interval id, so refresh can cancel its own polling the moment it
  // learns the job is done — rather than a second effect reacting to
  // `status` to decide whether a timer should exist. That reacting-effect
  // shape is one render-cycle behind the state it reads (the timer can
  // only start on the render *after* the one that set status to "active"),
  // which is an easy way for a poll tick to land in the gap and be missed
  // — self-cancelling from inside the tick that already has the answer
  // removes the gap entirely.
  const timer = useRef<number>();

  const refresh = useCallback(async () => {
    try {
      const r = await api.jobs();
      if (!live.current) return;
      const found = r.jobs.find((j) => j.id === id);
      if (!found) {
        setOutcome(
          (r.history ?? []).find((h) => h.job_id === id && h.started_at === startedAt.current),
        );
        if (everFound.current && kind === "artwork") notifyArtworkResults();
        setStatus(everFound.current ? "finished" : "gone");
        if (timer.current) {
          window.clearInterval(timer.current);
          timer.current = undefined;
        }
        return;
      }
      everFound.current = true;
      startedAt.current = found.started_at;
      setJob(found);
      setStatus("active");
      setError("");
      try {
        const tail = await api.jobLog(id);
        if (live.current) setLog(tail);
      } catch {
        // Transient poll failure: keep the last tail rather than blanking
        // it (finding 11, matching JobQueuePage/useScanStatus).
      }
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    }
  }, [id, kind]);

  useEffect(() => {
    live.current = true;
    everFound.current = false;
    startedAt.current = undefined;
    setOutcome(undefined);
    setStatus("loading");
    setJob(undefined);
    setLog(undefined);
    setError("");
    refresh(); // immediately, not on the first tick a second later
    timer.current = window.setInterval(refresh, POLL_MS);
    return () => {
      live.current = false;
      if (timer.current) window.clearInterval(timer.current);
    };
  }, [id, refresh]);

  // Same shape as JobQueuePage's own cancel: confirm, then re-fetch rather
  // than assume the job is gone — a batch-style job still reads "running"
  // until its worker notices the cancellation.
  const cancel = async () => {
    if (!job || !confirm(cancelConfirmText(job))) return;
    setCancelling(true);
    setError("");
    try {
      await api.cancelJob(job.id);
      await refresh();
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setCancelling(false);
    }
  };

  if (status === "gone") {
    return (
      <div className="admin">
        <h2>Job not found</h2>
        <p className="hint">
          <a href="#/settings/jobs">← Job Queue</a>
        </p>
      </div>
    );
  }
  if (!job) {
    return (
      <div className="admin">
        <p className="hint">
          <a href="#/settings/jobs">← Job Queue</a>
        </p>
        <div className="empty">Loading…</div>
      </div>
    );
  }

  const { done, total } = jobProgress(job);

  return (
    <div className="admin">
      <p className="hint">
        <a href="#/settings/jobs">← Job Queue</a>
      </p>
      <div className="detail-head">
        <h2>{job.title}</h2>
        {status === "active" && job.cancellable && (
          <button className="danger" disabled={cancelling} onClick={cancel}>
            Cancel
          </button>
        )}
      </div>
      {status === "finished" && !outcome && (
        <p className="hint">
          This job is no longer running — the page below is its last known state.
        </p>
      )}
      {status === "finished" && outcome && (
        <div className="setting-block">
          <p className={historyStateClass(outcome) ?? "hint"}>
            {historyStateLabel(outcome)} {formatElapsed(outcome.finished_at)}, after{" "}
            {chapterTime(Math.max(0, outcome.finished_at - outcome.started_at))}.
          </p>
          <HistoryDetail h={outcome} outputButton={false} />
        </div>
      )}
      {error && <div className="error">{error}</div>}

      <dl className="lib-props">
        <dt>State</dt>
        <dd>{outcome ? outcome.state : job.state}</dd>
        <dt>Library</dt>
        <dd className="path-dim cell-wrap">{jobLibraries(job)}</dd>
        {/* The last live snapshot's bar is stale once the outcome is in —
            an encode's would still read "Checking quality…" — and the
            outcome above already carries the tally. */}
        {!outcome && (
          <>
            <dt>Progress</dt>
            <dd>
              <Progress
                done={done}
                total={total}
                pct={job.percent}
                renderLabel={(d, t, pct) => jobProgressLabel(job, d, t, pct)}
              />
            </dd>
          </>
        )}
        <dt>Current file</dt>
        <dd className="path-dim cell-wrap">
          {job.current_file ? job.current_file.split("/").pop() : "—"}
        </dd>
        <dt>Started</dt>
        <dd className="path-dim" title={new Date(job.started_at * 1000).toLocaleString()}>
          {formatElapsed(job.started_at)}
        </dd>
        {job.error && (
          <>
            <dt>Error</dt>
            <dd className="error">{job.error}</dd>
          </>
        )}
      </dl>

      {/* Once the job's history row turns up, its saved output replaces
          the live tail: the tail stopped at the last poll before the job
          finished, and may have missed the end of it. */}
      {outcome && canReadOutput(outcome) ? (
        <SavedOutput id={outcome.id} />
      ) : (
        // Worded for every kind: only some capture output (jobLogTail,
        // jobs.go), and a kind list here would drift from that switch.
        <pre className="log-tail">{log || "No output returned at this time."}</pre>
      )}
      {kind === "artwork" && !outcome && <AlbumArtLink />}
      {kind === "similar" && (
        // A similar run's output is its report, not a log.
        <p className="hint">
          The results are saved as a report:{" "}
          <a href={dupHash("similar", similarNoun(job.title))}>
            Find duplicates › Similar
          </a>
          .
        </p>
      )}
    </div>
  );
}
