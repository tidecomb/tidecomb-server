import { useEffect, useRef, useState } from "react";
import { api, Library, Unauthorized } from "./api";
import { TreeDir, useTreeState } from "./components";
import { destError } from "./movefiles";

// chunkSize is how much of a file goes in one PATCH. Large enough that a
// multi-gigabyte video is not thousands of round trips, small enough that a
// dropped connection costs one chunk rather than the whole transfer — which
// is the entire reason the API is resumable.
const chunkSize = 8 * 1024 * 1024;

type Phase = "waiting" | "sending" | "done" | "duplicate" | "failed";

interface Item {
  file: File;
  sent: number;
  phase: Phase;
  detail: string; // placed path, or the reason it failed
  inbox: boolean;
}

// UploadModal sends files into a library.
//
// The destination is optional on purpose, and that is the point of the
// dialog rather than a detail of it. Left alone, the server applies the
// library's own placement policy: render its structure template, and fall
// back to the inbox for a file whose metadata cannot fill it. Choosing a
// folder overrides that for these files only — which is the thing a browser
// can do and a phone's share sheet cannot, since the person is right here
// with a folder tree in front of them.
export function UploadModal({
  libs,
  library,
  onClose,
  onDone,
}: {
  libs: Library[];
  library: string;
  onClose: () => void;
  onDone: (uploadedAny: boolean, library: string) => void;
}) {
  const [destLib, setDestLib] = useState(library);
  const [destDir, setDestDir] = useState("");
  const [items, setItems] = useState<Item[]>([]);
  const [running, setRunning] = useState(false);
  const [error, setError] = useState("");
  const [dragging, setDragging] = useState(false);
  const picker = useRef<HTMLInputElement>(null);
  // Its own tree instance, like MoveModal's: sharing the sidebar's would
  // make expanding a folder here expand it there.
  const tree = useTreeState();

  useEffect(() => {
    if (destLib && !tree.libOpen[destLib]) tree.toggleLib(destLib);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [destLib]);

  const dirErr = destError(destDir);
  const finished = items.length > 0 && items.every((i) => i.phase !== "waiting" && i.phase !== "sending");
  const uploadedAny = items.some((i) => i.phase === "done" || i.phase === "duplicate");

  const dismiss = () => (uploadedAny ? onDone(true, destLib) : onClose());

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      // Never dismiss mid-transfer on a stray Escape: the request would be
      // abandoned with bytes already staged.
      if (e.key === "Escape" && !running) dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const addFiles = (list: FileList | null) => {
    if (!list) return;
    const add: Item[] = Array.from(list).map((file) => ({
      file,
      sent: 0,
      phase: "waiting",
      detail: "",
      inbox: false,
    }));
    setItems((cur) => [...cur, ...add]);
  };

  const patch = (idx: number, up: Partial<Item>) =>
    setItems((cur) => cur.map((it, i) => (i === idx ? { ...it, ...up } : it)));

  // sendOne runs the three-call sequence for one file. Chunking is a while
  // loop over the server's reported offset rather than our own counter, so
  // a 409 resyncs instead of writing past a hole.
  const sendOne = async (idx: number, item: Item) => {
    const { file } = item;
    patch(idx, { phase: "sending", sent: 0 });
    const session = await api.createUpload(destLib, {
      filename: file.name,
      size: file.size,
      dest_dir: destDir.trim() || undefined,
    });
    let offset = session.offset ?? 0;
    while (offset < file.size) {
      const end = Math.min(offset + chunkSize, file.size);
      const res = await api.appendUpload(session.id, file.slice(offset, end), offset, file.size);
      offset = res.offset;
      patch(idx, { sent: offset });
      // A conflict already gave us the true offset; loop again from there.
    }
    const done = await api.completeUpload(session.id);
    patch(idx, {
      phase: done.duplicate ? "duplicate" : "done",
      detail: done.file?.path ?? "",
      inbox: done.viaInbox,
      sent: file.size,
    });
  };

  const run = async () => {
    setRunning(true);
    setError("");
    // Sequential on purpose: parallel uploads from one browser compete for
    // the same uplink and make every file slower, and the server takes its
    // ingest slot per commit anyway.
    for (let i = 0; i < items.length; i++) {
      const it = items[i];
      if (it.phase === "done" || it.phase === "duplicate") continue;
      try {
        await sendOne(i, it);
      } catch (e) {
        if (e instanceof Unauthorized) {
          setError("Your session expired. Sign in again and retry.");
          break;
        }
        patch(i, { phase: "failed", detail: String((e as Error).message ?? e) });
      }
    }
    setRunning(false);
  };

  const pct = (it: Item) => (it.file.size > 0 ? Math.round((it.sent / it.file.size) * 100) : 0);
  const statusOf = (it: Item) => {
    switch (it.phase) {
      case "waiting":
        return "ready";
      case "sending":
        return `${pct(it)}%`;
      case "duplicate":
        return "already in the library";
      case "failed":
        return it.detail;
      default:
        return it.inbox ? `${it.detail} (inbox)` : it.detail;
    }
  };

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Upload files</span>
          <div className="modal-actions">
            {!finished && (
              <button onClick={run} disabled={running || items.length === 0 || !!dirErr}>
                {running ? "Uploading…" : `Upload ${items.length} file${items.length === 1 ? "" : "s"}`}
              </button>
            )}
            {finished && <button onClick={() => onDone(uploadedAny, destLib)}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close" disabled={running}>
              ✕
            </button>
          </div>
        </div>

        {error && <div className="error">{error}</div>}

        <div className="edit-form">
          <div
            className={dragging ? "upload-drop dragging" : "upload-drop"}
            onDragOver={(e) => {
              e.preventDefault();
              setDragging(true);
            }}
            onDragLeave={() => setDragging(false)}
            onDrop={(e) => {
              e.preventDefault();
              setDragging(false);
              addFiles(e.dataTransfer.files);
            }}
            onClick={() => picker.current?.click()}
          >
            Drop files here, or click to choose.
            <input
              ref={picker}
              type="file"
              multiple
              style={{ display: "none" }}
              onChange={(e) => {
                addFiles(e.target.files);
                e.target.value = ""; // so the same file can be picked twice
              }}
            />
          </div>

          {libs.length > 1 && (
            <label>
              Library
              <select
                value={destLib}
                disabled={running}
                onChange={(e) => {
                  setDestLib(e.target.value);
                  setDestDir("");
                }}
              >
                {libs.map((l) => (
                  <option key={l.id} value={l.id}>
                    {l.name || l.id}
                  </option>
                ))}
              </select>
            </label>
          )}

          <div className="move-picker">
            <div
              className={destDir.trim() === "" ? "dir picked" : "dir"}
              onClick={() => setDestDir("")}
            >
              <span className="caret" />
              Let the library decide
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
                    onSelect={setDestDir}
                  />
                ))}
              </ul>
            ) : (
              <div className="empty">Loading folders…</div>
            )}
          </div>

          <label className="edit-field">
            <span>Folder</span>
            <input
              value={destDir}
              autoCapitalize="none"
              placeholder="leave empty to use the library's layout"
              disabled={running}
              onChange={(e) => setDestDir(e.target.value)}
            />
          </label>
          {dirErr ? (
            <div className="error">{dirErr}</div>
          ) : (
            <p className="hint">
              {destDir.trim() === ""
                ? "Files will be filed by this library's structure template, or set aside in its inbox if their metadata cannot fill it."
                : `Files will go directly into ${destDir.trim()}/.`}
            </p>
          )}

          {items.length > 0 && (
            <ul className="batch-list organize-list">
              {items.map((it, i) => (
                <li key={`${it.file.name}-${i}`} className={it.phase === "failed" ? "" : "muted"}>
                  <span className="path-dim">{it.file.name}</span>
                  {" — "}
                  {statusOf(it)}
                </li>
              ))}
            </ul>
          )}
        </div>
      </div>
    </div>
  );
}
