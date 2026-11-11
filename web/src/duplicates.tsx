import { useCallback, useEffect, useMemo, useState } from "react";
import {
  api,
  DuplicatesResponse,
  formatSize,
  formatSpan,
  Library,
  MediaFile,
  MediaKind,
  Selector,
  SessionInfo,
  SimilarMember,
  SimilarResponse,
} from "./api";
import { GridThumb } from "./components";
import { DeleteModal } from "./deletefiles";
import { MoveModal } from "./movefiles";
import { OrganizeModal } from "./organize";
import { DUP_KIND, dupHash, DupMode, DupNoun } from "./routes";

// KIND_LABEL names each kind in the page's own sentences ("No similar
// images found."); NOUN_LABEL is the kind control's button text.
const KIND_LABEL: Record<MediaKind, string> = {
  photo: "images",
  video: "videos",
  audio: "audio",
};
const NOUN_LABEL: Record<DupNoun, string> = { images: "Images", videos: "Videos", audio: "Audio" };

// MODE_SUBTITLE is each finder's one plain-language line. The helper tool
// behind Similar is never named here: this is product UI, and the only
// place it is named is where admins already see helper tools listed.
const MODE_SUBTITLE: Record<DupMode, string> = {
  identical: "Exact copies, always up to date. Most space reclaimable first.",
  similar: "Resized, re-encoded or converted copies, from the last scan. Largest groups first.",
};

// ViewGroup is one group as the shared body renders it, whichever finder
// produced it. score is set only on a similar photo member.
type ViewGroup = { key: string; head: string; files: SimilarMember[] };

// durationLabel renders seconds as m:ss (or h:mm:ss) for the details column.
function durationLabel(seconds?: number): string {
  if (seconds == null) return "";
  const s = Math.round(seconds);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  const mm = h > 0 ? String(m).padStart(2, "0") : String(m);
  return `${h > 0 ? `${h}:` : ""}${mm}:${String(sec).padStart(2, "0")}`;
}

// fileDetails collects the "which copy to keep" facts for one file, kind by
// kind: dimensions for photos/videos, duration and codecs for videos/audio,
// always the date and rating when present.
function fileDetails(f: MediaFile): string[] {
  const out: string[] = [];
  if (f.width && f.height) out.push(`${f.width}×${f.height}`);
  if (f.type !== "photo" && f.duration != null) out.push(durationLabel(f.duration));
  // Codecs usually explain a similar pair's size gap (hevc vs h264). Photos
  // need none: the extension already says what the file is.
  if (f.type === "video") {
    const c = [f.video_codec, f.audio_codec].filter(Boolean).join(" / ");
    if (c) out.push(c);
  } else if (f.type === "audio" && f.audio_codec) {
    out.push(f.audio_codec);
  }
  if (f.date) out.push(f.date);
  if (f.rating != null) out.push(`★${f.rating}`);
  return out;
}

// compileRegex turns the user's pattern into a case-insensitive matcher.
// It is a real JavaScript regex, but glob-style input (the * wildcard, as in
// the *temp* example) is forgiven: if the raw pattern will not compile, we
// retry with every * widened to .* so the common case just works. Returns
// null for an empty or unfixable pattern.
function compileRegex(pattern: string): RegExp | null {
  const p = pattern.trim();
  if (!p) return null;
  try {
    return new RegExp(p, "i");
  } catch {
    try {
      return new RegExp(p.replace(/\*/g, ".*"), "i");
    } catch {
      return null;
    }
  }
}

// regexSelection computes which file ids a pattern selects across every
// group. When preventAll is set, a group whose files ALL match keeps its
// first file unchecked, so a pattern can never queue every copy of a file
// for deletion — the whole point of the guard. Matching is unanchored
// (RegExp.test), so `temp` matches any path containing it.
function regexSelection(
  groups: ViewGroup[],
  re: RegExp,
  preventAll: boolean,
): Set<string> {
  const next = new Set<string>();
  for (const g of groups) {
    const matched = g.files.filter((f) => re.test(f.path));
    const keepUnchecked =
      preventAll && matched.length === g.files.length && g.files.length > 0;
    // Drop the first matched file when the whole group matched, leaving at
    // least one copy unchecked.
    for (const f of keepUnchecked ? matched.slice(1) : matched) next.add(f.id);
  }
  return next;
}

// RegexSelectModal collects a path pattern and the "leave one per group"
// guard, previews how many files it will select, and applies it (replacing
// the current selection).
function RegexSelectModal({
  groups,
  onApply,
  onClose,
}: {
  groups: ViewGroup[];
  onApply: (ids: Set<string>) => void;
  onClose: () => void;
}) {
  const [pattern, setPattern] = useState("");
  const [preventAll, setPreventAll] = useState(true);

  const re = useMemo(() => compileRegex(pattern), [pattern]);
  const invalid = pattern.trim() !== "" && re === null;

  const { matched, willSelect } = useMemo(() => {
    if (!re) return { matched: 0, willSelect: 0 };
    let m = 0;
    for (const g of groups) m += g.files.filter((f) => re.test(f.path)).length;
    return { matched: m, willSelect: regexSelection(groups, re, preventAll).size };
  }, [re, preventAll, groups]);

  const apply = () => {
    if (!re) return;
    onApply(regexSelection(groups, re, preventAll));
    onClose();
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Select by path regex</span>
          <div className="modal-actions">
            <button onClick={apply} disabled={!re}>
              Select {willSelect} file{willSelect === 1 ? "" : "s"}
            </button>
            <button className="modal-close" onClick={onClose} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        <div className="edit-form">
          <label className="edit-field">
            <span>Path regex</span>
            <input
              autoFocus
              value={pattern}
              placeholder="e.g. *temp*"
              onChange={(e) => setPattern(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && re) apply();
              }}
            />
          </label>
          <div className="dup-regex-hint">
            Case-insensitive, matched anywhere in the library-relative path.
            A <code>*</code> works as a wildcard (<code>*temp*</code>); full
            regex is also accepted (<code>\.tmp$</code>, <code>^2024/</code>).
          </div>
          {invalid && <div className="empty">Not a valid pattern.</div>}
          <label className="dup-regex-guard">
            <input
              type="checkbox"
              checked={preventAll}
              onChange={(e) => setPreventAll(e.target.checked)}
            />
            <span>
              Prevent selecting all items in a group (always leave at least one
              copy unchecked)
            </span>
          </label>
          {re && (
            <div className="dup-regex-preview">
              {matched} file{matched === 1 ? "" : "s"} match
              {matched !== willSelect && (
                <> · {willSelect} selected after the guard</>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

// DuplicatesView is the duplicate finder page: a kind control, then one of
// two finders feeding the same groups body. Identical groups files sharing
// a content signature, straight from the index; Similar reads the last
// saved perceptual scan (GET /api/tools/similar), which an admin reruns
// with Rescan. Results span libraries the caller can read; every action is
// gated per file on write access by the server.
export function DuplicatesView({
  mode,
  noun,
  libs,
  session,
  onNavigate,
}: {
  mode: DupMode;
  noun: DupNoun;
  libs: Library[];
  session: SessionInfo;
  onNavigate: (hash: string) => void;
}) {
  const kind: MediaKind = DUP_KIND[noun];
  return (
    <div className="duplicates">
      <h2 className="dup-title">Find duplicates · {mode === "identical" ? "Identical" : "Similar"}</h2>
      <div className="dup-subtitle">{MODE_SUBTITLE[mode]}</div>
      <div className="dup-kind">
        <div className="seg-toggle" role="group" aria-label="Media kind">
          {(Object.keys(NOUN_LABEL) as DupNoun[]).map((n) => (
            <button
              key={n}
              className={n === noun ? "active" : ""}
              aria-pressed={n === noun}
              onClick={() => onNavigate(dupHash(mode, n))}
            >
              {NOUN_LABEL[n]}
            </button>
          ))}
        </div>
      </div>
      {/* Keyed on the kind so switching drops the selection, the report
          and any poll along with the finder that owned them. */}
      {mode === "identical" ? (
        <IdenticalFinder key={kind} kind={kind} libs={libs} session={session} />
      ) : (
        <SimilarFinder key={kind} kind={kind} libs={libs} session={session} />
      )}
    </div>
  );
}

// IdenticalFinder feeds the body from /tools/duplicates: exact copies,
// computed on every load, so it is never stale.
function IdenticalFinder({
  kind,
  libs,
  session,
}: {
  kind: MediaKind;
  libs: Library[];
  session: SessionInfo;
}) {
  const [data, setData] = useState<DuplicatesResponse>();
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);

  const load = useCallback(() => {
    setLoading(true);
    setError("");
    api
      .duplicates(kind)
      .then(setData)
      .catch((e) => setError(String(e.message ?? e)))
      .finally(() => setLoading(false));
  }, [kind]);
  useEffect(load, [load]);

  const groups = useMemo<ViewGroup[]>(
    () =>
      (data?.groups ?? []).map((g) => ({
        key: g.csig,
        head: `${g.files.length} copies · ${formatSize(g.files[0].size)} each · ${formatSize(
          g.files[0].size * (g.files.length - 1),
        )} reclaimable`,
        files: g.files,
      })),
    [data],
  );

  if (loading && !data) return <div className="empty">Finding duplicates…</div>;
  if (error) return <div className="empty">{error}</div>;
  if (!data) return null;
  return (
    <GroupsBody
      kind={kind}
      groups={groups}
      counts={`${data.group_count} groups · ${data.file_count} files`}
      empty={`No duplicate ${KIND_LABEL[kind]} found.`}
      libs={libs}
      session={session}
      onChanged={load}
    />
  );
}

// SIMILAR_JOB_ID is the one similar run's id on /api/jobs, whichever kind
// it is scanning (one run server-wide at a time).
const SIMILAR_JOB_ID = "similar:global";
// SIMILAR_POLL_MS paces the /api/jobs poll while a scan runs. A scan takes
// minutes, so a slow poll costs nothing a user would notice.
const SIMILAR_POLL_MS = 3000;

// TOLERANCE describes the one tolerance a kind's scan takes: photo
// max_difference and video tolerance, each with the helper's own default.
// Audio takes none from the UI.
const TOLERANCE: Partial<
  Record<MediaKind, { field: "max_difference" | "tolerance"; max: number; def: number; hint: string }>
> = {
  photo: {
    field: "max_difference",
    max: 40,
    def: 5,
    hint: "How different two images may be and still match (0–40, default 5).",
  },
  video: {
    field: "tolerance",
    max: 20,
    def: 10,
    hint: "How different two videos may be and still match (0–20, default 10).",
  },
};

// SimilarFinder feeds the body from the last saved scan. The report is not
// rewritten as the user cleans up: deleted members simply stop resolving
// (gone), and a group left with one member disappears. While a rescan
// runs, the previous report stays on screen and usable.
function SimilarFinder({
  kind,
  libs,
  session,
}: {
  kind: MediaKind;
  libs: Library[];
  session: SessionInfo;
}) {
  const [data, setData] = useState<SimilarResponse>();
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  // running is ours as well as the server's: set the moment a start is
  // accepted, so the poll begins without waiting for a reload.
  const [running, setRunning] = useState(false);
  const [startError, setStartError] = useState("");
  // What the last run we watched ended as, when it saved nothing.
  const [outcome, setOutcome] = useState("");
  const tol = TOLERANCE[kind];
  const [tolerance, setTolerance] = useState<number>();

  const load = useCallback(() => {
    setLoading(true);
    setError("");
    return api
      .similar(kind)
      .then((d) => {
        setData(d);
        setRunning(d.running);
      })
      .catch((e) => setError(String(e.message ?? e)))
      .finally(() => setLoading(false));
  }, [kind]);
  useEffect(() => {
    load();
  }, [load]);

  // While a scan runs, watch /api/jobs rather than re-resolving the whole
  // report every tick. When the run leaves the live list, reload — a new
  // report if it succeeded — and, if it saved nothing, say why from its
  // history row (whose error only an admin is shown).
  useEffect(() => {
    if (!running) return;
    let stopped = false;
    const tick = async () => {
      try {
        const res = await api.jobs();
        if (stopped || res.jobs.some((j) => j.id === SIMILAR_JOB_ID)) return;
        const last = res.history?.find((h) => h.job_id === SIMILAR_JOB_ID);
        if (last?.state === "failed") setOutcome(last.error || "The scan failed; the previous report is unchanged.");
        else if (last?.state === "cancelled") setOutcome("The scan was cancelled; the previous report is unchanged.");
        setRunning(false);
        load();
      } catch {
        // A missed tick is retried by the next one.
      }
    };
    const t = window.setInterval(tick, SIMILAR_POLL_MS);
    return () => {
      stopped = true;
      window.clearInterval(t);
    };
  }, [running, load]);

  const rescan = () => {
    setStartError("");
    setOutcome("");
    const value = tolerance ?? (tol ? (data?.params?.[tol.field] ?? tol.def) : undefined);
    api
      .similarStart({ kind, ...(tol && value != null ? { [tol.field]: value } : {}) })
      .then(() => setRunning(true))
      .catch((e) => setStartError(String(e.message ?? e)));
  };

  const groups = useMemo<ViewGroup[]>(
    () =>
      (data?.groups ?? []).map((g) => ({
        key: g.members.map((m) => m.id).join(","),
        head: `${g.members.length} similar files · ${formatSize(
          g.members.reduce((n, m) => n + m.size, 0),
        )} total`,
        files: g.members,
      })),
    [data],
  );

  if (loading && !data) return <div className="empty">Loading the last report…</div>;
  if (error) return <div className="empty">{error}</div>;
  if (!data) return null;

  const hasReport = !!data.created_at;
  const tolValue = tolerance ?? (tol ? (data.params?.[tol.field] ?? tol.def) : 0);
  return (
    <>
      <div className="dup-report">
        {hasReport ? (
          <div>
            Report from {new Date(data.created_at!).toLocaleString()}
            {data.scan_seconds ? ` (scan took ${formatSpan(data.scan_seconds)})` : ""} · {data.group_count} group
            {data.group_count === 1 ? "" : "s"}
            {/* What "similar" meant for this report, not what the box beside
                Rescan now holds. A stored 0 is omitted and means the default. */}
            {tol && (
              <>
                {" "}
                · tolerance {data.params?.[tol.field] || tol.def}
                {data.params?.[tol.field] ? "" : " (default)"}
              </>
            )}
            {data.created_by && <> · run by {data.created_by}</>}
          </div>
        ) : (
          <div>
            {session.admin
              ? "No report yet — run a scan to make one."
              : "No report yet — an admin can run one."}
          </div>
        )}
        {data.gone > 0 && (
          <div className="dup-report-note">
            {data.gone} file{data.gone === 1 ? "" : "s"} from this report{" "}
            {data.gone === 1 ? "has" : "have"} since been removed.
          </div>
        )}
        {session.admin && (
          <div className="dup-rescan">
            {tol && (
              <label className="dup-tolerance" title={tol.hint}>
                <span>Tolerance</span>
                <input
                  type="number"
                  min={0}
                  max={tol.max}
                  value={tolValue}
                  disabled={running || !data.available}
                  onChange={(e) => {
                    const n = Math.round(Number(e.target.value));
                    if (Number.isFinite(n)) setTolerance(Math.min(tol.max, Math.max(0, n)));
                  }}
                />
              </label>
            )}
            <button onClick={rescan} disabled={running || !data.available}>
              {running ? "Scanning…" : hasReport ? "Rescan" : "Scan"}
            </button>
            {running && (
              <span className="dup-report-note">
                (see <a href="#/settings/jobs">Jobs</a>)
              </span>
            )}
            {!data.available && (
              <span className="dup-report-note">
                Similar matching isn't available on this server — a helper tool is missing
                (Settings › Server).
              </span>
            )}
          </div>
        )}
        {!session.admin && running && (
          <div className="dup-report-note">A new scan is running; this report stays until it finishes.</div>
        )}
        {startError && <div className="dup-report-error">{startError}</div>}
        {outcome && <div className="dup-report-error">{outcome}</div>}
      </div>
      {hasReport && (
        <GroupsBody
          kind={kind}
          groups={groups}
          counts={`${data.group_count} groups · ${data.file_count} files`}
          empty={`No similar ${KIND_LABEL[kind]} found.`}
          showSize
          libs={libs}
          session={session}
          onChanged={load}
        />
      )}
    </>
  );
}

// GroupsBody is the part both finders share: the per-file checkboxes, the
// Select menu (pattern-based selection), and an Actions menu that reuses
// the list-view bulk modals (move, organize, delete) over a Selector{ids}.
function GroupsBody({
  kind,
  groups,
  counts,
  empty,
  showSize,
  libs,
  session,
  onChanged,
}: {
  kind: MediaKind;
  groups: ViewGroup[];
  // The selection bar's text with nothing selected.
  counts: string;
  empty: string;
  // Similar copies differ in size, so each member shows its own; identical
  // ones share one size, named in the group head instead.
  showSize?: boolean;
  libs: Library[];
  session: SessionInfo;
  // After a mutating action: the finder refetches (a delete/move can empty
  // or shrink groups).
  onChanged: () => void;
}) {
  const [selected, setSelected] = useState<Set<string>>(new Set());

  // At most one modal is open at a time.
  const [showRegex, setShowRegex] = useState(false);
  const [showDelete, setShowDelete] = useState(false);
  const [showOrganize, setShowOrganize] = useState(false);
  // The selection's one library, or "" when it spans several — MoveModal's
  // sourceLibrary, which also decides whether to_library is sent.
  const [moveSource, setMoveSource] = useState<string | null>(null);

  const libName = useMemo(() => {
    const m = new Map(libs.map((l) => [l.id, l.name] as const));
    return (id: string) => m.get(id) ?? id;
  }, [libs]);

  const toggle = (id: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  const selCount = selected.size;
  const actionSelector: Selector = useMemo(() => ({ ids: [...selected] }), [selected]);

  // Libraries this caller may move files *into* or organize: the mount is
  // writable AND the caller holds admin on it (Library.writable reports only
  // the mount, not the caller's role — mirrors App.moveTargets and
  // identity.canWrite). The selection is a single kind here (the tool's), so
  // the destination just has to be able to hold that kind.
  const canWriteLib = (l: Library) =>
    session.admin || session.roles?.[l.id] === "admin";
  const holdsKind = (l: Library) => l.type === kind || l.type === "mixed";
  const moveTargets = useMemo(
    () => libs.filter((l) => l.mounted && l.writable && canWriteLib(l) && holdsKind(l)),
    [libs, kind, session],
  );
  const canOrganize = useMemo(
    () =>
      moveTargets.some((l) => l.structure), // some writable target has a template
    [moveTargets],
  );

  const onAction = (v: string) => {
    if (selCount === 0) return;
    if (v === "move") {
      const libOf = new Map(groups.flatMap((g) => g.files.map((f) => [f.id, f.library] as const)));
      const selLibs = new Set([...selected].map((id) => libOf.get(id) ?? ""));
      setMoveSource(selLibs.size === 1 ? [...selLibs][0] : "");
    } else if (v === "organize") setShowOrganize(true);
    else if (v === "delete") setShowDelete(true);
  };

  const afterMutation = () => {
    setSelected(new Set());
    setShowDelete(false);
    setShowOrganize(false);
    setMoveSource(null);
    onChanged();
  };

  return (
    <>
      <div className="selection-bar">
        <span className="sel-count">{selCount > 0 ? `${selCount} selected` : counts}</span>
        <select
          className="sel-action"
          value=""
          disabled={groups.length === 0}
          onChange={(e) => {
            if (e.target.value === "regex") setShowRegex(true);
          }}
        >
          <option value="">Select…</option>
          <option value="regex">Path regex…</option>
        </select>
        <select
          className="sel-action"
          value=""
          onChange={(e) => onAction(e.target.value)}
        >
          <option value="">Actions…</option>
          {moveTargets.length > 0 && (
            <option value="move" disabled={selCount === 0}>
              Move to folder…
            </option>
          )}
          {canOrganize && (
            <option value="organize" disabled={selCount === 0}>
              Organize…
            </option>
          )}
          <option disabled>──────────</option>
          <option value="delete" disabled={selCount === 0}>
            Delete…
          </option>
        </select>
        {selCount > 0 && <button onClick={() => setSelected(new Set())}>Clear</button>}
      </div>

      {groups.length === 0 && <div className="empty placeholder">{empty}</div>}

      {groups.map((g) => (
        <div className="dup-group" key={g.key}>
          <div className="dup-group-head">{g.head}</div>
          <ul className="dup-files">
            {g.files.map((f) => (
              <li className="dup-file" key={f.id}>
                <input
                  type="checkbox"
                  checked={selected.has(f.id)}
                  onChange={() => toggle(f.id)}
                />
                <a
                  className="dup-thumb"
                  href={`#/file/${f.id}`}
                  title="Open file"
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  <GridThumb file={f} width={160} />
                </a>
                <div className="dup-file-main">
                  <a
                    className="dup-file-path"
                    href={`#/file/${f.id}`}
                    title={f.path}
                    target="_blank"
                    rel="noopener noreferrer"
                  >
                    {f.path}
                  </a>
                  <div className="dup-file-meta">
                    <span className="dup-lib">{libName(f.library)}</span>
                    {showSize && <span className="dup-detail">{formatSize(f.size)}</span>}
                    {fileDetails(f).map((d, i) => (
                      <span key={i} className="dup-detail">
                        {d}
                      </span>
                    ))}
                    {/* Photos only: video and audio scans carry no
                        per-file score, and a missing one is not 0. */}
                    {kind === "photo" && f.score != null && (
                      <span
                        className="dup-score"
                        title="How different this image is from the others in its group: 0 is visually the same"
                      >
                        difference {f.score}
                      </span>
                    )}
                  </div>
                </div>
              </li>
            ))}
          </ul>
        </div>
      ))}

      {showRegex && (
        <RegexSelectModal
          groups={groups}
          onApply={(ids) => setSelected(ids)}
          onClose={() => setShowRegex(false)}
        />
      )}
      {showOrganize && (
        <OrganizeModal
          selector={actionSelector}
          onClose={() => setShowOrganize(false)}
          onDone={afterMutation}
        />
      )}
      {moveSource !== null && (
        <MoveModal
          selector={actionSelector}
          libs={moveTargets}
          sourceLibrary={moveSource}
          onClose={() => setMoveSource(null)}
          onDone={afterMutation}
        />
      )}
      {showDelete && (
        <DeleteModal
          selector={actionSelector}
          onClose={() => setShowDelete(false)}
          onDone={afterMutation}
        />
      )}
    </>
  );
}
