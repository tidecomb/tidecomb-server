import { useEffect, useState } from "react";
import { api, DownloadSummary, Selector, formatSize } from "./api";
import { Modal } from "./components";

// DownloadModal shows what the ZIP will hold before the browser is sent to
// it: once a download starts there is nowhere left to report that the files
// are over the cap or some are missing. The selection is then submitted as an
// ordinary form, which the browser saves as a download just as it does a link.
export function DownloadModal({ selector, onClose }: { selector: Selector; onClose: () => void }) {
  const [summary, setSummary] = useState<DownloadSummary>();
  const [error, setError] = useState("");

  useEffect(() => {
    api
      .downloadSummary(selector)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  const start = () => {
    const form = document.createElement("form");
    form.method = "post";
    form.action = api.downloadZipURL;
    const field = document.createElement("input");
    field.type = "hidden";
    field.name = "selector";
    field.value = JSON.stringify(selector);
    form.appendChild(field);
    document.body.appendChild(form);
    form.submit();
    form.remove();
  };

  const s = summary;
  const ready = !!s && s.files > 0 && !s.too_large;

  return (
    <Modal title="Download selected files" onClose={onClose}>
      <div className="modal-body">
        {!s && !error && <div className="muted">Checking the files…</div>}
        {s && (
          <p>
            {s.files.toLocaleString()} file{s.files === 1 ? "" : "s"} · {formatSize(s.total_size)}
          </p>
        )}
        {s && s.too_large && (
          <div className="form-error">
            Downloads are limited to {formatSize(s.max_size)}. Select fewer files and download
            those.
          </div>
        )}
        {s && s.skipped.length > 0 && (
          <p className="hint">
            {s.skipped.length === 1 ? "1 file is" : `${s.skipped.length} files are`} not available
            and will be left out: {s.skipped.slice(0, 5).join(", ")}
            {s.skipped.length > 5 ? ", …" : ""}
          </p>
        )}
        {ready && (
          <p className="hint">
            Downloads as one ZIP file. If it is interrupted, it starts again from the beginning.
          </p>
        )}
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Cancel</button>
          <button
            className="primary"
            disabled={!ready}
            onClick={() => {
              start();
              onClose();
            }}
          >
            Download
          </button>
        </div>
      </div>
    </Modal>
  );
}
