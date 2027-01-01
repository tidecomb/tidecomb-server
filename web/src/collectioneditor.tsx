// The arranging half of Settings > Collections (TC-0230): the list as a
// tree the user drags about, like a browser's bookmark manager. What it
// edits is only this user's view (see collectionlayout.ts). Every drag has
// a button equivalent (Move up, Move down and Move selected to… above the
// list, for the ticked rows; Edit group for a group): dragging needs a mouse
// or a long press, and never works from a keyboard.
import { useState } from "react";
import { Collection, formatSize } from "./api";
import {
  addGroup,
  CollNode,
  GroupNode,
  LayoutEdit,
  LayoutNode,
  LayoutTree,
  moveNodes,
  newGroupId,
  nudge,
  patchNode,
  removeGroup,
  siblings,
  sortByName,
  Spot,
} from "./collectionlayout";
import { Modal, PencilIcon, SettingsLink } from "./components";
import { EyeIcon } from "./passwordfield";

// Where the dragged rows would land, and on which row to draw it.
interface DropMark {
  row: string;
  at: "before" | "after" | "into";
  spot: Spot;
}

const END = "end"; // the strip under the list: last at the top level

type Dialog =
  | { kind: "move"; ids: string[] }
  | { kind: "new" }
  | { kind: "group"; id: string };

export function CollectionTree({
  tree,
  onEdit,
  kinds,
}: {
  tree: LayoutTree;
  // Absent for a session with no account: there is nowhere to save, so the
  // list is read-only.
  onEdit?: (edit: LayoutEdit) => void;
  kinds: (c: Collection) => string;
}) {
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const [dragging, setDragging] = useState<string[] | null>(null);
  const [mark, setMark] = useState<DropMark | null>(null);
  const [dialog, setDialog] = useState<Dialog | null>(null);

  const rows = tree.flatMap((n) => (n.kind === "group" ? n.children : [n]));
  // Only what still exists: a picked collection may since have been deleted.
  const pickedIds = rows.filter((n) => picked.has(n.id)).map((n) => n.id);
  // Looked up afresh, since moving a group replaces the tree under its dialog.
  const editedGroup =
    dialog?.kind === "group"
      ? tree.find((n): n is GroupNode => n.kind === "group" && n.id === dialog.id)
      : undefined;
  const draggingGroup = tree.some((n) => n.kind === "group" && dragging?.includes(n.id));

  const startDrag = (e: React.DragEvent, id: string) => {
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData("text/plain", id); // Firefox starts no drag without data
    // Dragging one of several picked rows takes them all.
    setDragging(picked.has(id) ? pickedIds : [id]);
  };
  const endDrag = () => {
    setDragging(null);
    setMark(null);
  };

  const markFor = (e: React.DragEvent, n: LayoutNode): DropMark => {
    const box = e.currentTarget.getBoundingClientRect();
    const y = (e.clientY - box.top) / box.height;
    const { parent, nodes } = siblings(tree, n.id);
    const after = nodes[nodes.findIndex((s) => s.id === n.id) + 1]?.id ?? null;
    if (n.kind === "group" && !draggingGroup) {
      // Its top edge is the gap above it; the rest of it is the group.
      return y < 0.25
        ? { row: n.id, at: "before", spot: { parent: "", before: n.id } }
        : { row: n.id, at: "into", spot: { parent: n.id, before: null } };
    }
    if (parent && draggingGroup) {
      // Groups do not nest, so over a group's rows the drop is above it.
      return { row: parent, at: "before", spot: { parent: "", before: parent } };
    }
    if (n.kind === "group" && !n.collapsed && n.children.length > 0) {
      return { row: n.id, at: "before", spot: { parent: "", before: n.id } };
    }
    return y < 0.5
      ? { row: n.id, at: "before", spot: { parent, before: n.id } }
      : { row: n.id, at: "after", spot: { parent, before: after } };
  };

  const dropProps = (key: string, find: (e: React.DragEvent) => DropMark) => ({
    onDragOver: (e: React.DragEvent) => {
      if (!dragging) return; // something else's drag, e.g. a file
      e.preventDefault();
      e.dataTransfer.dropEffect = "move";
      const m = find(e);
      if (mark?.row !== m.row || mark.at !== m.at) setMark(m);
    },
    onDrop: (e: React.DragEvent) => {
      if (!dragging) return;
      e.preventDefault();
      onEdit?.(moveNodes(dragging, find(e).spot));
      setPicked(new Set());
      endDrag();
    },
    "data-drop": mark?.row === key ? mark.at : undefined,
  });

  const rowClass = (n: LayoutNode, dim: boolean) =>
    [
      n.kind === "group" ? "coll-group-row" : "",
      dim ? "coll-hidden" : "",
      dragging?.includes(n.id) ? "coll-dragging" : "",
    ]
      .filter(Boolean)
      .join(" ");

  const handle = (n: LayoutNode) =>
    onEdit && (
      <td className="coll-handle" draggable onDragStart={(e) => startDrag(e, n.id)} onDragEnd={endDrag} title="Drag to move">
        ⠿
      </td>
    );

  // The icon is the state (struck through = hidden, like its dimmed row); the
  // tooltip and the accessible name say what a click does.
  const eye = (n: LayoutNode, name: string) =>
    onEdit && (
      <button
        className="icon-btn coll-eye"
        aria-label={`${n.hidden ? "Show" : "Hide"} in the sidebar: ${name}`}
        title={
          n.hidden
            ? "Hidden from the sidebar. Click to show it."
            : "Shown in the sidebar. Click to hide it."
        }
        onClick={() => onEdit(patchNode(n.id, { hidden: !n.hidden }))}
      >
        <EyeIcon off={n.hidden} />
      </button>
    );

  const nudgeButtons = (id: string | undefined) =>
    ([[-1, "Move up"], [1, "Move down"]] as const).map(([by, label]) => {
      const edit = id ? nudge(tree, id, by) : null;
      return (
        <button key={label} type="button" className="raw-btn" disabled={!edit} onClick={() => edit && onEdit?.(edit)}>
          {label}
        </button>
      );
    });

  const collectionRow = (n: CollNode, group?: GroupNode) => {
    const c = n.collection;
    return (
      <tr key={n.id} className={rowClass(n, n.hidden || !!group?.hidden)} {...(onEdit && dropProps(n.id, (e) => markFor(e, n)))}>
        {handle(n)}
        {onEdit && (
          <td className="coll-pick">
            <input
              type="checkbox"
              aria-label={`Select ${c.name}`}
              checked={picked.has(n.id)}
              onChange={(e) => {
                const next = new Set(picked);
                if (e.target.checked) next.add(n.id);
                else next.delete(n.id);
                setPicked(next);
              }}
            />
          </td>
        )}
        <td className={group ? "coll-in-group" : undefined}>
          {/* The name browses the collection, as a library's does on
              Libraries; the icon at the row's end opens its settings. */}
          <a href={`#/collections/${c.id}`} title={`Browse ${c.name}`} draggable={false}>{c.name}</a>
        </td>
        <td>{c.type}</td>
        <td>{c.membership === "dynamic" ? "🔍 saved search" : c.ordered ? "static · ordered" : "static"}</td>
        <td>{c.item_count.toLocaleString()}</td>
        <td>{formatSize(c.total_size)}</td>
        <td className="muted">{kinds(c)}</td>
        <td className="row-actions">
          {eye(n, c.name)}{" "}
          <SettingsLink
            href={`#/settings/collections/${c.id}`}
            name={c.name}
            canEdit={c.role === "owner" || c.role === "admin"}
          />
        </td>
      </tr>
    );
  };

  const groupRow = (g: GroupNode) => (
    <tr key={g.id} className={rowClass(g, g.hidden)} {...(onEdit && dropProps(g.id, (e) => markFor(e, g)))}>
      {handle(g)}
      <td colSpan={onEdit ? 7 : 6}>
        <button
          className="coll-fold"
          aria-expanded={!g.collapsed}
          onClick={() => onEdit?.(patchNode(g.id, { collapsed: !g.collapsed }))}
        >
          <span className="caret">{g.collapsed ? "▸" : "▾"}</span> 📁 {g.name}{" "}
          <span className="muted">{g.children.length}</span>
        </button>
      </td>
      <td className="row-actions">
        {eye(g, g.name)}{" "}
        {onEdit && (
          <button
            className="icon-btn"
            aria-label={`Edit group: ${g.name}`}
            title={`Edit group: ${g.name}`}
            onClick={() => setDialog({ kind: "group", id: g.id })}
          >
            <PencilIcon />
          </button>
        )}
      </td>
    </tr>
  );

  return (
    <>
      {onEdit && (
        <div className="coll-tools">
          <button className="raw-btn" onClick={() => setDialog({ kind: "new" })}>
            {pickedIds.length ? `New group with ${pickedIds.length} selected…` : "New group…"}
          </button>
          <button
            className="raw-btn"
            disabled={pickedIds.length === 0}
            onClick={() => setDialog({ kind: "move", ids: pickedIds })}
          >
            Move selected to…
          </button>
          {/* One at a time; the row stays ticked, so it can be moved again. */}
          {nudgeButtons(pickedIds.length === 1 ? pickedIds[0] : undefined)}
          <button
            className="raw-btn"
            onClick={() => {
              if (confirm("Sort every group and collection by name? This replaces the order you arranged."))
                onEdit(sortByName);
            }}
          >
            Sort by name
          </button>
        </div>
      )}
      <table className="files libraries coll-tree">
        <thead>
          <tr>
            {onEdit && <th className="coll-handle" />}
            {onEdit && <th className="coll-pick" />}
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
          {tree.flatMap((n) =>
            n.kind === "group"
              ? [groupRow(n), ...(n.collapsed ? [] : n.children.map((c) => collectionRow(c, n)))]
              : [collectionRow(n)]
          )}
          {onEdit && (
            <tr
              className="coll-end"
              {...dropProps(END, () => ({ row: END, at: "before", spot: { parent: "", before: null } }))}
            >
              <td colSpan={9} />
            </tr>
          )}
        </tbody>
      </table>
      {dialog?.kind === "move" && (
        <MoveToGroup
          tree={tree}
          ids={dialog.ids}
          onClose={() => setDialog(null)}
          onEdit={(edit) => {
            onEdit?.(edit);
            setPicked(new Set());
            setDialog(null);
          }}
        />
      )}
      {dialog?.kind === "new" && (
        <GroupName
          title="New group"
          initial=""
          onClose={() => setDialog(null)}
          onSave={(name) => {
            onEdit?.(addGroup(newGroupId(), name, pickedIds));
            setPicked(new Set());
            setDialog(null);
          }}
        />
      )}
      {editedGroup && (
        <GroupName
          key={editedGroup.id}
          title="Edit group"
          initial={editedGroup.name}
          onClose={() => setDialog(null)}
          onSave={(name) => {
            onEdit?.(patchNode(editedGroup.id, { name }));
            setDialog(null);
          }}
        >
          <div className="coll-tools">
            {nudgeButtons(editedGroup.id)}
            <button
              type="button"
              className="raw-btn danger"
              title="Its collections are kept, outside the group"
              onClick={() => {
                onEdit?.(removeGroup(editedGroup.id));
                setDialog(null);
              }}
            >
              Delete group
            </button>
          </div>
          <p className="hint">Deleting a group keeps its collections.</p>
        </GroupName>
      )}
    </>
  );
}

function GroupName({
  title,
  initial,
  onClose,
  onSave,
  children,
}: {
  title: string;
  initial: string;
  onClose: () => void;
  onSave: (name: string) => void;
  children?: React.ReactNode;
}) {
  const [name, setName] = useState(initial);
  return (
    <Modal title={title} onClose={onClose}>
      <form
        className="modal-body"
        onSubmit={(e) => {
          e.preventDefault();
          if (name.trim()) onSave(name.trim());
        }}
      >
        <input autoFocus aria-label="Group name" maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />
        {children}
        <div className="modal-footer">
          <button type="button" onClick={onClose}>Cancel</button>
          <button type="submit" className="primary" disabled={!name.trim()}>Save</button>
        </div>
      </form>
    </Modal>
  );
}

function MoveToGroup({
  tree,
  ids,
  onClose,
  onEdit,
}: {
  tree: LayoutTree;
  ids: string[];
  onClose: () => void;
  onEdit: (edit: LayoutEdit) => void;
}) {
  const NEW = "new";
  const [to, setTo] = useState("");
  const [name, setName] = useState("");
  return (
    <Modal title={ids.length === 1 ? "Move collection" : `Move ${ids.length} collections`} onClose={onClose}>
      <form
        className="modal-body"
        onSubmit={(e) => {
          e.preventDefault();
          if (to !== NEW) onEdit(moveNodes(ids, { parent: to, before: null }));
          else if (name.trim()) onEdit(addGroup(newGroupId(), name.trim(), ids));
        }}
      >
        <select autoFocus aria-label="Move to" value={to} onChange={(e) => setTo(e.target.value)}>
          <option value="">Outside any group</option>
          {tree.map((n) => n.kind === "group" && <option key={n.id} value={n.id}>{n.name}</option>)}
          <option value={NEW}>New group…</option>
        </select>{" "}
        {to === NEW && (
          <input autoFocus aria-label="Group name" placeholder="Group name" maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />
        )}
        <div className="modal-footer">
          <button type="button" onClick={onClose}>Cancel</button>
          <button type="submit" className="primary" disabled={to === NEW && !name.trim()}>Move</button>
        </div>
      </form>
    </Modal>
  );
}
