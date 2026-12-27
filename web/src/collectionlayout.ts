// How the signed-in user arranges their collections list: groups, order and
// what is hidden (TC-0230). Pure functions over a tree; App.tsx owns the
// state and the saving. The layout is the user's own, never a property of a
// collection.
import type { Collection, LayoutEntry } from "./api";

export interface CollNode {
  kind: "collection";
  id: string;
  collection: Collection;
  hidden: boolean;
}
export interface GroupNode {
  kind: "group";
  id: string;
  name: string;
  hidden: boolean;
  collapsed: boolean;
  children: CollNode[];
}
export type LayoutNode = CollNode | GroupNode;
export type LayoutTree = LayoutNode[];
export type LayoutEdit = (tree: LayoutTree) => LayoutTree;

// Where a drop or a move lands: in `parent` ("" = the top level), before
// the node `before`, or last when that is null.
export interface Spot {
  parent: string;
  before: string | null;
}

// A group id is minted here. Not crypto.randomUUID: that needs a secure
// context, and a LAN server is plain http.
export function newGroupId(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(12)), (b) =>
    b.toString(16).padStart(2, "0")
  ).join("");
}

// buildTree joins the stored layout to the live list. A collection with no
// entry (new, or newly shared) goes last, in the server's order: by name.
export function buildTree(entries: LayoutEntry[], collections: Collection[]): LayoutTree {
  const byId = new Map(collections.map((c) => [c.id, c]));
  const groups = new Map<string, GroupNode>();
  for (const e of entries) {
    if (e.kind === "group") {
      groups.set(e.id, {
        kind: "group",
        id: e.id,
        name: e.name ?? "",
        hidden: !!e.hidden,
        collapsed: !!e.collapsed,
        children: [],
      });
    }
  }
  const top: LayoutTree = [];
  for (const e of entries) {
    if (e.kind === "group") {
      top.push(groups.get(e.id)!);
      continue;
    }
    const collection = byId.get(e.id);
    if (!collection) continue;
    byId.delete(e.id);
    const node: CollNode = { kind: "collection", id: e.id, collection, hidden: !!e.hidden };
    (groups.get(e.parent_id ?? "")?.children ?? top).push(node);
  }
  for (const c of byId.values()) {
    top.push({ kind: "collection", id: c.id, collection: c, hidden: false });
  }
  return top;
}

export function toEntries(tree: LayoutTree): LayoutEntry[] {
  return tree.flatMap((n): LayoutEntry[] =>
    n.kind === "group"
      ? [
          { id: n.id, kind: "group", name: n.name, hidden: n.hidden, collapsed: n.collapsed },
          ...n.children.map((c): LayoutEntry => ({
            id: c.id,
            kind: "collection",
            parent_id: n.id,
            hidden: c.hidden,
          })),
        ]
      : [{ id: n.id, kind: "collection", hidden: n.hidden }]
  );
}

// visibleTree is what the sidebar shows: nothing hidden, and no group with
// nothing left in it.
export function visibleTree(tree: LayoutTree): LayoutTree {
  return tree.flatMap((n): LayoutTree => {
    if (n.hidden) return [];
    if (n.kind === "collection") return [n];
    const children = n.children.filter((c) => !c.hidden);
    return children.length ? [{ ...n, children }] : [];
  });
}

// siblings lists the nodes beside `id`, and the group they are in.
export function siblings(tree: LayoutTree, id: string): { parent: string; nodes: LayoutNode[] } {
  for (const n of tree) {
    if (n.kind === "group" && n.children.some((c) => c.id === id)) {
      return { parent: n.id, nodes: n.children };
    }
  }
  return { parent: "", nodes: tree };
}

// moveNodes takes `ids` out and puts them back at `to`, in the order they
// were shown. A group only ever lands at the top level; anything that no
// longer exists is ignored, since another tab may have changed the layout.
export function moveNodes(ids: string[], to: Spot): LayoutEdit {
  return (tree) => {
    const target = tree.find((n) => n.kind === "group" && n.id === to.parent);
    if (to.parent && !target) return tree;
    const want = new Set(ids);
    if (to.parent) {
      for (const n of tree) if (n.kind === "group") want.delete(n.id);
    }
    if (want.size === 0) return tree;

    // The first node from the drop point on that is not itself moving.
    const list: LayoutNode[] = target?.kind === "group" ? target.children : tree;
    let at = to.before === null ? list.length : list.findIndex((n) => n.id === to.before);
    if (at < 0) at = list.length;
    while (at < list.length && want.has(list[at].id)) at++;
    const anchor = list[at]?.id;

    const taken: LayoutNode[] = [];
    const keep = (n: LayoutNode) => {
      if (!want.has(n.id)) return true;
      taken.push(n);
      return false;
    };
    const out: LayoutTree = tree.filter(keep).map((n) =>
      n.kind === "group" ? { ...n, children: n.children.filter(keep) } : n
    );
    const insert = <T extends LayoutNode>(nodes: T[], add: T[]): T[] => {
      const i = anchor === undefined ? -1 : nodes.findIndex((n) => n.id === anchor);
      return i < 0 ? [...nodes, ...add] : [...nodes.slice(0, i), ...add, ...nodes.slice(i)];
    };
    // Back into the order they were shown in, wherever each came from.
    const order = tree.flatMap((n) => (n.kind === "group" ? [n.id, ...n.children.map((c) => c.id)] : [n.id]));
    taken.sort((a, b) => order.indexOf(a.id) - order.indexOf(b.id));
    if (!to.parent) return insert(out, taken);
    return out.map((n) =>
      n.kind === "group" && n.id === to.parent
        ? { ...n, children: insert(n.children, taken as CollNode[]) }
        : n
    );
  };
}

// nudge moves one node up or down among its siblings; null at the end.
export function nudge(tree: LayoutTree, id: string, by: -1 | 1): LayoutEdit | null {
  const { parent, nodes } = siblings(tree, id);
  const i = nodes.findIndex((n) => n.id === id);
  if (i < 0 || i + by < 0 || i + by >= nodes.length) return null;
  const before = by < 0 ? nodes[i - 1].id : nodes[i + 2]?.id ?? null;
  return moveNodes([id], { parent, before });
}

export function patchNode(
  id: string,
  patch: { hidden?: boolean; collapsed?: boolean; name?: string }
): LayoutEdit {
  return (tree) =>
    tree.map((n): LayoutNode => {
      if (n.kind === "collection") {
        return n.id === id ? { ...n, hidden: patch.hidden ?? n.hidden } : n;
      }
      if (n.id === id) return { ...n, ...patch };
      return {
        ...n,
        children: n.children.map((c) =>
          c.id === id ? { ...c, hidden: patch.hidden ?? c.hidden } : c
        ),
      };
    });
}

// addGroup puts a new group first, where it can be seen, and moves `ids`
// into it.
export function addGroup(id: string, name: string, ids: string[] = []): LayoutEdit {
  return (tree) => {
    const group: GroupNode = {
      kind: "group", id, name, hidden: false, collapsed: false, children: [],
    };
    return moveNodes(ids, { parent: id, before: null })([group, ...tree]);
  };
}

// removeGroup deletes a group only: its collections take its place at the
// top level.
export function removeGroup(id: string): LayoutEdit {
  return (tree) =>
    tree.flatMap((n): LayoutTree => (n.kind === "group" && n.id === id ? n.children : [n]));
}

// sortByName puts groups first, then collections, each by name.
export const sortByName: LayoutEdit = (tree) => {
  const label = (n: LayoutNode) => (n.kind === "group" ? n.name : n.collection.name);
  const cmp = (a: LayoutNode, b: LayoutNode) =>
    Number(b.kind === "group") - Number(a.kind === "group") ||
    label(a).localeCompare(label(b), undefined, { numeric: true, sensitivity: "base" });
  return tree
    .map((n): LayoutNode =>
      n.kind === "group" ? { ...n, children: [...n.children].sort(cmp) } : n
    )
    .sort(cmp);
};
