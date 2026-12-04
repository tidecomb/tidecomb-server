// Picks a folder on the *server* for a library's Path field. A file input
// would show the viewer's own machine and never reveals a full path, so the
// server lists its folders (GET /api/fs/dirs) one level at a time. Every
// path shown or returned comes from the server: nothing here splits or joins
// one, since separators and roots depend on the server's OS.
import { useEffect, useState } from "react";
import { api, FSListing } from "./api";
import { Modal } from "./components";

// FolderPickerModal must be rendered outside any <form>.
export function FolderPickerModal({
  initialPath,
  onSelect,
  onClose,
}: {
  initialPath: string;
  // name is the chosen folder's own name, from the server's crumbs, so a
  // caller never has to split a server path to get it (Windows builds exist).
  onSelect: (path: string, name: string) => void;
  onClose: () => void;
}) {
  // A new object per request, so clicking the same folder again retries it.
  const [want, setWant] = useState({ path: initialPath });
  const [listing, setListing] = useState<FSListing>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const open = (path: string) => setWant({ path });

  useEffect(() => {
    // Aborting drops a slow answer that a later click has overtaken, and
    // releases the request when the dialog closes.
    const abort = new AbortController();
    setLoading(true);
    setError("");
    api.fsDirs(want.path, abort.signal).then(
      (l) => {
        setListing(l);
        setLoading(false);
      },
      (err) => {
        if (abort.signal.aborted) return;
        setError(String((err as Error).message ?? err));
        setLoading(false);
      }
    );
    return () => abort.abort();
  }, [want]);

  // The typed path may be mistyped or offline. With nothing to show yet,
  // offer the way back to a folder that can be listed.
  const stuck = !listing && !loading && want.path !== "";

  return (
    <Modal title="Choose a folder on the server" onClose={onClose}>
      <div className="modal-body folder-picker">
        {listing && (
          <>
            <div className="folder-roots">
              {listing.roots.map((r) => (
                <button key={r.path} type="button" onClick={() => open(r.path)}>
                  {r.name}
                </button>
              ))}
            </div>
            <nav className="folder-crumbs" aria-label="Current folder">
              {listing.crumbs.map((c) => (
                <button key={c.path} type="button" onClick={() => open(c.path)}>
                  {c.name}
                </button>
              ))}
            </nav>
          </>
        )}
        {error && (
          <div className="form-error" role="alert">
            {want.path && <code>{want.path}</code>} {error}
          </div>
        )}
        <div className="folder-list" key={listing?.path} aria-busy={loading}>
          {loading && <p className="muted" role="status">Loading…</p>}
          {listing?.parent && (
            <button type="button" onClick={() => open(listing.parent!)}>
              ↑ Up one folder
            </button>
          )}
          {listing?.dirs.map((d) => (
            <button key={d.path} type="button" onClick={() => open(d.path)}>
              📁 {d.name}
            </button>
          ))}
          {listing && listing.dirs.length === 0 && (
            <p className="muted">No folders inside this one.</p>
          )}
          {listing?.truncated && (
            <p className="muted">
              Only the first {listing.dirs.length} folders are shown. Type the path to
              choose another.
            </p>
          )}
        </div>
        <p className="hint">
          These are the server's folders, not this device's. Hidden folders are not
          listed. If the server runs in a container, only folders mounted into it appear,
          under their paths inside the container.
        </p>
        {listing && (
          <div className="folder-selected">
            Selected: <code>{listing.path}</code>
          </div>
        )}
        <div className="modal-footer">
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          {stuck && (
            <button type="button" onClick={() => open("")}>
              Browse from the start
            </button>
          )}
          <button
            type="button"
            className="primary"
            disabled={!listing || loading}
            onClick={() =>
              // A root's only crumb is named by its path ("/", "C:\"),
              // which is no folder name, so a root passes none.
              listing &&
              onSelect(
                listing.path,
                listing.crumbs.length > 1 ? listing.crumbs[listing.crumbs.length - 1].name : ""
              )
            }
          >
            Select this folder
          </button>
        </div>
      </div>
    </Modal>
  );
}
