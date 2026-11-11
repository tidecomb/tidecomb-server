import { useEffect, useRef, useState } from "react";
import {
  api,
  EncodeApplyItem,
  EncodeApplyJob,
  EncodeApplyResult,
  EncodeApplySummary,
  EncodingProfile,
  QualityCheckLevel,
  Selector,
} from "./api";
import { BatchOutcome, JobQueueHint } from "./components";

// Human-readable labels for the machine status codes the plan reports for
// a file that would not be re-encoded. The per-file refusals that need a
// real probe (unsupported container, no video stream, embedded cover art —
// internal/scan.ApplyProfileFile's own doc comment) only surface once the
// pass actually reaches that file, in the result's skipped/failed lists,
// which already carry a free-text reason and need no lookup here.
const STATUS_LABELS: Record<string, string> = {
  not_video: "not a video file",
  no_access: "no write access",
  offline: "library is offline",
  not_writable: "library is read-only",
};

// Where a quality check's report ends up. vidqc's report is saved as the
// encode job's output rather than summarized (vidqc quality-check item,
// decisions), so the popup has to say where to find it — before the run,
// while it runs, and after.
const QC_REPORT_WHERE = "The report is saved in this job's output under Job Queue → Recent.";

const QC_LEVEL_LABELS: Record<QualityCheckLevel, string> = {
  default: "Default",
  quick: "Quick",
};

const statusLabel = (it: EncodeApplyItem) =>
  it.reason ? it.reason : (STATUS_LABELS[it.status] ?? it.status);

// How often to ask the server how the pass is going — same interval as
// convertfiles.tsx and transcribebatch.tsx.
const POLL_MS = 1000;

const AUDIO_LABELS: Record<string, string> = {
  "": "Use the profile's own default",
  "128k": "128k",
  "160k": "160k",
  "192k": "192k",
  "256k": "256k",
};

// baseName/defaultEncodedName/overwriteName mirror
// internal/scan/applyprofile.go's own naming so the field this dialog
// shows before anyone clicks Encode is the name the server would pick.
// encodeTargetExt mirrors scan.EncodeTarget: an MP4-family file keeps
// its extension, except .mov, and every other container (.avi, .wmv,
// .flv, .mkv, …) is re-encoded into .mp4 — for both save verbs. The
// server forces that extension onto a typed name too, so this is the
// preview, not the guarantee.
const KEEP_EXT = new Set([".mp4", ".m4v", ".m4a", ".m4b"]);

function baseName(path: string): string {
  const slash = path.lastIndexOf("/");
  return slash < 0 ? path : path.slice(slash + 1);
}

function splitExt(path: string): [string, string] {
  const base = baseName(path);
  const dot = base.lastIndexOf(".");
  return dot > 0 ? [base.slice(0, dot), base.slice(dot)] : [base, ""];
}

function encodeTargetExt(path: string): string {
  const ext = splitExt(path)[1];
  return KEEP_EXT.has(ext.toLowerCase()) ? ext : ".mp4";
}

function defaultEncodedName(path: string): string {
  return `${splitExt(path)[0]} (encoded)${encodeTargetExt(path)}`;
}

function overwriteName(path: string): string {
  return `${splitExt(path)[0]}${encodeTargetExt(path)}`;
}

// EncodeApplyModal picks a stored encoding profile (video cutter item
// stage 4), previews which files in the selection would actually be
// re-encoded, and — on confirm — starts the detached serial pass and
// follows it to completion. Same summary→start→poll shape as
// TranscribeBatchModal, with the same Cancel affordance: this is the
// slowest write the product now offers (a re-encode, not a stream copy),
// so a pass over any real selection can run far longer than anyone wants
// to sit and watch, and closing this dialog does not stop it — only
// stops watching, the same policy every other detached action here takes.
//
// CRF and audio bitrate can be overridden for this run only, without
// touching the saved profile — the maintainer's own stated workflow
// ("adjust up/down based on content"), and whichever profile is picked
// pre-fills both fields rather than locking them (decision 3 of the
// encode UI overhaul tracker item).
//
// singleFile, passed only from detail.tsx's single-file "Encode…" entry,
// switches on the filename field + "Overwrite original" checkbox (decision
// 1 of that same item): unchecked (the default) saves the result as a new
// sibling file and leaves the original untouched; checking it snaps the
// field to the original filename and disables it, reverting to the plain
// overwrite-in-place behavior this dialog always had. The bulk
// selection-bar call site never passes singleFile and stays
// overwrite-only, unchanged (decision 2: save-as-new is single-file only).
export function EncodeApplyModal({
  selector,
  singleFile,
  path,
  onClose,
  onDone,
}: {
  selector: Selector;
  // The current file's own library-relative path — only meaningful (and
  // only passed) when singleFile is true, to seed the default "<name>
  // (encoded).<ext>" filename and the original name "Overwrite original"
  // snaps to.
  singleFile?: boolean;
  path?: string;
  onClose: () => void;
  // newFileId is set only after a save-as-new run succeeds — the id of the
  // second record the pass minted, so a caller that wants to show or
  // navigate to it can.
  onDone: (appliedAny: boolean, newFileId?: string) => void;
}) {
  const [profiles, setProfiles] = useState<EncodingProfile[]>();
  const [profileId, setProfileId] = useState("");
  // "" means no override (use the profile's own stored crf); otherwise a
  // stringified CRF number, matching a <select>'s own string value type.
  const [crf, setCrf] = useState("");
  const [audioBitrate, setAudioBitrate] = useState<EncodingProfile["audio_bitrate"]>("");
  const crfOverride = crf === "" ? undefined : Number(crf);
  // Save-as-new UI state — only ever read/shown when singleFile is true.
  // overwrite starts false: the default for this dialog is now "save a new
  // file", not silently overwrite the original.
  const [overwrite, setOverwrite] = useState(false);
  const [filename, setFilename] = useState(() => (path ? defaultEncodedName(path) : ""));
  const toggleOverwrite = (checked: boolean) => {
    setOverwrite(checked);
    if (!path) return;
    setFilename(checked ? overwriteName(path) : defaultEncodedName(path));
  };
  const [summary, setSummary] = useState<EncodeApplySummary>();
  const [error, setError] = useState("");
  const [job, setJob] = useState<EncodeApplyJob>();
  const [result, setResult] = useState<EncodeApplyResult>();
  // Whether the run actually in flight (or just finished) used save-as-new
  // — captured at the moment Encode was clicked, so a result screen's
  // wording can't be second-guessed by state the dialog no longer shows.
  const [ranSaveAsNew, setRanSaveAsNew] = useState(false);
  // The vidqc quality check: off by default, Default preselected once on.
  const [qcOn, setQcOn] = useState(false);
  const [qcLevel, setQcLevel] = useState<QualityCheckLevel>("default");
  // Captured at Encode like ranSaveAsNew, for the running/finished copy.
  const [ranQualityCheck, setRanQualityCheck] = useState(false);
  const polling = useRef<number>();

  // Load the available profiles once, pre-selecting the server's own
  // default (Settings > Server) when one is set — the same pointer the
  // web client's own settings-driven defaults already follow elsewhere —
  // and pre-filling CRF/audio bitrate from it, exactly as picking a
  // profile by hand does below (decision 3).
  useEffect(() => {
    let live = true;
    Promise.all([api.encodingProfiles(), api.settings()])
      .then(([{ profiles }, settings]) => {
        if (!live) return;
        setProfiles(profiles);
        const chosen = profiles.find((p) => p.id === settings.default_encoding_profile) ?? profiles[0];
        setProfileId(chosen?.id ?? "");
        if (chosen) {
          setCrf(String(chosen.crf));
          setAudioBitrate(chosen.audio_bitrate);
        }
      })
      .catch((e) => live && setError(String(e.message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  useEffect(() => {
    if (!profileId) return;
    api
      .encodeApplySummary(selector, profileId, {
        crf: crfOverride,
        audio_bitrate: audioBitrate || undefined,
      })
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector, profileId, crfOverride, audioBitrate]);

  useEffect(() => () => window.clearInterval(polling.current), []);

  const dismiss = () => (result ? onDone(result.applied > 0, result.new_id) : onClose());

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const run = async () => {
    setError("");
    const useSaveAsNew = !!singleFile && !overwrite;
    setRanSaveAsNew(useSaveAsNew);
    setRanQualityCheck(qcRequested);
    try {
      setJob(
        await api.encodeApply(selector, profileId, {
          crf: crfOverride,
          audio_bitrate: audioBitrate || undefined,
          ...(useSaveAsNew ? { save_as_new: true, filename: filename.trim() || undefined } : {}),
          ...(qcRequested ? { quality_check: qcLevel } : {}),
        }),
      );
    } catch (e) {
      setError(String((e as Error).message ?? e));
      return;
    }
    polling.current = window.setInterval(async () => {
      try {
        const j = await api.encodeApplyStatus();
        setJob(j);
        if (j.state !== "running") {
          window.clearInterval(polling.current);
          setResult(j.result ?? { requested: 0, applied: 0, skipped: [], failed: [] });
          if (j.error) setError(j.error);
        }
      } catch (e) {
        window.clearInterval(polling.current);
        setError(String((e as Error).message ?? e));
      }
    }, POLL_MS);
  };

  const cancel = async () => {
    try {
      setJob(await api.encodeApplyCancel());
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  const planned = summary?.planned ?? 0;
  const converting = summary?.converting ?? 0;
  const items = summary?.items ?? [];
  const running = !!job && !result;
  const currentPath = job?.current_file
    ? items.find((it) => it.id === job.current_file)?.path
    : undefined;
  // For a single file, save-as-new needs a real destination name — an
  // empty field would fall back to the server's own default anyway, but
  // disabling the button on it avoids a confusing "Encode" click that
  // silently ignores whatever was typed and deleted.
  const needsFilename = !!singleFile && !overwrite && filename.trim() === "";
  // The quality check is offered only when the server resolves the
  // selection to exactly one file — the server's own rule (422 otherwise),
  // so a bulk selection of one file qualifies too — and only by a server
  // that knows the check at all (quality_check_available present). When
  // the server cannot run it (no libvmaf) the control stays visible but
  // disabled with the server's reason, and a checkbox ticked earlier stops
  // counting rather than earning a 503.
  const qcOffered = summary?.quality_check_available !== undefined && summary.count === 1;
  const qcAvailable = summary?.quality_check_available === true;
  const qcRequested = qcOffered && qcAvailable && qcOn;
  const checkingQuality = job?.phase === "quality_check";

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">{result ? "Encode — finished" : "Encode"}</span>
          <div className="modal-actions">
            {!result && !running && (
              <button onClick={run} disabled={!summary || planned === 0 || !profileId || needsFilename}>
                {singleFile ? "Encode" : `Encode ${planned} file${planned === 1 ? "" : "s"}`}
              </button>
            )}
            {running && (
              <>
                <button disabled>
                  {checkingQuality
                    ? "Checking quality…"
                    : `Encoding ${job?.done ?? 0} of ${job?.total ?? planned}…`}
                </button>
                <button onClick={() => void cancel()}>Cancel</button>
              </>
            )}
            {result && (
              <button onClick={() => onDone(result.applied > 0, result.new_id)}>Done</button>
            )}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <>
            <BatchOutcome
              verb="Encoded"
              count={result.applied}
              requested={result.requested}
              skipped={result.skipped}
              failed={result.failed}
              labels={STATUS_LABELS}
            >
              {" "}
              {ranSaveAsNew ? (
                <>
                  The original file was left untouched
                  {result.new_path ? (
                    <>
                      ; the result was saved as{" "}
                      <span className="path-dim">{result.new_path}</span>
                    </>
                  ) : (
                    "; the result was saved as a new file"
                  )}
                  .
                  {result.new_id && (
                    <>
                      {" "}
                      <a href={`#/file/${result.new_id}`}>View the encoded file</a>.
                    </>
                  )}
                </>
              ) : (
                "Each file was rewritten in place; the original is retired to the library's trash."
              )}
            </BatchOutcome>
            {/* Streams no MP4 can carry, named per file by the apply's own
                probe — the same wording the plan row showed beforehand. */}
            {result.notes && result.notes.length > 0 && (
              <div className="edit-form">
                <div className="bulk-note">Dropped tracks (an MP4 cannot carry them), and the audio kept:</div>
                <ul className="batch-list organize-list">
                  {result.notes.map((n) => (
                    <li key={n.path}>
                      <span className="path-dim">{n.path}</span> — {n.reason}
                    </li>
                  ))}
                </ul>
              </div>
            )}
            {/* In an edit-form of its own, for BatchOutcome's padding. */}
            {ranQualityCheck && (
              <div className="edit-form">
                <div className="bulk-note">
                  {result.applied > 0 ? (
                    <>
                      The quality check's report — or why it stopped — is saved in this job's
                      output: open it from <a href="#/settings/jobs">Job Queue</a> → Recent.
                    </>
                  ) : (
                    "The quality check did not run, because the file was not encoded."
                  )}
                </div>
              </div>
            )}
          </>
        ) : !profiles ? (
          <div className="empty">Loading…</div>
        ) : profiles.length === 0 ? (
          <div className="empty">
            No encoding profiles are defined yet — create one from Settings &gt; Server first.
          </div>
        ) : (
          <div className="edit-form">
            <label>
              Profile
              <select
                value={profileId}
                onChange={(e) => {
                  const id = e.target.value;
                  setProfileId(id);
                  // Picking a profile pre-fills CRF/audio from its stored
                  // values but never locks them — both stay editable
                  // per-run (decision 3).
                  const p = profiles.find((pr) => pr.id === id);
                  if (p) {
                    setCrf(String(p.crf));
                    setAudioBitrate(p.audio_bitrate);
                  }
                }}
              >
                {profiles.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </select>
            </label>
            <label>
              CRF
              <input
                type="number"
                min={0}
                max={51}
                value={crf}
                placeholder="Use the profile's own default"
                onChange={(e) => setCrf(e.target.value)}
              />
            </label>
            <label>
              Audio bitrate
              <select
                value={audioBitrate}
                onChange={(e) => setAudioBitrate(e.target.value as EncodingProfile["audio_bitrate"])}
              >
                {Object.entries(AUDIO_LABELS).map(([v, label]) => (
                  <option key={v} value={v}>
                    {label}
                  </option>
                ))}
              </select>
            </label>

            {singleFile && (
              <>
                <label>
                  Save as
                  <input
                    value={filename}
                    disabled={overwrite}
                    onChange={(e) => setFilename(e.target.value)}
                  />
                </label>
                <label className="ack">
                  <input
                    type="checkbox"
                    checked={overwrite}
                    onChange={(e) => toggleOverwrite(e.target.checked)}
                  />{" "}
                  Overwrite original
                </label>
              </>
            )}

            {qcOffered && (
              <>
                <label className="ack">
                  <input
                    type="checkbox"
                    checked={qcOn && qcAvailable}
                    disabled={!qcAvailable || running}
                    onChange={(e) => setQcOn(e.target.checked)}
                  />{" "}
                  Check quality after encoding
                </label>
                {qcOn && qcAvailable && (
                  <label>
                    Check level
                    <select
                      value={qcLevel}
                      disabled={running}
                      onChange={(e) => setQcLevel(e.target.value as QualityCheckLevel)}
                    >
                      {Object.entries(QC_LEVEL_LABELS).map(([v, label]) => (
                        <option key={v} value={v}>
                          {label}
                        </option>
                      ))}
                    </select>
                  </label>
                )}
                <div className="bulk-note muted">
                  {qcAvailable
                    ? `Compares the result with the original (VMAF, PSNR, SSIM). Runs after the encode finishes and adds time. ${QC_REPORT_WHERE}`
                    : `Not available on this server: ${(summary?.quality_check_unavailable_reason || "it cannot run the check").replace(/\.$/, "")}.`}
                </div>
              </>
            )}

            <div className="bulk-note">
              {!summary ? (
                "Loading…"
              ) : planned > 0 ? (
                <>
                  {singleFile ? "This file" : `${planned} of ${summary.count} selected file(s)`} will
                  be re-encoded to {summary.profile.codec === "h264" ? "H.264" : "H.265"} (CRF{" "}
                  {summary.crf}, {summary.audio_bitrate || "192k"} audio)
                  {singleFile ? "" : ", one at a time"}.{" "}
                  {singleFile && !overwrite ? (
                    <>
                      The result is saved as a new file
                      {filename.trim() && <> ({filename.trim()})</>} — the original is left untouched.
                    </>
                  ) : (
                    <>This rewrites {singleFile ? "the file" : "each file"} in place and retires the original to the library's trash.</>
                  )}{" "}
                  It can take anywhere from minutes to hours depending on{" "}
                  {singleFile ? "the file" : "the selection"}, and closing this dialog does not stop
                  it.
                  {converting > 0 && (
                    <>
                      {" "}
                      <b>
                        {singleFile
                          ? "This file is not an .mp4 and"
                          : `${converting} of ${converting === planned ? "these" : "those"} ${
                              converting === 1 ? "is not an .mp4" : "are not .mp4"
                            } and`}{" "}
                        will also be converted to .mp4
                      </b>{" "}
                      as part of this — see below for which.
                    </>
                  )}
                </>
              ) : (
                `None of the ${summary.count} selected file(s) can be re-encoded — see the reasons below.`
              )}
              {summary?.capped &&
                " (Selection is very large; only the first files are shown — narrow it if the change is rejected.)"}
            </div>
            {running && (
              <div className="bulk-note muted">
                {checkingQuality
                  ? `Checking quality: ${currentPath ?? "…"}`
                  : `Now encoding: ${currentPath ?? "…"}`}
              </div>
            )}
            {running && ranQualityCheck && (
              <div className="bulk-note muted">
                {checkingQuality
                  ? "Comparing the result with the original — there is no progress to show until it finishes."
                  : "A quality check runs once the encode finishes."}{" "}
                {QC_REPORT_WHERE}
              </div>
            )}
            {running && <JobQueueHint />}
            <ul className="batch-list organize-list">
              {items.map((it) => (
                <li key={it.id} className={it.status === "planned" ? "" : "muted"}>
                  <span className="path-dim">{it.path}</span>
                  {it.status === "planned" && it.to && (
                    <>
                      {" "}
                      → <span className="path-dim">{it.to}</span>
                    </>
                  )}
                  {it.status !== "planned" ? (
                    <> — {statusLabel(it)}</>
                  ) : (
                    // A planned row's reason names streams an MP4 cannot
                    // carry (server indexedDropNote) — told before Encode.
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
