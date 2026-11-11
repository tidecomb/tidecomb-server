import { useEffect, useState } from "react";
import { api, Library, MoveMove, MoveResult, MoveSummary, Selector } from "./api";
import { BatchOutcome, TreeDir, useTreeState } from "./components";

// Human-readable labels for the machine status codes the server returns
// for a file that will not move. Two are unique to an explicit
// destination (organize never sees them), and no_structure is absent on
// purpose: a chosen destination needs no structure template.
const STATUS_LABELS: Record<string, string> = {
  already_in_place: "already in that folder",
  dest_exists: "a different file is already there",
  no_access: "no write access",
  offline: "library is offline",
  not_writable: "library is read-only",
  wrong_kind: "the destination library cannot hold this kind of file",
  bad_dest: "the destination exists but is not a folder",
  error: "could not compute a destination",
};

const statusLabel = (m: MoveMove) =>
  m.status === "error" && m.reason ? m.reason : STATUS_LABELS[m.status] ?? m.status;

// destError mirrors cleanDestDir (internal/server/filemove.go) so a typed
// path is rejected here rather than costing a round trip per keystroke.
// The dot-segment rule is the load-bearing one: the scan walk skips
// dot-prefixed directories, so a file moved into one would vanish from the
// index on the next scan.
export function destError(dir: string): string {
  const d = dir.trim();
  if (d === "" || d === ".") return "";
  if (d.startsWith("/")) return "Use a folder inside the library, not an absolute path.";
  for (const seg of d.split("/")) {
    if (seg === "" || seg === ".") continue; // redundant // and ./ are fine
    if (seg === "..") return 'The folder cannot contain ".." segments.';
    if (seg.startsWith("."))
      return `The folder cannot contain a dot-prefixed segment ("${seg}") — scans skip those.`;
  }
  return "";
}

// previewKey identifies the destination a summary was computed for, so an
// edit to any part of it visibly invalidates the preview.
const previewKey = (destDir: string, lib: string, rename: boolean) =>
  `${lib}\n${destDir.trim()}\n${rename}`;

// MoveModal picks a destination folder for the selected files and moves
// them there, preserving record ids. It is the general form of
// OrganizeModal: organize renders the destination from the library's
// structure template, this one takes an explicit path.
//
// Unlike every other bulk modal, the summary depends on state the user
// edits *inside* the dialog, so it is fetched on an explicit Preview rather
// than in an effect — a per-keystroke fetch would need debouncing and a
// stale-response guard to no benefit. Choosing a folder in the tree counts
// as a Preview, since that is a discrete act rather than typing.
export function MoveModal({
  selector,
  libs,
  sourceLibrary,
  onClose,
  onDone,
}: {
  selector: Selector;
  // Libraries offered as destinations: mounted, on a writable mount, and
  // writable by this caller. App filters them (see moveTargets).
  libs: Library[];
  // The one library every selected file lives in, or "" when the selection
  // spans libraries (or is not known). It is not just a label: a move to
  // sourceLibrary omits to_library, and the server reads an empty
  // to_library as "each file stays in its own library" — so naming one
  // library for a mixed selection would scatter it. With "" there is no
  // default and the user must choose a destination.
  sourceLibrary: string;
  onClose: () => void;
  // destLibrary is reported back so App can refresh both trees — the
  // destination folder may not have existed before this move.
  onDone: (result: MoveResult, destLibrary: string) => void;
}) {
  const [destLib, setDestLib] = useState(() =>
    libs.some((l) => l.id === sourceLibrary)
      ? sourceLibrary
      : libs.length === 1 // no dropdown is shown, so there is nothing to choose
        ? libs[0].id
        : "",
  );
  const [destDir, setDestDir] = useState("");
  const [rename, setRename] = useState(false);
  const [summary, setSummary] = useState<MoveSummary>();
  const [shownFor, setShownFor] = useState("");
  const [error, setError] = useState("");
  const [previewing, setPreviewing] = useState(false);
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<MoveResult>();
  const [acknowledged, setAcknowledged] = useState(false);

  // The picker drives its own tree: useTreeState is a self-contained hook,
  // so this instance is independent of the sidebar's. Sharing App's would
  // make expanding a folder here expand it there.
  const tree = useTreeState();
  useEffect(() => {
    if (destLib && !tree.libOpen[destLib]) tree.toggleLib(destLib);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [destLib]);

  const sameLibrary = sourceLibrary !== "" && destLib === sourceLibrary;
  const dirErr = destError(destDir);
  const key = previewKey(destDir, destLib, rename);
  const stale = summary !== undefined && shownFor !== key;

  // Once files have moved, dismissing must refresh (onDone) rather than
  // discard; before that it just closes.
  const dismiss = () => (result ? onDone(result, destLib) : onClose());

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  // Explicit args rather than the state above: choosing a tree node
  // previews in the same tick it sets the path.
  const preview = async (dir: string, lib: string, ren: boolean) => {
    if (!lib || destError(dir)) return;
    setPreviewing(true);
    setError("");
    try {
      const s = await api.moveSummary(selector, {
        destDir: dir,
        toLibrary: sourceLibrary !== "" && lib === sourceLibrary ? undefined : lib,
        onConflict: ren ? "rename" : "fail",
      });
      setSummary(s);
      setShownFor(previewKey(dir, lib, ren));
    } catch (e) {
      setSummary(undefined);
      setError(String((e as Error).message ?? e));
    } finally {
      setPreviewing(false);
    }
  };

  const run = async () => {
    setRunning(true);
    setError("");
    try {
      const res = await api.move(selector, {
        destDir,
        toLibrary: sameLibrary ? undefined : destLib,
        onConflict: rename ? "rename" : "fail",
      });
      console.info("move result", res);
      if (res.failed.length > 0) {
        setResult(res);
      } else {
        onDone(res, destLib);
      }
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setRunning(false);
    }
  };

  const chooseDir = (path: string) => {
    setDestDir(path);
    void preview(path, destLib, rename);
  };

  const chooseLib = (id: string) => {
    setDestLib(id);
    setDestDir("");
    setSummary(undefined);
    setShownFor("");
  };

  const planned = summary?.planned ?? 0;
  const moves = summary?.moves ?? [];
  const capped = summary?.capped ?? false;
  // A query selection is files the user never saw listed, so the count
  // alone is not informed consent — the same reasoning as the delete modal.
  const needsAck = !!selector.query;
  const blocked =
    !destLib ||
    running ||
    previewing ||
    !summary ||
    stale ||
    !!dirErr ||
    planned === 0 ||
    capped ||
    (needsAck && !acknowledged);

  const destLabel = destDir.trim() === "" ? "the library root" : destDir.trim();

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal move-modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {result ? "Move — some files failed" : "Move selected files"}
          </span>
          <div className="modal-actions">
            {!result &&
              (summary && !stale ? (
                <button onClick={run} disabled={blocked}>
                  {running ? "Moving…" : `Move ${planned} file${planned === 1 ? "" : "s"}`}
                </button>
              ) : (
                <button
                  onClick={() => preview(destDir, destLib, rename)}
                  disabled={previewing || !!dirErr || !destLib}
                >
                  {previewing ? "Checking…" : "Preview"}
                </button>
              ))}
            {result && <button onClick={() => onDone(result, destLib)}>Done</button>}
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
          >
            {result.renamed > 0 && (
              <>
                {" "}
                {result.renamed} landed on a new name because something was already there.
              </>
            )}
          </BatchOutcome>
        ) : (
          <div className="edit-form move-form">
            {libs.length > 1 && (
              <label className="edit-field">
                <span>Destination library</span>
                <select value={destLib} onChange={(e) => chooseLib(e.target.value)}>
                  {destLib === "" && (
                    <option value="" disabled>
                      Choose a library…
                    </option>
                  )}
                  {libs.map((l) => (
                    <option key={l.id} value={l.id}>
                      {l.name}
                      {sourceLibrary !== "" && l.id === sourceLibrary ? " (current)" : ""}
                    </option>
                  ))}
                </select>
              </label>
            )}

            {destLib === "" ? (
              // A selection spanning libraries has no default: guessing one
              // would move files the user meant to send elsewhere.
              <div className="bulk-note">
                The selected files are in different libraries — choose a destination library.
              </div>
            ) : (
              <>
                <div className="move-picker">
                  <div
                    className={destDir.trim() === "" ? "dir picked" : "dir"}
                    onClick={() => chooseDir("")}
                  >
                    <span className="caret" />
                    {libs.find((l) => l.id === destLib)?.name ?? destLib}
                  </div>
                  {tree.roots[destLib] ? (
                    <ul className="tree">
                      {tree.roots[destLib].map((c) => (
                        <TreeDir
                          key={c.path}
                          library={destLib}
                          node={c}
                          depth={0}
                          activePrefix={destDir.trim()}
                          tree={tree}
                          onSelect={chooseDir}
                        />
                      ))}
                    </ul>
                  ) : (
                    <div className="empty">Loading folders…</div>
                  )}
                </div>

                <label className="edit-field">
                  <span>Folder (library-relative — it is created if it does not exist)</span>
                  <input
                    value={destDir}
                    placeholder="e.g. 2026/screenshots"
                    onChange={(e) => setDestDir(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" && !dirErr) void preview(destDir, destLib, rename);
                    }}
                  />
                </label>
                {dirErr && <div className="bulk-note danger">{dirErr}</div>}
              </>
            )}

            <label className="ack">
              <input
                type="checkbox"
                checked={rename}
                onChange={(e) => {
                  setRename(e.target.checked);
                }}
              />{" "}
              Rename if a file of that name is already there (otherwise it is left where it is)
            </label>

            {capped ? (
              // The summary of an oversized selection shows a plausible
              // plan the apply would refuse, so do not offer the button.
              <div className="bulk-note danger">
                Selection too large — narrow the filter. Move acts on at most {summary?.count} files
                at a time.
              </div>
            ) : !summary || stale ? (
              <div className="bulk-note">
                {stale
                  ? "Destination changed — preview again to see where these files would land."
                  : `Choose a folder above, then preview to see where the selected file(s) would land in ${destLabel}.`}
              </div>
            ) : (
              <div className="bulk-note">
                {planned > 0 ? (
                  <>
                    <b>{planned}</b> of {summary.count} selected file(s) will move into{" "}
                    <code>{destLabel}</code>
                    {!sameLibrary && <> in {libs.find((l) => l.id === destLib)?.name}</>}.
                    {!rename && (
                      <>
                        {" "}
                        Files that share a name with something already there are left alone — tick
                        rename above to move them under a new name.
                      </>
                    )}
                  </>
                ) : (
                  `None of the ${summary.count} selected file(s) can move there — see the reasons below.`
                )}
              </div>
            )}

            {needsAck && summary && !stale && !capped && planned > 0 && (
              <label className="ack">
                <input
                  type="checkbox"
                  checked={acknowledged}
                  onChange={(e) => setAcknowledged(e.target.checked)}
                />{" "}
                I understand that {planned} file{planned === 1 ? "" : "s"} matching the current
                filter will be moved.
              </label>
            )}

            {summary && !stale && (
              <ul className="batch-list organize-list">
                {moves.map((m) => (
                  <li key={m.id} className={m.status === "planned" ? "" : "muted"}>
                    <span className="path-dim">{m.from}</span>
                    {m.status === "planned" ? (
                      <>
                        {" → "}
                        <span>{m.to}</span>
                      </>
                    ) : (
                      <> — {statusLabel(m)}</>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
