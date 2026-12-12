// Collections UI: browse a collection's items, create/edit/delete, share
// with other users (role-based), and add files to a collection. Built on
// the Phase-1 /api/collections endpoints. Reuses the shared modal classes
// (.modal-overlay/.modal/…). CollectionView's own item display is the same
// three view components (MediaList/FileTable/MediaGrid) the library browse
// view uses — see the tracker's "consistent view modes" item.
import { useEffect, useId, useRef, useState } from "react";
import {
  api,
  Collection,
  CollectionDownloadSummary,
  CollectionExportDoc,
  CollectionShare,
  formatSize,
  ImportMatchResult,
  Library,
  MediaFile,
  SearchParams,
  Selector,
  SessionInfo,
  UserDirEntry,
} from "./api";
import { BulkEditModal } from "./bulkedit";
import { routeLookup } from "./artworklookup";
import { ArtworkLookupDialog, useArtworkLookup, useArtworkRefresh } from "./artworklookupdialog";
import { ArtworkLookupManyDialog } from "./artworklookupmany";
import {
  availableColumns,
  COLUMN_DEFS,
  defaultColumns,
  defaultViewForType,
  FileTable,
  GRID_SIZES,
  GridInfoToggle,
  GridSize,
  GridSizeStepper,
  loadGridInfo,
  loadGridSize,
  loadView,
  MediaGrid,
  MediaList,
  MenuButton,
  MenuItem,
  Modal,
  PLAYABLE_KINDS,
  PlayControls,
  resolveColumns,
  SelectionActions,
  TableSelection,
  ViewKind,
  ViewSwitcher,
  viewsForType,
  kindsForType,
} from "./components";
import { ColumnsEditor, FormRow, SaveBar } from "./formparts";
import { useLeaveGuard } from "./leaveguard";
import { applyRange } from "./rangeselect";
import {
  SAVED_KEYS,
  fileHash,
  paramsToSavedQuery,
  savedQueryToParams,
  startPlayHash,
} from "./routes";

// MAX_BULK_SELECT mirrors maxBatch (internal/server/batch.go) — the server
// rejects an explicit id selector past this size. A collection loads its
// whole membership up front, so unlike the browse view there is no paging
// to hide the overflow behind; check client-side and say so plainly rather
// than let the request round-trip into the same rejection.
const MAX_BULK_SELECT = 2000;

// A collection's type is the set of kinds it accepts: the three single kinds,
// or "mixed" for all of them (a camera roll's stills and clips together).
const TYPES = ["video", "photo", "audio", "mixed"];

// FILTER_LABELS names each saved criterion for the summary a save dialog
// shows. A saved search is worth exactly as much as the user's confidence
// in what it contains, so the dialog lists the criteria rather than asking
// them to trust that the filter bar behind it is what gets stored.
const FILTER_LABELS: Partial<Record<keyof SearchParams, string>> = {
  q: "text", library: "library", libraries: "libraries", path_prefix: "folder",
  path: "path", genre: "genre", album: "album", album_artist: "album artist",
  artist: "artist", comment: "comment", keyword: "keyword", codec: "codec",
  min_rating: "min rating", missing: "missing", bbox: "map area", kind: "kind",
  date_from: "from", date_to: "to", min_duration: "longer than",
  max_duration: "shorter than", sort: "sort", order: "order",
};

// describeParams renders the active criteria as "min rating 5 · kind photo".
export function describeParams(p: SearchParams): string[] {
  return SAVED_KEYS.filter((k) => p[k]).map((k) => `${FILTER_LABELS[k] ?? k} ${p[k]}`);
}

// SaveSearchModal turns the current filter bar into a dynamic collection —
// a saved search. It is the create dialog for a collection whose members
// come from criteria rather than from a curated list, which is why it sets
// membership and query and offers no "ordered" toggle: a dynamic
// collection's order is its saved sort.
//
// Scope is a library set. Empty means every library the viewer can read,
// which is the "All libraries" checkbox — and is what makes "all my 5-star
// photos" expressible when photos live in more than one library.
export function SaveSearchModal({
  params,
  libs,
  onClose,
  onCreated,
}: {
  params: SearchParams;
  libs: Library[];
  onClose: () => void;
  onCreated: (c: Collection) => void;
}) {
  const initial = params.library
    ? [params.library]
    : params.libraries
      ? params.libraries.split(",").filter(Boolean)
      : [];
  const [name, setName] = useState("");
  const [type, setType] = useState(() => {
    const kinds = (params.kind ?? "").split(",").filter(Boolean);
    return kinds.length === 1 && TYPES.includes(kinds[0]) ? kinds[0] : "mixed";
  });
  const [all, setAll] = useState(initial.length === 0);
  const [picked, setPicked] = useState<string[]>(initial);
  const [description, setDescription] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  // The stored criteria are the current params with the scope replaced by
  // whatever this dialog chose, so what is saved is what the summary says.
  const scoped: SearchParams = { ...params, library: undefined, libraries: undefined };
  if (!all && picked.length === 1) scoped.library = picked[0];
  else if (!all && picked.length > 1) scoped.libraries = picked.join(",");

  const validate = (): string | null => {
    if (!name.trim()) return "Name is required.";
    if (!all && picked.length === 0) return "Pick at least one library, or search all of them.";
    return null;
  };

  const create = () =>
    api.createCollection({
      name: name.trim(),
      type,
      membership: "dynamic",
      query: paramsToSavedQuery(scoped),
      description: description.trim(),
    });

  const submit = () => {
    const err = validate();
    if (err) {
      setError(err);
      return;
    }
    setBusy(true);
    create()
      .then(onCreated)
      .catch((e) => {
        setError(String(e.message ?? e));
        setBusy(false);
      });
  };

  // submitSnapshot is "save this search as a snapshot" — the same
  // criteria, but frozen to static immediately rather than left live. One
  // primitive (create, then freeze) rather than a second server path: the
  // dynamic collection created here is fleeting, existing only long enough
  // to be resolved and turned static, and item_count on the create
  // response is already the live, resolved count — so the confirmation
  // shows a real number with no extra round trip.
  const submitSnapshot = () => {
    const err = validate();
    if (err) {
      setError(err);
      return;
    }
    setBusy(true);
    create()
      .then((c) => {
        const n = c.item_count;
        if (
          !confirm(
            `Save ${n} matching file${n === 1 ? "" : "s"} as a fixed collection? ` +
              `It will not update as metadata changes, and can be curated by hand afterwards.`
          )
        ) {
          setBusy(false);
          api.deleteCollection(c.id).catch(() => {});
          return;
        }
        return api.freezeCollection(c.id).then(onCreated);
      })
      .catch((e) => {
        setError(String(e.message ?? e));
        setBusy(false);
      });
  };

  const criteria = describeParams(scoped);
  return (
    <Modal title="Save search" onClose={onClose}>
      <div className="modal-body">
        <label className="field">
          <span>Name</span>
          <input value={name} autoFocus onChange={(e) => setName(e.target.value)} />
        </label>
        <label className="field">
          <span>Type</span>
          <select value={type} onChange={(e) => setType(e.target.value)}>
            {TYPES.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </label>
        <label className="field checkbox">
          <input type="checkbox" checked={all} onChange={(e) => setAll(e.target.checked)} />
          <span>All libraries</span>
        </label>
        {!all && (
          <div className="field lib-picker">
            <span>Libraries</span>
            <div>
              {libs.map((l) => (
                <label key={l.id} className="checkbox">
                  <input
                    type="checkbox"
                    checked={picked.includes(l.id)}
                    onChange={(e) =>
                      setPicked((cur) =>
                        e.target.checked ? [...cur, l.id] : cur.filter((x) => x !== l.id)
                      )
                    }
                  />
                  <span>{l.name}</span>
                </label>
              ))}
            </div>
          </div>
        )}
        <label className="field">
          <span>Description</span>
          <input value={description} onChange={(e) => setDescription(e.target.value)} />
        </label>
        <div className="field">
          <span>Criteria</span>
          <div className="saved-criteria">
            {criteria.length ? criteria.join(" \u00b7 ") : "no filters"}
          </div>
        </div>
        <p className="hint">
          Members are whatever matches, re-checked every time it is opened or
          synced — files join and leave as their metadata changes.
        </p>
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Cancel</button>
          <button disabled={busy} onClick={submitSnapshot} title="Resolve these criteria now into a fixed, hand-curatable collection">
            Save as snapshot
          </button>
          <button className="primary" disabled={busy} onClick={submit}>
            Save
          </button>
        </div>
      </div>
    </Modal>
  );
}

// CreateCollectionModal creates a collection and hands it back. defaultType
// (from an "add to collection" flow) pre-selects and locks the media type.
export function CreateCollectionModal({
  defaultType,
  lockType,
  onClose,
  onCreated,
}: {
  defaultType?: string;
  lockType?: boolean;
  onClose: () => void;
  onCreated: (c: Collection) => void;
}) {
  const [name, setName] = useState("");
  const [type, setType] = useState(defaultType ?? "audio");
  const [ordered, setOrdered] = useState(false);
  const [description, setDescription] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = () => {
    if (!name.trim()) {
      setError("Name is required.");
      return;
    }
    setBusy(true);
    api
      .createCollection({ name: name.trim(), type, ordered, description: description.trim() })
      .then(onCreated)
      .catch((e) => {
        setError(String(e.message ?? e));
        setBusy(false);
      });
  };

  return (
    <Modal title="New collection" onClose={onClose}>
      <div className="modal-body">
        <label className="field">
          <span>Name</span>
          <input value={name} autoFocus onChange={(e) => setName(e.target.value)} />
        </label>
        <label className="field">
          <span>Type</span>
          <select value={type} disabled={lockType} onChange={(e) => setType(e.target.value)}>
            {TYPES.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </label>
        <label className="field checkbox">
          <input type="checkbox" checked={ordered} onChange={(e) => setOrdered(e.target.checked)} />
          <span>Ordered (plays/reads in a set order)</span>
        </label>
        <label className="field">
          <span>Description</span>
          <input value={description} onChange={(e) => setDescription(e.target.value)} />
        </label>
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Cancel</button>
          <button className="primary" disabled={busy} onClick={submit}>
            Create
          </button>
        </div>
      </div>
    </Modal>
  );
}

// freezeConfirmText is the confirmation shown before freezing a saved
// search — shared by EditCollectionModal's own Freeze button and the
// settings page's danger zone, so the two surfaces never
// drift on what this one-way action says it will do.
function freezeConfirmText(name: string, count: number): string {
  return (
    `Freeze "${name}" into a static collection of ${count} ` +
    `file${count === 1 ? "" : "s"}? It stops updating and can be curated ` +
    `by hand from then on. This cannot be undone.`
  );
}

// EditCollectionModal edits name/ordered/description of an existing
// collection. Exported because a saved search has no CollectionView to
// reach it from — its surface is the browse view — so the browse bar opens
// this directly.
export function EditCollectionModal({
  collection,
  onClose,
  onSaved,
  onFrozen,
}: {
  collection: Collection;
  onClose: () => void;
  onSaved: (c: Collection) => void;
  // onFrozen, if given, is called instead of onSaved after a successful
  // freeze. A dynamic collection's natural surface is this browse view;
  // a static one's is CollectionView — so the caller needs to know a
  // freeze happened (rather than an ordinary edit) so it can navigate.
  onFrozen?: (c: Collection) => void;
}) {
  const dynamic = collection.membership === "dynamic";
  const [name, setName] = useState(collection.name);
  const [ordered, setOrdered] = useState(collection.ordered);
  const [description, setDescription] = useState(collection.description);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  // Freezing is one-way and destructive-ish, so it gets its own button and
  // its own confirmation rather than hiding inside Save. item_count is
  // already the saved search's live, resolved count (collInfo re-runs the
  // query), so the count in the confirmation is accurate right now —
  // "show the count before doing it" needs no extra round trip.
  const freeze = () => {
    if (!confirm(freezeConfirmText(collection.name, collection.item_count))) return;
    setBusy(true);
    api
      .freezeCollection(collection.id)
      .then((c) => (onFrozen ? onFrozen(c) : onSaved(c)))
      .catch((e) => {
        setError(String(e.message ?? e));
        setBusy(false);
      });
  };

  const submit = () => {
    if (!name.trim()) {
      setError("Name cannot be empty.");
      return;
    }
    setBusy(true);
    api
      .updateCollection(collection.id, {
        name: name.trim(),
        // A dynamic collection has no positions to order by, and the
        // server refuses the flag rather than storing something nothing
        // reads. Its order is its saved sort.
        ...(dynamic ? {} : { ordered }),
        description: description.trim(),
      })
      .then(onSaved)
      .catch((e) => {
        setError(String(e.message ?? e));
        setBusy(false);
      });
  };

  return (
    <Modal title={dynamic ? "Edit saved search" : "Edit collection"} onClose={onClose}>
      <div className="modal-body">
        <label className="field">
          <span>Name</span>
          <input value={name} autoFocus onChange={(e) => setName(e.target.value)} />
        </label>
        {!dynamic && (
          <label className="field checkbox">
            <input
              type="checkbox"
              checked={ordered}
              onChange={(e) => setOrdered(e.target.checked)}
            />
            <span>Ordered</span>
          </label>
        )}
        {dynamic && (
          <div className="field">
            <span>Criteria</span>
            <div className="saved-criteria">
              {describeParams(savedQueryToParams(collection.query)).join(" \u00b7 ") || "none"}
            </div>
          </div>
        )}
        <label className="field">
          <span>Description</span>
          <input value={description} onChange={(e) => setDescription(e.target.value)} />
        </label>
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          {/* Owner-only, mirroring the server: the query resolves through
              the caller's own readable libraries, so anyone narrower than
              the owner would freeze their own reduced view. */}
          {dynamic && collection.is_owner && (
            <button className="danger" disabled={busy} onClick={freeze}>
              Freeze to static
            </button>
          )}
          <button onClick={onClose}>Cancel</button>
          <button className="primary" disabled={busy} onClick={submit}>
            Save
          </button>
        </div>
      </div>
    </Modal>
  );
}

// CloneCollectionModal copies a collection into a brand-new one owned by
// the caller — the way to hand someone full edit access (via ShareModal,
// afterward) to a copy without touching the original or its own shares.
// A dynamic (saved-search) source clones as another live saved search
// (same query); a static source clones its resolved, ordered item list —
// which only needs the source's own /items and the plain create/add-items
// endpoints, never the export/import matching machinery (that ladder
// exists to re-resolve identity across servers or moved files; a
// same-server clone already holds real file ids).
function CloneCollectionModal({
  collection,
  onClose,
  onChanged,
  onCloned,
}: {
  collection: Collection;
  onClose: () => void;
  onChanged: () => void;
  onCloned: (c: Collection) => void;
}) {
  const dynamic = collection.membership === "dynamic";
  const [name, setName] = useState(`${collection.name} copy`);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const clone = async () => {
    const trimmed = name.trim();
    if (!trimmed) {
      setError("Name cannot be empty.");
      return;
    }
    setBusy(true);
    setError("");
    let created: Collection;
    try {
      created = await api.createCollection({
        name: trimmed,
        type: collection.type,
        membership: collection.membership,
        query: dynamic ? collection.query : undefined,
        // A dynamic collection has no positions to order by, and the
        // server refuses the flag rather than storing something nothing
        // reads — same reasoning as EditCollectionModal's submit above.
        ordered: dynamic ? undefined : collection.ordered,
        description: collection.description,
      });
    } catch (e) {
      setError(String((e as Error).message ?? e));
      setBusy(false);
      return;
    }
    if (!dynamic) {
      try {
        const { results } = await api.collectionItems(collection.id);
        if (results.length > 0) {
          await api.addCollectionItems(
            created.id,
            results.map((f) => f.id),
          );
        }
      } catch (e) {
        // The clone already exists — that can't be undone from here, so
        // say so plainly rather than losing track of it. onChanged() gets
        // it into the sidebar even though this modal stays open on the
        // error instead of navigating away.
        onChanged();
        setError(
          `"${trimmed}" was created, but copying its items failed: ` +
            `${String((e as Error).message ?? e)}. Open it from the ` +
            `collections list to finish adding items.`,
        );
        setBusy(false);
        return;
      }
    }
    onChanged();
    onCloned(created);
  };

  return (
    <Modal title="Clone collection" onClose={onClose}>
      <div className="modal-body">
        <label className="field">
          <span>New name</span>
          <input
            value={name}
            autoFocus
            onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void clone();
            }}
          />
        </label>
        <p className="hint">
          Creates a new collection you own, with its own copy of{" "}
          {dynamic ? "this saved search" : "this item list"}. Share the
          clone to give someone else full edit access without touching the
          original.
        </p>
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Cancel</button>
          <button className="primary" disabled={busy || !name.trim()} onClick={() => void clone()}>
            {busy ? "Cloning…" : "Clone"}
          </button>
        </div>
      </div>
    </Modal>
  );
}

// ShareModal manages a collection's per-user grants (owner only). It lists
// current grants with an editable role + remove, and adds a new grant from
// the authenticated-user directory.
function ShareModal({
  collection,
  onClose,
}: {
  collection: Collection;
  onClose: () => void;
}) {
  const [shares, setShares] = useState<CollectionShare[]>([]);
  const [dir, setDir] = useState<UserDirEntry[]>([]);
  const [pick, setPick] = useState("");
  const [role, setRole] = useState("viewer");
  const [error, setError] = useState("");

  const reload = () =>
    api
      .collectionShares(collection.id)
      .then(setShares)
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    reload();
    api.userDirectory().then(setDir).catch(() => {});
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collection.id]);

  // Candidates: everyone except the owner and those already granted.
  const granted = new Set(shares.map((s) => s.user_id));
  const candidates = dir.filter((u) => u.id !== collection.owner_id && !granted.has(u.id));

  const add = () => {
    if (!pick) return;
    api
      .setCollectionShare(collection.id, pick, role)
      .then(() => {
        setPick("");
        reload();
      })
      .catch((e) => setError(String(e.message ?? e)));
  };
  const changeRole = (userId: string, r: string) =>
    api.setCollectionShare(collection.id, userId, r).then(reload).catch((e) => setError(String(e.message ?? e)));
  const revoke = (userId: string) =>
    api.removeCollectionShare(collection.id, userId).then(reload).catch((e) => setError(String(e.message ?? e)));

  return (
    <Modal title={`Share "${collection.name}"`} onClose={onClose}>
      <div className="modal-body">
        {shares.length === 0 && <div className="muted">Not shared with anyone yet.</div>}
        {shares.map((s) => (
          <div key={s.user_id} className="share-row">
            <span className="share-name">{s.username || s.user_id}</span>
            <select value={s.role} onChange={(e) => changeRole(s.user_id, e.target.value)}>
              <option value="viewer">viewer</option>
              <option value="admin">admin</option>
            </select>
            <button onClick={() => revoke(s.user_id)}>Remove</button>
          </div>
        ))}
        <div className="share-add">
          <select value={pick} onChange={(e) => setPick(e.target.value)}>
            <option value="">Add a user…</option>
            {candidates.map((u) => (
              <option key={u.id} value={u.id}>
                {u.username}
              </option>
            ))}
          </select>
          <select value={role} onChange={(e) => setRole(e.target.value)}>
            <option value="viewer">viewer</option>
            <option value="admin">admin</option>
          </select>
          <button className="primary" disabled={!pick} onClick={add}>
            Share
          </button>
        </div>
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Done</button>
        </div>
      </div>
    </Modal>
  );
}

// DownloadCollectionModal shows what the ZIP will hold before the browser is
// sent to it: once a download starts there is nowhere left to report that a
// collection is over the cap or has files missing.
function DownloadCollectionModal({
  collection,
  ids,
  onClose,
}: {
  collection: Collection;
  // The selected files, or undefined for the whole collection.
  ids?: string[];
  onClose: () => void;
}) {
  const [summary, setSummary] = useState<CollectionDownloadSummary>();
  const [error, setError] = useState("");

  useEffect(() => {
    api
      .collectionDownloadSummary(collection.id, ids)
      .then(setSummary)
      .catch((e) => setError(String(e.message ?? e)));
  }, [collection.id, ids]);

  // A selection is posted as an ordinary form, which the browser saves as a
  // download just as it does the plain link.
  const start = () => {
    const url = api.collectionDownloadURL(collection.id);
    if (!ids) {
      window.location.href = url;
      return;
    }
    const form = document.createElement("form");
    form.method = "post";
    form.action = url;
    const field = document.createElement("input");
    field.type = "hidden";
    field.name = "ids";
    field.value = ids.join(",");
    form.appendChild(field);
    document.body.appendChild(form);
    form.submit();
    form.remove();
  };

  const s = summary;
  const ready = !!s && s.files > 0 && !s.too_large;

  return (
    <Modal title={`Download "${collection.name}"`} onClose={onClose}>
      <div className="modal-body">
        {!s && !error && <div className="muted">Checking the files…</div>}
        {s && (
          <p>
            {s.files.toLocaleString()} {ids ? "selected " : ""}file{s.files === 1 ? "" : "s"} ·{" "}
            {formatSize(s.total_size)}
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

// kindsSummary renders a collection's per-kind breakdown as "photo 12 ·
// video 3", omitting kinds with no members. Undefined (kinds not
// requested, or a resolvable-members query hit an error) reads as "—",
// same as an all-zero breakdown — CollectionsPage always asks for kinds,
// so the two cases in practice mean the same thing to whoever's looking.
function kindsSummary(kinds?: Record<string, number>): string {
  const parts = Object.entries(kinds ?? {})
    .filter(([, n]) => n > 0)
    .map(([k, n]) => `${k} ${n}`);
  return parts.length ? parts.join(" · ") : "—";
}

// rungLabel is the short, human phrasing of each ladder rung
// (POST /collections/import/match), for the report list. 5 says "weak"
// where the others don't — it is the one rung the plan calls out as
// worth confirming rather than trusting silently, which is also why it
// alone defaults to excluded in ImportCollectionModal's selection below.
function rungLabel(rung?: number): string {
  switch (rung) {
    case 1:
      return "exact match";
    case 2:
      return "moved, same file";
    case 3:
      return "same file, edited since export";
    case 4:
      return "library renamed";
    case 5:
      return "weak match — confirm";
    default:
      return "";
  }
}

// ImportCollectionModal is a two-step dialog: pick a stage-4 export file
// and review the header (step 1), then match it against this server's
// files and resolve anything ambiguous before creating anything (step
// 2). Nothing is written until "Import" — POST /collections/import/match
// (matchImportItem's ladder) only ever reads.
//
// Deliberately not a "commit" round trip through a new server endpoint:
// once the report is reviewed, creating the collection and populating it
// are createCollection + addCollectionItems, the same two calls
// CollectionsPage's own create flow already uses — see the rationale doc
// for why. addCollectionItems assigns positions in the order given, so
// sending resolvedIds in the export's own order is what "create the
// collection in file order" (the tracker item's own phrasing) needs, with
// no separate reorder call.
function ImportCollectionModal({
  onClose,
  onImported,
}: {
  onClose: () => void;
  onImported: (c: Collection) => void;
}) {
  const [doc, setDoc] = useState<CollectionExportDoc>();
  const [fileError, setFileError] = useState("");
  const [name, setName] = useState("");
  const [type, setType] = useState("video");
  const [ordered, setOrdered] = useState(false);
  const [description, setDescription] = useState("");
  const [report, setReport] = useState<ImportMatchResult>();
  const [matching, setMatching] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  // selected maps an item's index to the file id to include, in export
  // order. Populated once the report arrives: every non-rung-5 match is
  // in by default, an ambiguous item is not (there is no single file id
  // to default to), and neither is a rung-5 match — the ladder's weakest
  // signal is opt-in, not opt-out.
  const [selected, setSelected] = useState<Record<number, string>>({});
  const picker = useRef<HTMLInputElement>(null);

  const pickFile = (f: File) => {
    setFileError("");
    setDoc(undefined);
    setReport(undefined);
    const reader = new FileReader();
    reader.onload = () => {
      try {
        const parsed = JSON.parse(String(reader.result));
        if (!Array.isArray(parsed.items)) {
          setFileError("That file doesn't look like a collection export (no items array).");
          return;
        }
        setDoc(parsed);
        setName(parsed.name ? `${parsed.name} (imported)` : "");
        setType(TYPES.includes(parsed.type) ? parsed.type : "video");
        setOrdered(!!parsed.ordered);
        setDescription(parsed.description ?? "");
      } catch {
        setFileError("That file isn't valid JSON.");
      }
    };
    reader.onerror = () => setFileError("Couldn't read that file.");
    reader.readAsText(f);
  };

  const runMatch = () => {
    if (!doc) return;
    setMatching(true);
    setError("");
    api
      .matchCollectionImport(doc)
      .then((r) => {
        setReport(r);
        const init: Record<number, string> = {};
        for (const m of r.items) {
          if (m.status === "matched" && m.rung !== 5 && m.file_id) init[m.index] = m.file_id;
        }
        setSelected(init);
      })
      .catch((e) => setError(String(e.message ?? e)))
      .finally(() => setMatching(false));
  };

  const resolvedIds = Object.values(selected).filter(Boolean);

  const runImport = () => {
    if (!name.trim() || resolvedIds.length === 0) return;
    setBusy(true);
    setError("");
    api
      .createCollection({ name: name.trim(), type, ordered, description: description.trim() })
      .then((c) =>
        api
          .addCollectionItems(c.id, resolvedIds)
          .then(() => c)
          .catch((e) => {
            // The collection itself was created (it's empty, harmless,
            // and deletable from the management page); only populating it
            // failed — most likely a kind mismatch between `type` and the
            // resolved files. Say so, rather than a bare batch-add error
            // that leaves the empty collection unexplained.
            throw new Error(
              `Created "${c.name}", but couldn't add its files: ${e.message ?? e}. ` +
                `It's empty — check the Type above matches the files, then try again ` +
                `(or delete it from the Collections page).`
            );
          })
      )
      .then(onImported)
      .catch((e) => {
        setError(String(e.message ?? e));
        setBusy(false);
      });
  };

  return (
    <Modal title="Import a collection" onClose={onClose} wide>
      <div className="modal-body">
        {!doc ? (
          <>
            <p className="hint">
              Choose a collection export (a .json file from another
              collection's Export JSON backup button — on this server or another).
            </p>
            <input
              ref={picker}
              type="file"
              accept="application/json,.json"
              onChange={(e) => {
                const f = e.target.files?.[0];
                if (f) pickFile(f);
                e.target.value = "";
              }}
            />
            {fileError && <div className="form-error">{fileError}</div>}
          </>
        ) : (
          <>
            <label className="field">
              <span>Name</span>
              <input value={name} autoFocus onChange={(e) => setName(e.target.value)} />
            </label>
            <label className="field">
              <span>Type</span>
              <select value={type} onChange={(e) => setType(e.target.value)}>
                {TYPES.map((t) => (
                  <option key={t} value={t}>
                    {t}
                  </option>
                ))}
              </select>
            </label>
            <label className="field checkbox">
              <input type="checkbox" checked={ordered} onChange={(e) => setOrdered(e.target.checked)} />
              <span>Ordered (plays/reads in the export's order)</span>
            </label>
            <label className="field">
              <span>Description</span>
              <input value={description} onChange={(e) => setDescription(e.target.value)} />
            </label>

            {!report ? (
              <button className="primary" disabled={matching} onClick={runMatch}>
                {matching ? "Matching…" : `Match ${doc.items.length} file${doc.items.length === 1 ? "" : "s"}`}
              </button>
            ) : (
              <>
                <p className="hint">
                  {report.matched} matched, {report.ambiguous} ambiguous, {report.missing} missing.
                  {" "}Review anything below before importing — nothing is created yet.
                </p>
                <ul className="import-report">
                  {report.items.map((m) => {
                    const it = doc.items[m.index];
                    const label = it.title || it.path;
                    if (m.status === "missing") {
                      return (
                        <li key={m.index} className="import-row missing">
                          <span className="import-name">{label}</span>
                          <span className="muted">not found</span>
                        </li>
                      );
                    }
                    if (m.status === "ambiguous") {
                      return (
                        <li key={m.index} className="import-row ambiguous">
                          <span className="import-name">{label}</span>
                          <select
                            value={selected[m.index] ?? ""}
                            onChange={(e) =>
                              setSelected((s) => {
                                const next = { ...s };
                                if (e.target.value) next[m.index] = e.target.value;
                                else delete next[m.index];
                                return next;
                              })
                            }
                          >
                            <option value="">— skip —</option>
                            {m.candidates?.map((c) => (
                              <option key={c.file_id} value={c.file_id}>
                                {c.library}/{c.path}
                              </option>
                            ))}
                          </select>
                        </li>
                      );
                    }
                    // matched
                    const checked = m.index in selected;
                    return (
                      <li key={m.index} className={m.rung === 5 ? "import-row weak" : "import-row"}>
                        <label>
                          <input
                            type="checkbox"
                            checked={checked}
                            onChange={(e) =>
                              setSelected((s) => {
                                const next = { ...s };
                                if (e.target.checked && m.file_id) next[m.index] = m.file_id;
                                else delete next[m.index];
                                return next;
                              })
                            }
                          />
                          <span className="import-name">{label}</span>
                        </label>
                        <span className="muted">{rungLabel(m.rung)}</span>
                      </li>
                    );
                  })}
                </ul>
              </>
            )}
          </>
        )}
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Cancel</button>
          {report && (
            <button className="primary" disabled={busy || resolvedIds.length === 0} onClick={runImport}>
              {busy ? "Importing…" : `Import ${resolvedIds.length} file${resolvedIds.length === 1 ? "" : "s"}`}
            </button>
          )}
        </div>
      </div>
    </Modal>
  );
}

// CollectionsPage lists every collection the caller can see, with real
// (live, opt-in) stats — modelled on LibrariesPage (settings.tsx), with a
// per-row … menu in its place. That's a deliberate divergence from the
// library list, which dropped its own row menu on the grounds that
// everything it could offer already lives on the library's detail page:
// a collection has no equivalent depth to drill into (its verbs — freeze,
// export, share, rename, delete — are all list-level), so the menu stays
// here. See the tracker item's stage 5 section for the fuller argument.
//
// Self-contained: it fetches its own with_size&with_kinds stats (the
// sidebar's plain collections list never pays for either — see api.ts)
// and owns the create and import modals. A collection's own actions (rename,
// share, export, freeze, delete) are on its settings page, which the name
// links to. onChanged tells the caller a create or import may have changed
// the sidebar's cheap list, which this page does not otherwise touch.
export function CollectionsPage({ onChanged }: { onChanged: () => void }) {
  const [colls, setColls] = useState<Collection[]>();
  const [error, setError] = useState("");
  const [showCreate, setShowCreate] = useState(false);
  const [showImport, setShowImport] = useState(false);

  const load = () =>
    api
      .collections({ withSize: true, withKinds: true })
      .then(setColls)
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const refresh = () => {
    load();
    onChanged();
  };

  return (
    <div className="admin">
      <h2>Collections</h2>
      <p className="hint">
        Collections you own or that were shared with you — a curated file list
        (static), or a saved search whose members follow its criteria
        (dynamic, badged 🔍).
      </p>
      {error && <div className="error">{error}</div>}
      {colls === undefined ? null : colls.length === 0 ? (
        <div className="empty">No collections yet.</div>
      ) : (
        <table className="files libraries">
          <thead>
            <tr>
              <th>Name</th>
              <th>Type</th>
              <th>Membership</th>
              <th>Items</th>
              <th>Size</th>
              <th>Kinds</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {colls.map((c) => {
              const dynamic = c.membership === "dynamic";
              return (
                <tr key={c.id}>
                  <td>
                    {/* The name opens the collection's settings, as a library's
                        does on Libraries; Open, at the row's end, browses it. */}
                    <a href={`#/settings/collections/${c.id}`}>{c.name}</a>
                  </td>
                  <td>{c.type}</td>
                  <td>
                    {dynamic ? "🔍 saved search" : c.ordered ? "static · ordered" : "static"}
                  </td>
                  <td>{c.item_count.toLocaleString()}</td>
                  <td>{formatSize(c.total_size)}</td>
                  <td className="muted">{kindsSummary(c.kinds)}</td>
                  <td className="row-actions">
                    <a href={`#/collections/${c.id}`} title={`Browse ${c.name}`}>
                      Open
                    </a>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      {/* Not prominent, per the plan: the primary way to create a
          collection is AddToCollectionModal's inline CreateInline, from a
          file or a selection. This is the secondary path, for when there
          is nothing selected yet. */}
      {showCreate ? (
        <CreateCollectionModal
          onClose={() => setShowCreate(false)}
          onCreated={(c) => {
            setShowCreate(false);
            refresh();
            window.location.hash = `#/collections/${c.id}`;
          }}
        />
      ) : (
        <button className="raw-btn" onClick={() => setShowCreate(true)}>
          + New collection
        </button>
      )}
      <button className="raw-btn" onClick={() => setShowImport(true)}>
        Import…
      </button>
      {showImport && (
        <ImportCollectionModal
          onClose={() => setShowImport(false)}
          onImported={(c) => {
            setShowImport(false);
            refresh();
            window.location.hash = `#/collections/${c.id}`;
          }}
        />
      )}
    </div>
  );
}

// CollectionDetail is a collection's settings page
// (#/settings/collections/{id}), reached from CollectionsPage, modelled on
// LibraryDetail: a few facts at the top, then every setting in one form,
// saved together from a bar that appears once something differs. The
// collection's items are browsed elsewhere, at #/collections/{id}
// (CollectionView); "Open collection" goes there. Export, Clone and Share
// are actions, not settings, so they sit above the form; Freeze and Delete
// are one-way, so they are in the danger zone at the end.
export function CollectionDetail({
  collection,
  onChanged,
  onBack,
}: {
  collection?: Collection;
  onChanged: () => void;
  onBack: () => void;
}) {
  const [showShare, setShowShare] = useState(false);
  const [showClone, setShowClone] = useState(false);

  if (!collection) {
    return (
      <div className="admin">
        <h2>Collection not found</h2>
        <p className="hint">
          <a href="#/settings/collections">← Back to Collections</a>
        </p>
      </div>
    );
  }

  const dynamic = collection.membership === "dynamic";
  const canEdit = collection.role === "owner" || collection.role === "admin";
  const isOwner = collection.role === "owner";

  return (
    <div className="admin collection-detail">
      <p className="hint">
        <a href="#/settings/collections">← Collections</a>
      </p>
      <h2>{collection.name}</h2>

      <dl className="lib-props">
        <dt>Type</dt>
        <dd>{collection.type}</dd>
        <dt>Membership</dt>
        <dd>{dynamic ? "dynamic (saved search)" : "static"}</dd>
        {dynamic && (
          <>
            <dt>Criteria</dt>
            <dd className="path-dim">
              {describeParams(savedQueryToParams(collection.query)).join(" · ") || "none"}
            </dd>
          </>
        )}
        <dt>Items</dt>
        <dd>{collection.item_count.toLocaleString()}</dd>
        {/* An editor changes these in the form below; anyone else sees them here. */}
        {!canEdit && (
          <>
            <dt>Ordered</dt>
            <dd>{dynamic ? "—" : collection.ordered ? "yes" : "no"}</dd>
            <dt>Description</dt>
            <dd className="path-dim">{collection.description || "—"}</dd>
          </>
        )}
      </dl>

      <div className="actions">
        <a className="button-link" href={`#/collections/${collection.id}`}>
          Open collection →
        </a>
        {/* Read access is all export needs (it writes nothing). The server
            marks the response as an attachment, so this downloads. */}
        <button type="button" onClick={() => (window.location.href = api.exportCollectionURL(collection.id))}>
          Export JSON backup
        </button>
        <button type="button" onClick={() => setShowClone(true)}>
          Clone…
        </button>
        {isOwner && (
          <button type="button" onClick={() => setShowShare(true)}>
            Share…
          </button>
        )}
      </div>

      {canEdit && (
        <CollectionSettings
          key={collection.id}
          collection={collection}
          onChanged={onChanged}
          dangerZone={
            isOwner && <CollectionDangerZone collection={collection} onChanged={onChanged} onDeleted={onBack} />
          }
        />
      )}

      {showShare && <ShareModal collection={collection} onClose={() => setShowShare(false)} />}
      {showClone && (
        <CloneCollectionModal
          collection={collection}
          onClose={() => setShowClone(false)}
          onChanged={onChanged}
          onCloned={(c) => {
            setShowClone(false);
            // Land on the copy's own settings, where Share is.
            window.location.hash = `#/settings/collections/${c.id}`;
          }}
        />
      )}
    </div>
  );
}

// SYNC_BITRATES are the caps a collection may set, in the exact
// sync_max_bitrate wire form. There is no semantic name for each rung the
// way convert_quality has "low"/"medium"/"high" — the label a listener
// picks between *is* the bitrate — so the value is the bitrate itself.
const SYNC_BITRATES = ["96k", "128k", "160k", "192k"];

// SYNC_TRANSCODE_VIDEO_MODES are sync_transcode_video's three values, in
// the order shown. "transcode" is also what "" (unset) means, so it doubles
// as the value shown for a collection that has never set this — see
// syncTranscodeVideo's doc comment on the server.
const SYNC_TRANSCODE_VIDEO_MODES: { value: string; label: string }[] = [
  { value: "transcode", label: "Convert what the device cannot play (default)" },
  { value: "skip", label: "Leave those files off the device" },
  { value: "original", label: "Download the original file anyway" },
];

// CollDraft is every editable setting of a collection, in the form's terms:
// defaults resolved (the built-in view, the type's columns, "transcode"),
// so a field is changed exactly when its value differs from the saved one.
interface CollDraft {
  name: string;
  description: string;
  ordered: boolean;
  default_view: string;
  columns: string[];
  sync_max_bitrate: string; // "" = no cap
  sync_transcode_video: string;
}

function collDraftOf(c: Collection): CollDraft {
  const views = viewsForType(c.type);
  return {
    name: c.name,
    description: c.description,
    ordered: c.ordered,
    default_view:
      c.default_view && views.includes(c.default_view as ViewKind)
        ? c.default_view
        : defaultViewForType(c.type),
    columns: resolveColumns(c.type, c.columns),
    sync_max_bitrate: c.sync_max_bitrate || "",
    sync_transcode_video: c.sync_transcode_video || "transcode",
  };
}

const sameColl = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

// collPatchOf maps the changed fields to the PATCH body, storing a value
// that equals the built-in default as empty, as the server expects.
function collPatchOf(c: Collection, d: CollDraft, changed: (keyof CollDraft)[]) {
  const p: Parameters<typeof api.updateCollection>[1] = {};
  for (const k of changed) {
    switch (k) {
      case "name":
        p.name = d.name.trim();
        break;
      case "description":
        p.description = d.description.trim();
        break;
      case "ordered":
        p.ordered = d.ordered;
        break;
      case "default_view":
        p.default_view = d.default_view === defaultViewForType(c.type) ? "" : d.default_view;
        break;
      case "columns":
        p.columns = sameColl(d.columns, defaultColumns(c.type)) ? [] : d.columns;
        break;
      case "sync_max_bitrate":
        p.sync_max_bitrate = d.sync_max_bitrate;
        break;
      case "sync_transcode_video":
        p.sync_transcode_video = d.sync_transcode_video;
        break;
    }
  }
  return p;
}

// CollectionSettings is the editable half of CollectionDetail. Edits are an
// overlay on the saved values, so a refresh of the collection (someone
// else's change, a sidebar reload) never clobbers what is being typed.
function CollectionSettings({
  collection,
  onChanged,
  dangerZone,
}: {
  collection: Collection;
  onChanged: () => void;
  dangerZone: React.ReactNode;
}) {
  const id = useId();
  const [edits, setEdits] = useState<Partial<CollDraft>>({});
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState("");

  const base = collDraftOf(collection);
  const d: CollDraft = { ...base, ...edits };
  const changed = (Object.keys(edits) as (keyof CollDraft)[]).filter(
    (k) => !sameColl(edits[k], base[k])
  );
  const isChanged = (k: keyof CollDraft) => changed.includes(k);
  const set = <K extends keyof CollDraft>(k: K, v: CollDraft[K]) =>
    setEdits((e) => ({ ...e, [k]: v }));

  const problems: string[] = [];
  if (!d.name.trim()) problems.push("Name cannot be empty.");
  if (d.columns.length === 0) problems.push("Keep at least one table column.");

  // Clear the edits once the saved collection has come back, not when Save
  // resolves, so the old values never flash in between.
  useEffect(() => {
    if (!saved) return;
    setEdits({});
    setSaved(false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collection]);

  useLeaveGuard(changed.length > 0, `Discard your unsaved changes to ${collection.name}?`);

  const save = async () => {
    setSaving(true);
    setError("");
    try {
      await api.updateCollection(collection.id, collPatchOf(collection, d, changed));
      setSaved(true);
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  const dynamic = collection.membership === "dynamic";
  const t = collection.type;
  const syncAudio = t === "audio" || t === "mixed";
  const syncVideo = t === "video" || t === "mixed";

  return (
    <div className="user-form library-form settings-form">
      <h3>General</h3>
      <div className="form-rows">
        <FormRow label="Name" htmlFor={`${id}-name`} changed={isChanged("name")}>
          <input id={`${id}-name`} value={d.name} onChange={(e) => set("name", e.target.value)} />
        </FormRow>
        <FormRow
          label="Description"
          htmlFor={`${id}-desc`}
          changed={isChanged("description")}
          info="Shown under the collection's name when it is opened."
        >
          <input
            id={`${id}-desc`}
            value={d.description}
            onChange={(e) => set("description", e.target.value)}
          />
        </FormRow>
        {/* A saved search has no positions to order by; its order is its
            saved sort, and the server refuses the flag. */}
        {!dynamic && (
          <FormRow
            label="Ordered"
            htmlFor={`${id}-ordered`}
            changed={isChanged("ordered")}
            info="Keep the items in a hand-arranged order (drag them in the list view), rather than sorted."
          >
            <input
              id={`${id}-ordered`}
              type="checkbox"
              checked={d.ordered}
              onChange={(e) => set("ordered", e.target.checked)}
            />
          </FormRow>
        )}
      </div>

      <h3>Browsing</h3>
      <div className="form-rows">
        <FormRow
          label="Default view"
          htmlFor={`${id}-view`}
          changed={isChanged("default_view")}
          info="The layout this collection opens in. Viewers can switch views themselves; their choice is remembered on their device and overrides this."
        >
          <select id={`${id}-view`} value={d.default_view} onChange={(e) => set("default_view", e.target.value)}>
            {viewsForType(t).map((v) => (
              <option key={v} value={v}>
                {v === "grid" ? "Grid" : v === "table" ? "Table" : "List"}
                {v === defaultViewForType(t) ? " (default)" : ""}
              </option>
            ))}
          </select>
        </FormRow>
        <FormRow
          label="Table columns"
          top
          changed={isChanged("columns")}
          info="Which columns the table view shows, and their order. Shared by everyone who views the collection."
        >
          <ColumnsEditor type={t} value={d.columns} onChange={(c) => set("columns", c)} />
        </FormRow>
      </div>

      {(syncAudio || syncVideo) && (
        <>
          <h3>Device sync</h3>
          <div className="form-rows">
            {syncAudio && (
              <FormRow
                label="Audio bitrate cap"
                htmlFor={`${id}-bitrate`}
                changed={isChanged("sync_max_bitrate")}
                info="Downsizes audio to this bitrate when a device syncs the collection, so a high-bitrate library still fits on a phone. A file already at or below the cap is synced untouched, never re-encoded upward."
              >
                <select
                  id={`${id}-bitrate`}
                  value={d.sync_max_bitrate}
                  onChange={(e) => set("sync_max_bitrate", e.target.value)}
                >
                  <option value="">No cap (default)</option>
                  {SYNC_BITRATES.map((b) => (
                    <option key={b} value={b}>
                      {b}
                    </option>
                  ))}
                </select>
              </FormRow>
            )}
            {syncVideo && (
              <FormRow
                label="Unplayable video"
                htmlFor={`${id}-transcode`}
                changed={isChanged("sync_transcode_video")}
                info="Some video files play on some devices and not others. This decides what a device sync does with a file it predicts it cannot play."
              >
                <select
                  id={`${id}-transcode`}
                  value={d.sync_transcode_video}
                  onChange={(e) => set("sync_transcode_video", e.target.value)}
                >
                  {SYNC_TRANSCODE_VIDEO_MODES.map((m) => (
                    <option key={m.value} value={m.value}>
                      {m.label}
                    </option>
                  ))}
                </select>
              </FormRow>
            )}
          </div>
        </>
      )}

      {dangerZone}

      <SaveBar
        count={changed.length}
        problems={problems}
        error={error}
        saving={saving}
        onSave={save}
        onDiscard={() => {
          setEdits({});
          setError("");
        }}
      />
    </div>
  );
}

// CollectionDangerZone holds the collection's one-way actions: Freeze (a
// saved search becomes a static list, owner only, since the query resolves
// through the caller's own readable libraries) and Delete. Neither touches
// a file.
function CollectionDangerZone({
  collection,
  onChanged,
  onDeleted,
}: {
  collection: Collection;
  onChanged: () => void;
  onDeleted: () => void;
}) {
  const [confirming, setConfirming] = useState<"freeze" | "delete">();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const dynamic = collection.membership === "dynamic";
  const n = collection.item_count;

  const run = async () => {
    setBusy(true);
    setError("");
    try {
      if (confirming === "freeze") {
        await api.freezeCollection(collection.id);
        setConfirming(undefined);
        onChanged();
      } else {
        await api.deleteCollection(collection.id);
        setConfirming(undefined);
        onChanged();
        onDeleted();
      }
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="danger-zone">
      <h3>Danger zone</h3>
      {dynamic && (
        <div className="danger-zone-row">
          <div>
            <b>Freeze to a static collection</b>
            <p className="hint">
              Keeps today's {n.toLocaleString()} {n === 1 ? "file" : "files"} as a hand-curated list.
              It stops following the search. This cannot be undone.
            </p>
          </div>
          <button type="button" className="danger" onClick={() => setConfirming("freeze")}>
            Freeze
          </button>
        </div>
      )}
      <div className="danger-zone-row">
        <div>
          <b>Delete this collection</b>
          <p className="hint">Removes the collection and its shares. The files themselves are not touched.</p>
        </div>
        <button type="button" className="danger" onClick={() => setConfirming("delete")}>
          Delete collection
        </button>
      </div>
      {error && <div className="error">{error}</div>}
      {confirming && (
        <Modal
          title={confirming === "freeze" ? `Freeze ${collection.name}?` : `Delete ${collection.name}?`}
          onClose={() => setConfirming(undefined)}
        >
          <p>
            {confirming === "freeze"
              ? freezeConfirmText(collection.name, n)
              : "The collection and everyone's access to it are removed. This cannot be undone."}
          </p>
          <div className="modal-footer">
            <button type="button" onClick={() => setConfirming(undefined)}>
              Cancel
            </button>
            <button type="button" className="danger" onClick={run} disabled={busy}>
              {confirming === "freeze" ? (busy ? "Freezing…" : "Freeze") : busy ? "Deleting…" : "Delete collection"}
            </button>
          </div>
        </Modal>
      )}
    </div>
  );
}

// AddToCollectionModal adds the given files to a collection that accepts
// them. Self-contained: it fetches the caller's collections and only offers
// those they can edit (owner/admin) whose type accepts every selected kind —
// so a photos-and-videos selection offers mixed collections only, and an
// all-photos selection offers both photo and mixed ones.
//
// kinds is the distinct set of MediaFile.type values in the selection, never
// a library type: a mixed library holds several kinds, so the files decide.
export function AddToCollectionModal({
  fileIds,
  kinds,
  onClose,
  onAdded,
}: {
  fileIds: string[];
  kinds: string[];
  onClose: () => void;
  onAdded?: () => void;
}) {
  const [colls, setColls] = useState<Collection[]>([]);
  const [error, setError] = useState("");
  const [done, setDone] = useState("");
  const [creating, setCreating] = useState(false);

  // A collection accepts the selection when its own kinds cover all of them.
  const accepts = (c: Collection) => kinds.every((k) => kindsForType(c.type).includes(k));
  // One kind keeps its own collection type; several needs a mixed one.
  const newType = kinds.length === 1 ? kinds[0] : "mixed";
  const label = kinds.length === 1 ? kinds[0] : "mixed";

  const load = () =>
    api
      .collections()
      .then((all) =>
        setColls(
          all.filter(
            (c) =>
              // A saved search's members come from its criteria, so it is
              // not somewhere files can be put — the server refuses with
              // 409, and offering it here would be an invitation to that.
              c.membership !== "dynamic" &&
              accepts(c) &&
              (c.role === "owner" || c.role === "admin")
          )
        )
      )
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    if (kinds.length > 0) load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [kinds.join(",")]);

  const addTo = (c: Collection) => {
    api
      .addCollectionItems(c.id, fileIds)
      .then(() => {
        onAdded?.();
        // A single file, fully successful, has nothing to report — close
        // immediately rather than making the user click Close to dismiss an
        // empty confirmation. A multi-file add still shows the banner: it's
        // the only feedback that the batch actually landed.
        if (fileIds.length === 1) {
          onClose();
        } else {
          setDone(`Added ${fileIds.length} to "${c.name}".`);
        }
      })
      .catch((e) => setError(String(e.message ?? e)));
  };

  return (
    <Modal title="Add to collection" onClose={onClose}>
      <div className="modal-body">
        {kinds.length === 0 ? (
          <div className="muted">Select files to add them to a collection.</div>
        ) : creating ? (
          <CreateInline
            type={newType}
            onCancel={() => setCreating(false)}
            onCreated={(c) => {
              setCreating(false);
              addTo(c);
              load();
            }}
          />
        ) : (
          <>
            <div className="muted">
              Adding {fileIds.length} {kinds.join(" + ")} file{fileIds.length === 1 ? "" : "s"}.
            </div>
            {colls.length === 0 && (
              <div className="muted">No {label} collections you can edit yet.</div>
            )}
            <ul className="pick-list">
              {colls.map((c) => (
                <li key={c.id}>
                  <button className="pick" onClick={() => addTo(c)}>
                    {c.name} <span className="muted">· {c.item_count}</span>
                  </button>
                </li>
              ))}
            </ul>
            <button onClick={() => setCreating(true)}>＋ New collection…</button>
          </>
        )}
        {done && <div className="form-ok">{done}</div>}
        {error && <div className="form-error">{error}</div>}
        <div className="modal-footer">
          <button onClick={onClose}>Close</button>
        </div>
      </div>
    </Modal>
  );
}

// CreateInline is a compact create form used inside AddToCollectionModal;
// the type is fixed to the files being added.
function CreateInline({
  type,
  onCancel,
  onCreated,
}: {
  type: string;
  onCancel: () => void;
  onCreated: (c: Collection) => void;
}) {
  const [name, setName] = useState("");
  const [error, setError] = useState("");
  const submit = () => {
    if (!name.trim()) {
      setError("Name is required.");
      return;
    }
    api
      .createCollection({ name: name.trim(), type })
      .then(onCreated)
      .catch((e) => setError(String(e.message ?? e)));
  };
  return (
    <div className="create-inline">
      <label className="field">
        <span>New {type} collection</span>
        <input value={name} autoFocus onChange={(e) => setName(e.target.value)} />
      </label>
      {error && <div className="form-error">{error}</div>}
      <div className="modal-footer">
        <button onClick={onCancel}>Cancel</button>
        <button className="primary" onClick={submit}>
          Create &amp; add
        </button>
      </div>
    </div>
  );
}

// Edit/Share icons for CollectionView's header buttons — stroke-based like
// the hamburger and view-switcher icons elsewhere, so an icon-only button
// still needs its own aria-label/title (the glyph alone isn't accessible).
const editIcon = (
  <svg width="16" height="16" viewBox="0 0 24 24" aria-hidden="true">
    <path
      d="M17 3a2.828 2.828 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5L17 3z"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
    />
  </svg>
);

const shareIcon = (
  <svg width="16" height="16" viewBox="0 0 24 24" aria-hidden="true">
    <g fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round">
      <circle cx="18" cy="5" r="3" />
      <circle cx="6" cy="12" r="3" />
      <circle cx="18" cy="19" r="3" />
      <line x1="8.59" y1="13.51" x2="15.42" y2="17.49" />
      <line x1="15.41" y1="6.51" x2="8.59" y2="10.49" />
    </g>
  </svg>
);

// CollectionView browses one collection: header + role-gated actions +
// its member files (in order, with reorder/remove for editors).
export function CollectionView({
  id,
  session,
  libs,
  onChanged,
  onCollectionInfo,
  onBack,
}: {
  id: string;
  session: SessionInfo;
  // App.tsx's own library list, threaded through only for MediaGrid's
  // hover-preview lookup (a collection can span libraries with different
  // hover_preview settings, so each item needs its own library's, not the
  // collection's single `type`).
  libs?: Library[];
  onChanged: () => void;
  // Fires whenever this view fetches a fresh Collection (count/size),
  // including just opening it — lets the sidebar patch its cached row in
  // place instead of waiting for a full onChanged() refetch.
  onCollectionInfo: (c: Collection) => void;
  onBack: () => void;
}) {
  const [coll, setColl] = useState<Collection>();
  const [items, setItems] = useState<MediaFile[]>([]);
  useArtworkRefresh(items, (fresh) => setItems((prev) => prev.map((f) => fresh.get(f.id) ?? f)));
  const [error, setError] = useState("");
  const [showEdit, setShowEdit] = useState(false);
  const [showShare, setShowShare] = useState(false);
  // What Download… was asked for: the selected ids, or the whole collection.
  // Held as state so the dialog keeps one list while it is open.
  const [download, setDownload] = useState<{ ids?: string[] } | null>(null);
  const [showClone, setShowClone] = useState(false);
  // Explicit ids only — a collection's whole membership is already loaded
  // (no paging), so unlike the browse view there is no "all matching"
  // beyond what's here to escalate to.
  const [selIds, setSelIds] = useState<Set<string>>(new Set());
  const [bulkSelector, setBulkSelector] = useState<Selector | null>(null);
  const [addToColl, setAddToColl] = useState<{ fileIds: string[]; kinds: string[] } | null>(null);
  // "Artwork Lookup…" (TC-0228): one audio file opens the one-file dialog,
  // more the bulk run; offered only while lookups are on, to a caller who
  // can write a library (each file's library is checked by the server).
  const [artOne, setArtOne] = useState<MediaFile | null>(null);
  const [artManySel, setArtManySel] = useState<Selector | null>(null);
  const artworkLookup = useArtworkLookup(
    session.admin || Object.values(session.roles ?? {}).includes("admin")
  );
  const artRoute = routeLookup({ mode: "ids", ids: [...selIds] }, items);
  const openArtworkLookup = () => {
    if (artRoute.kind === "one") setArtOne(artRoute.file);
    else if (artRoute.kind === "many") setArtManySel({ ids: [...selIds] });
  };

  const loadItems = () =>
    api
      .collectionItems(id)
      .then((r) => setItems(r.results))
      .catch((e) => setError(String(e.message ?? e)));
  const loadColl = () =>
    api
      .collection(id)
      .then((c) => {
        setColl(c);
        onCollectionInfo(c);
      })
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    setError("");
    setSelIds(new Set());
    loadColl();
    loadItems();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id]);

  // tableSelection is handed to whichever of MediaGrid/FileTable/MediaList
  // is rendered below — each builds its own useRangeSelect from it, so
  // there is no range-select hook of this component's own to keep ahead of
  // the early returns any more (there was, when ItemRow wired the range
  // gutter by hand).
  const fileIds = items.map((f) => f.id);
  const tableSelection: TableSelection = {
    mode: "ids",
    total: items.length,
    isSelected: (fid) => selIds.has(fid),
    allLoaded: items.length > 0 && fileIds.every((fid) => selIds.has(fid)),
    someLoaded: fileIds.some((fid) => selIds.has(fid)),
    setRange: (base, fromId, toId, on) => setSelIds(applyRange(base, fileIds, fromId, toId, on)),
    toggleAll: () =>
      setSelIds((sel) => {
        const all = items.length > 0 && fileIds.every((fid) => sel.has(fid));
        return all ? new Set() : new Set(fileIds);
      }),
    // Nothing beyond the loaded rows to escalate to — see the comment on
    // selIds above.
    onSelectAllMatching: () => {},
  };

  // The view (list/table/grid) this collection browses in — own scope key
  // (`collection:{id}`), same shape as the Apple client's
  // `tc-view:collection:{uuid}` default, so the two clients' remembered
  // choices are at least named alike. Same precedence chain as a library's:
  // the viewer's remembered choice for this collection, then the
  // collection's own admin-set default_view, then the type default.
  // Hooks must run unconditionally (ahead of the early returns below), so
  // this resolves to the list default until coll has actually loaded.
  const [view, setView] = useState<ViewKind>("list");
  const [gridSize, setGridSize] = useState<GridSize>("m");
  const [showInfo, setShowInfo] = useState(true);
  const scopeKey = `collection:${id}`;
  useEffect(() => {
    setView(loadView(scopeKey, coll?.default_view, coll?.type));
    setGridSize(loadGridSize(scopeKey));
    setShowInfo(loadGridInfo(scopeKey));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, coll?.default_view, coll?.type]);
  const onViewChange = (v: ViewKind) => {
    localStorage.setItem(`tc-view:${scopeKey}`, v);
    setView(v);
  };
  const onGridSizeChange = (s: GridSize) => {
    localStorage.setItem(`tc-grid-size:${scopeKey}`, s);
    setGridSize(s);
  };
  const onGridInfoChange = (v: boolean) => {
    localStorage.setItem(`tc-grid-info:${scopeKey}`, v ? "1" : "0");
    setShowInfo(v);
  };

  if (error && !coll) return <div className="empty">{error}</div>;
  if (!coll) return null;

  const canEdit = coll.role === "owner" || coll.role === "admin";
  const isOwner = coll.role === "owner";
  // The kinds actually present, read from the loaded members — the whole
  // membership is already here, so no count query is needed.
  const playKinds = [...new Set(items.map((f) => f.type))].filter((k) =>
    PLAYABLE_KINDS.includes(k)
  );

  const selCount = selIds.size;
  // The kinds actually selected, for AddToCollectionModal's type filter —
  // mirrors App.tsx's selectionKinds, simplified since a collection has no
  // query to fall back on.
  const selectionKinds = (): string[] => {
    const chosen = items.filter((f) => selIds.has(f.id));
    return [...new Set(chosen.map((f) => f.type))].filter(Boolean);
  };
  const openBulk = () => {
    const ids = [...selIds];
    if (ids.length > MAX_BULK_SELECT) {
      setError(
        `Select at most ${MAX_BULK_SELECT} files at once (you selected ${ids.length}) — narrow the selection.`
      );
      return;
    }
    setBulkSelector({ ids });
  };
  const openAddToColl = () =>
    setAddToColl({ fileIds: [...selIds], kinds: selectionKinds() });

  // openItem is onOpen for all three view components: carries the
  // collection as the session source, so opening a member steps through
  // the collection's own order rather than dead-ending on one file. Mirrors
  // the href the old per-row rendering built inline.
  const openItem = (fileId: string, index: number) => {
    window.location.hash = fileHash({
      id: fileId,
      collection: id,
      session: { params: {}, collection: id, index },
    });
  };

  const move = (index: number, dir: -1 | 1) => {
    const next = [...items];
    const j = index + dir;
    if (j < 0 || j >= next.length) return;
    [next[index], next[j]] = [next[j], next[index]];
    setItems(next); // optimistic
    api
      .reorderCollection(id, next.map((f) => f.id))
      .catch((e) => {
        setError(String(e.message ?? e));
        loadItems();
      });
  };
  const remove = (fileId: string) => {
    api
      .removeCollectionItem(id, fileId)
      .then(() => {
        setItems((prev) => prev.filter((f) => f.id !== fileId));
        setSelIds((prev) => {
          if (!prev.has(fileId)) return prev;
          const next = new Set(prev);
          next.delete(fileId);
          return next;
        });
        loadColl();
      })
      .catch((e) => setError(String(e.message ?? e)));
  };
  // bulkRemove is the "Remove from collection" bulk action, offered from
  // the grid and table views where an individual row has no × of its own
  // (only `list`'s MediaList does, via onRemove below) — table/grid gain
  // full browse parity in this stage, but removing one member still means
  // switching to list, or selecting it and using this instead. No bulk
  // endpoint exists server-side, so this is one request per file, same
  // shape as everything else on this page that must call the server once
  // per item.
  const bulkRemove = () => {
    const ids = [...selIds];
    Promise.all(ids.map((fid) => api.removeCollectionItem(id, fid)))
      .then(() => {
        setItems((prev) => prev.filter((f) => !ids.includes(f.id)));
        setSelIds(new Set());
        loadColl();
      })
      .catch((e) => setError(String(e.message ?? e)));
  };
  const del = () => {
    if (!window.confirm(`Delete collection "${coll.name}"? This cannot be undone.`)) return;
    api
      .deleteCollection(id)
      .then(() => {
        onChanged();
        onBack();
      })
      .catch((e) => setError(String(e.message ?? e)));
  };

  return (
    <div className="collection-view">
      <a className="back" href="#/" onClick={onBack}>
        ← Back
      </a>
      <div className="detail-head">
        <h2>{coll.name}</h2>
        <span className="coll-badges">
          <span className="badge">{coll.type}</span>
          {coll.ordered && <span className="badge">ordered</span>}
          <span className="muted">
            {coll.item_count} item{coll.item_count === 1 ? "" : "s"} · {formatSize(coll.total_size)}
          </span>
        </span>
        {/* The collection page has no results-controls row, so the play
            control lives in the header beside the badges. Its entries
            come from the members' own kinds, never the collection type —
            a mixed collection's type says what it accepts, not what it
            currently holds. */}
        <PlayControls
          kinds={playKinds}
          randomNote={
            coll.ordered
              ? "Shuffles the whole collection, ignoring its saved order."
              : "Shuffles the whole collection."
          }
          orderNote={
            coll.ordered
              ? "Plays in the collection's order."
              : "Plays in the order the items were added."
          }
          onPlay={(kind, random) => {
            window.location.hash = startPlayHash({ collection: id }, kind, random);
          }}
        />
        {view === "grid" && (
          <>
            <GridSizeStepper size={gridSize} onChange={onGridSizeChange} />
            <GridInfoToggle on={showInfo} onChange={onGridInfoChange} />
          </>
        )}
        {viewsForType(coll.type).length > 1 && (
          <ViewSwitcher view={view} onChange={onViewChange} />
        )}
        {/* Select-all itself lives in each view's own header (MediaGrid's
            and MediaList's "Select all on this page" bar, FileTable's
            thead checkbox) — same split as the browse view, rather than a
            second toggle here duplicating it. */}
        {!canEdit && selCount > 0 && (
          <>
            <span className="sel-count">{selCount} selected</span>
            <button onClick={() => setSelIds(new Set())}>Clear</button>
          </>
        )}
        {canEdit && selCount > 0 && (
          <SelectionActions
            count={selCount}
            allMode={false}
            total={items.length}
            onEdit={openBulk}
            onAddToCollection={openAddToColl}
            onRemove={bulkRemove}
            onArtworkLookup={artworkLookup && artRoute.kind !== "none" ? openArtworkLookup : undefined}
            onClear={() => setSelIds(new Set())}
          />
        )}
        {canEdit && (
          <button
            className="raw-btn"
            aria-label="Edit collection"
            title="Edit collection"
            onClick={() => setShowEdit(true)}
          >
            {editIcon}
          </button>
        )}
        {/* Download needs only read access, so every viewer gets the menu;
            granting access to others stays the owner's. */}
        <MenuButton
          label="Share collection"
          triggerClass="share-trigger"
          icon={
            <>
              {shareIcon}
              <span className="menu-caret" aria-hidden="true">▾</span>
            </>
          }
        >
          {(close) => (
            <>
              {isOwner && (
                <MenuItem
                  label="With Tidecomb user…"
                  onClick={() => {
                    close();
                    setShowShare(true);
                  }}
                />
              )}
              {selCount > 0 && (
                <MenuItem
                  label={`Download selected (${selCount})…`}
                  onClick={() => {
                    close();
                    // In the collection's order, and without any id no longer in it.
                    setDownload({ ids: fileIds.filter((f) => selIds.has(f)) });
                  }}
                />
              )}
              <MenuItem
                label={selCount > 0 ? "Download all…" : "Download…"}
                onClick={() => {
                  close();
                  setDownload({});
                }}
              />
            </>
          )}
        </MenuButton>
        <MenuButton label="More actions">
          {(close) => (
            <>
              <MenuItem
                label="Export JSON backup"
                onClick={() => {
                  close();
                  // The server marks the response as an attachment, so this
                  // downloads the export rather than navigating the page —
                  // same convention as the file detail page's own Download
                  // button. Read access is all export needs (it writes
                  // nothing), so unlike Edit/Share it isn't gated on
                  // canEdit/isOwner.
                  window.location.href = api.exportCollectionURL(id);
                }}
              />
              <MenuItem
                label="Clone…"
                description="Copy this collection so you can share full edit access without touching the original."
                onClick={() => {
                  close();
                  setShowClone(true);
                }}
              />
            </>
          )}
        </MenuButton>
        {isOwner && (
          <button className="raw-btn danger" onClick={del}>
            Delete
          </button>
        )}
      </div>
      {coll.description && <p className="coll-desc">{coll.description}</p>}
      {error && <div className="form-error">{error}</div>}
      {items.length === 0 ? (
        <div className="empty placeholder">
          This collection is empty. Add files from a library browse or a file's detail page.
        </div>
      ) : view === "grid" && viewsForType(coll.type).includes("grid") ? (
        <MediaGrid
          files={items}
          onOpen={openItem}
          type={coll.type}
          width={GRID_SIZES[gridSize].w}
          sizeClass={GRID_SIZES[gridSize].cls}
          selection={tableSelection}
          libs={libs}
          showInfo={showInfo}
        />
      ) : view === "table" && viewsForType(coll.type).includes("table") ? (
        <FileTable
          files={items}
          onOpen={openItem}
          selection={tableSelection}
          columns={resolveColumns(coll.type, coll.columns)}
        />
      ) : (
        <MediaList
          files={items}
          onOpen={openItem}
          selection={tableSelection}
          ordered={coll.ordered}
          onMove={canEdit && coll.ordered ? move : undefined}
          onRemove={canEdit ? remove : undefined}
        />
      )}
      {showEdit && (
        <EditCollectionModal
          collection={coll}
          onClose={() => setShowEdit(false)}
          onSaved={(c) => {
            setColl(c);
            setShowEdit(false);
            onChanged();
          }}
        />
      )}
      {showShare && <ShareModal collection={coll} onClose={() => setShowShare(false)} />}
      {download && (
        <DownloadCollectionModal collection={coll} ids={download.ids} onClose={() => setDownload(null)} />
      )}
      {showClone && (
        <CloneCollectionModal
          collection={coll}
          onClose={() => setShowClone(false)}
          onChanged={onChanged}
          onCloned={(c) => {
            setShowClone(false);
            // Mirrors the create/import precedent: land on the new
            // collection so the next thing to do — Share it — is a click
            // away.
            window.location.hash = `#/collections/${c.id}`;
          }}
        />
      )}
      {artOne && artworkLookup && (
        <ArtworkLookupDialog
          file={artOne}
          state={artworkLookup}
          username={session.username}
          onClose={() => setArtOne(null)}
          onApplied={(f) => setItems((prev) => prev.map((x) => (x.id === f.id ? f : x)))}
        />
      )}
      {artManySel && artworkLookup && (
        <ArtworkLookupManyDialog
          selector={artManySel}
          state={artworkLookup}
          username={session.username}
          onClose={() => setArtManySel(null)}
          onDone={() => {
            setArtManySel(null);
            setSelIds(new Set());
            loadItems();
          }}
        />
      )}
      {bulkSelector && (
        <BulkEditModal
          selector={bulkSelector}
          onClose={() => setBulkSelector(null)}
          onDone={() => {
            setBulkSelector(null);
            setSelIds(new Set());
            loadItems();
            loadColl();
          }}
        />
      )}
      {addToColl && (
        <AddToCollectionModal
          fileIds={addToColl.fileIds}
          kinds={addToColl.kinds}
          onClose={() => setAddToColl(null)}
          onAdded={onChanged}
        />
      )}
    </div>
  );
}
