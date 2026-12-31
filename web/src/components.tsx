import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  BatchItem,
  Collection,
  formatBitrate,
  formatDuration,
  formatSize,
  hasNoPicture,
  Library,
  MediaFile,
  noVideoStream,
  SearchParams,
  SessionInfo,
  TreeNode,
  mediaVersion,
} from "./api";
import { CollNode, LayoutEdit, LayoutTree, patchNode, visibleTree } from "./collectionlayout";
import { dupHash, DupMode, DupNoun, hasActiveQuery } from "./routes";
import { ALBUM_ART_HASH, formatCount } from "./artworklookup";
import { useArtworkFeature, useArtworkReviewCount } from "./artworklookupdialog";
import { probeBusy, useBusyRetry, withRetry } from "./busyretry";
import { MapSearch } from "./map";
import { PasswordField } from "./passwordfield";
// The type-only edge back to this file keeps the import acyclic at runtime.
import { RangeSelect, SEL_ID_ATTR, useRangeSelect } from "./rangeselect";
import {
  hoverPreviewFrameCount,
  hoverPreviewIntervalMs,
  HOVER_DWELL_MS,
  prefersReducedMotion,
} from "./hoverpreview";

// MenuButton is a "⋯" trigger with a dropdown of actions. It closes on an
// outside click, on Escape, and after any item is chosen.
//
// InfoTip is an ⓘ beside a setting that opens its explanation in a small
// bubble, so a form shows its controls rather than paragraphs about them.
// It opens on a click or tap, not on hover: a `title` or hover tooltip never
// appears on a touch screen. An outside press or Escape closes it, as with
// MenuButton. type="button" because it sits inside forms it must not submit.
export function InfoTip({ label, children }: { label: string; children: React.ReactNode }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLSpanElement>(null);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: PointerEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    window.addEventListener("pointerdown", onDown);
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("pointerdown", onDown);
      window.removeEventListener("keydown", onKey);
    };
  }, [open]);

  return (
    <span className="info-tip" ref={ref}>
      <button
        type="button"
        className="info-tip-trigger"
        aria-label={`About ${label}`}
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        ⓘ
      </button>
      {open && (
        <span className="info-tip-pop" role="note">
          {children}
        </span>
      )}
    </span>
  );
}

// MenuBarContext is how the menus inside one MenuBar share a single open
// panel, so moving from File to Edit swaps menus instead of stacking two.
// Outside a MenuBar each MenuButton keeps its own open state, as before.
const MenuBarContext = createContext<{
  openId: string | null;
  setOpenId: (id: string | null) => void;
} | null>(null);

// MenuBar groups text menus the way a desktop menu bar does: once one is
// open, hovering a sibling trigger or pressing ←/→ moves to it. Only one
// panel is open at a time.
export function MenuBar({
  label,
  className,
  children,
}: {
  label: string;
  className?: string;
  children: React.ReactNode;
}) {
  const [openId, setOpenId] = useState<string | null>(null);
  const ctx = useMemo(() => ({ openId, setOpenId }), [openId]);
  const ref = useRef<HTMLDivElement>(null);
  const onKeyDown = (e: React.KeyboardEvent) => {
    if (openId === null || (e.key !== "ArrowLeft" && e.key !== "ArrowRight")) return;
    // The menu owns the arrows while it is open: without this the player
    // behind it would seek ±20s on the same press.
    e.preventDefault();
    e.stopPropagation();
    const triggers = Array.from(
      ref.current?.querySelectorAll<HTMLButtonElement>("[data-menu-id]") ?? []
    );
    if (triggers.length === 0) return;
    const at = triggers.findIndex((t) => t.dataset.menuId === openId);
    const step = e.key === "ArrowRight" ? 1 : -1;
    const next = triggers[(at + step + triggers.length) % triggers.length];
    setOpenId(next.dataset.menuId ?? null);
  };
  return (
    <MenuBarContext.Provider value={ctx}>
      <div
        className={joinClass("menubar", className)}
        role="menubar"
        aria-label={label}
        ref={ref}
        onKeyDown={onKeyDown}
      >
        {children}
      </div>
    </MenuBarContext.Provider>
  );
}

// Note the containing element must be `position: relative` (the panel is
// absolutely positioned against it) and must not clip overflow — a menu
// inside a `table.files` cell needs that cell's `overflow: hidden` lifted,
// or the panel is invisible.
//
// `text` makes it a labelled menu (the label plus a ▾) instead of a bare
// glyph; inside a MenuBar it also names the menu for ←/→ navigation.
export function MenuButton({
  label = "More actions",
  icon = "⋯",
  text,
  triggerClass,
  children,
}: {
  label?: string;
  // The glyph on the trigger, with a class to style it by. The play
  // control is the same dropdown wearing a ▶ instead of a ⋯.
  icon?: React.ReactNode;
  text?: string;
  triggerClass?: string;
  children: (close: () => void) => React.ReactNode;
}) {
  const bar = useContext(MenuBarContext);
  const id = text ?? label;
  const [ownOpen, setOwnOpen] = useState(false);
  const open = bar ? bar.openId === id : ownOpen;
  const setOpen = useCallback(
    (v: boolean) => {
      if (bar) bar.setOpenId(v ? id : null);
      else setOwnOpen(v);
    },
    [bar, id]
  );
  const ref = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);

  const items = () =>
    Array.from(
      panelRef.current?.querySelectorAll<HTMLButtonElement>(
        '[role="menuitem"]:not(:disabled)'
      ) ?? []
    );

  // Focus the first item on opening so the arrows work straight away; a
  // mouse user sees no ring, because :focus-visible follows the last input
  // device.
  useEffect(() => {
    if (open) items()[0]?.focus();
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    window.addEventListener("mousedown", onDown);
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("mousedown", onDown);
      window.removeEventListener("keydown", onKey);
    };
  }, [open, setOpen]);

  // Keys pressed inside the open panel belong to it. Stopping them here
  // keeps the page's window-level bindings (rating digits, seek arrows,
  // Space to play) from firing underneath the menu.
  const onPanelKey = (e: React.KeyboardEvent) => {
    const list = items();
    const at = list.indexOf(document.activeElement as HTMLButtonElement);
    let to = -1;
    if (e.key === "ArrowDown") to = (at + 1) % list.length;
    else if (e.key === "ArrowUp") to = (at - 1 + list.length) % list.length;
    else if (e.key === "Home") to = 0;
    else if (e.key === "End") to = list.length - 1;
    else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      setOpen(false);
      triggerRef.current?.focus();
      return;
    }
    // ←/→ bubble on to the MenuBar, which switches menus.
    if (bar && (e.key === "ArrowLeft" || e.key === "ArrowRight")) return;
    e.stopPropagation();
    if (to >= 0 && list.length > 0) {
      e.preventDefault();
      list[to].focus();
    }
  };

  return (
    <div className="menu-wrap" ref={ref}>
      <button
        ref={triggerRef}
        className={joinClass("menu-trigger", text ? "text" : undefined, triggerClass)}
        aria-label={text ? undefined : label}
        aria-haspopup="menu"
        aria-expanded={open}
        data-menu-id={bar ? id : undefined}
        onClick={() => setOpen(!open)}
        onMouseEnter={() => {
          // Desktop menu-bar behaviour: with one menu open, pointing at a
          // neighbour opens that one instead.
          if (bar && bar.openId !== null && bar.openId !== id) setOpen(true);
        }}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown" && !open) {
            e.preventDefault();
            e.stopPropagation();
            setOpen(true);
          }
        }}
      >
        {text ? (
          <>
            {text}
            <span className="menu-caret" aria-hidden="true">▾</span>
          </>
        ) : (
          icon
        )}
      </button>
      {open && (
        <div className="menu" role="menu" aria-label={text ?? label} ref={panelRef} onKeyDown={onPanelKey}>
          {children(() => setOpen(false))}
        </div>
      )}
    </div>
  );
}

// MenuItem is one row of a MenuButton dropdown. The description renders
// under the label so the difference between similar actions (the scan
// tiers) is readable without hovering — `title` tooltips are invisible on
// touch and unannounced by screen readers. `shortcut` shows the key that
// does the same thing, so the menu teaches the keyboard.
export function MenuItem({
  label,
  description,
  disabled,
  danger,
  shortcut,
  onClick,
}: {
  label: string;
  description?: string;
  disabled?: boolean;
  danger?: boolean;
  shortcut?: string;
  onClick: () => void;
}) {
  return (
    <button
      className={danger ? "menu-item danger" : "menu-item"}
      role="menuitem"
      disabled={disabled}
      onClick={onClick}
      aria-keyshortcuts={shortcut}
    >
      {shortcut ? (
        <span className="menu-item-row">
          <span className="menu-item-label">{label}</span>
          <kbd className="menu-item-key">{shortcut}</kbd>
        </span>
      ) : (
        <span className="menu-item-label">{label}</span>
      )}
      {description && <span className="menu-item-desc">{description}</span>}
    </button>
  );
}

// MenuSeparator and MenuHeading divide a long menu into groups without a
// cascading submenu.
export function MenuSeparator() {
  return <div className="menu-sep" role="separator" />;
}

export function MenuHeading({ children }: { children: React.ReactNode }) {
  return (
    <div className="menu-heading" role="presentation">
      {children}
    </div>
  );
}

// MenuNote is a line of plain text inside a menu: the one reason that
// several disabled items share, said once instead of under every item.
export function MenuNote({ children }: { children: React.ReactNode }) {
  return (
    <div className="menu-note" role="note">
      {children}
    </div>
  );
}

// Modal is the shared dialog shell (overlay + header + Escape/× close).
// wide opts into the roomier .modal-wide box, for dialogs whose content
// needs the space (the map).
export function Modal({
  title,
  onClose,
  wide,
  children,
}: {
  title: string;
  onClose: () => void;
  wide?: boolean;
  children: React.ReactNode;
}) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);
  return (
    <div className="modal-overlay" onClick={onClose}>
      <div
        className={wide ? "modal modal-wide" : "modal"}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <span className="modal-title">{title}</span>
          <div className="modal-actions">
            <button className="modal-close" onClick={onClose} aria-label="Close">
              ×
            </button>
          </div>
        </div>
        {children}
      </div>
    </div>
  );
}

export function Stars({ file }: { file: Pick<MediaFile, "rating"> }) {
  if (file.rating === undefined) return <span className="path-dim">–</span>;
  return (
    <span className="stars" title={`${file.rating}★`}>
      {"★".repeat(file.rating)}
      <span className="off">{"★".repeat(5 - file.rating)}</span>
    </span>
  );
}

// StarPicker is a 0-5 star selector: click a star to set that rating,
// click the current rating (or "clear") to remove it. Shared by the
// single-file and bulk edit forms.
export function StarPicker({ value, onChange }: { value: number; onChange: (n: number) => void }) {
  return (
    <span className="star-picker">
      {[1, 2, 3, 4, 5].map((n) => (
        <button
          type="button"
          key={n}
          className={n <= value ? "on" : "off"}
          onClick={() => onChange(n === value ? 0 : n)}
          aria-label={`${n} star${n > 1 ? "s" : ""}`}
        >
          ★
        </button>
      ))}
      {value > 0 && (
        <button type="button" className="star-clear" onClick={() => onChange(0)}>
          clear
        </button>
      )}
    </span>
  );
}

export function Login({
  onSuccess,
  notice,
  initialUsername,
}: {
  onSuccess: (s: SessionInfo) => void;
  // A message shown above the form, e.g. why the page changed under the user.
  notice?: string;
  initialUsername?: string;
}) {
  const [username, setUsername] = useState(initialUsername ?? "");
  const [password, setPassword] = useState("");
  const [token, setToken] = useState("");
  const [useToken, setUseToken] = useState(false);
  const [error, setError] = useState("");
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      onSuccess(
        await api.login(useToken ? { token } : { username, password })
      );
    } catch {
      setError(useToken ? "Invalid token" : "Invalid username or password");
    }
  };
  return (
    <form className="login" onSubmit={submit}>
      <h1>Tidecomb Media Server</h1>
      {notice && <div className="notice">{notice}</div>}
      {useToken ? (
        <PasswordField
          placeholder="Access token"
          value={token}
          autoFocus
          onChange={(e) => setToken(e.target.value)}
        />
      ) : (
        <>
          <input
            placeholder="Username"
            value={username}
            autoFocus={!initialUsername}
            autoCapitalize="none"
            onChange={(e) => setUsername(e.target.value)}
          />
          <PasswordField
            placeholder="Password"
            autoFocus={!!initialUsername}
            autoComplete="current-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
        </>
      )}
      {error && <div className="error">{error}</div>}
      <button className="primary" type="submit">
        Sign in
      </button>
      <a
        className="alt-login"
        onClick={() => {
          setUseToken(!useToken);
          setError("");
        }}
      >
        {useToken ? "Sign in with username instead" : "Sign in with an API token"}
      </a>
    </form>
  );
}

// TreeState is the lazily-loaded sidebar tree expansion state. It lives
// in App (via useTreeState) rather than inside Sidebar so it survives the
// Sidebar unmounting when the file-detail route takes over — otherwise
// the tree collapses on every "Back to results". Dir maps are keyed by
// treeKey(library, path) since paths are library-relative.
export interface TreeState {
  roots: Record<string, TreeNode[]>;
  libOpen: Record<string, boolean>;
  dirOpen: Record<string, boolean>;
  dirChildren: Record<string, TreeNode[]>;
  toggleLib: (libId: string) => void;
  toggleDir: (libId: string, path: string) => void;
  // refreshLibrary re-reads a library's tree after its files move on disk
  // (e.g. an organize): open levels are refetched in place so new folders
  // appear without re-expanding; closed levels are dropped so they reload
  // lazily. Cost scales with what's expanded, not the whole tree.
  refreshLibrary: (libId: string) => void;
}

const treeKey = (libId: string, path: string) => `${libId}\n${path}`;

export function useTreeState(): TreeState {
  const [roots, setRoots] = useState<Record<string, TreeNode[]>>({});
  const [libOpen, setLibOpen] = useState<Record<string, boolean>>({});
  const [dirOpen, setDirOpen] = useState<Record<string, boolean>>({});
  const [dirChildren, setDirChildren] = useState<Record<string, TreeNode[]>>({});

  const toggleLib = (libId: string) => {
    const open = !libOpen[libId];
    setLibOpen((prev) => ({ ...prev, [libId]: open }));
    if (open && !roots[libId]) {
      api.tree(libId).catch(() => []).then((nodes) =>
        setRoots((prev) => ({ ...prev, [libId]: nodes }))
      );
    }
  };

  const toggleDir = (libId: string, path: string) => {
    const key = treeKey(libId, path);
    const open = !dirOpen[key];
    setDirOpen((prev) => ({ ...prev, [key]: open }));
    if (open && dirChildren[key] === undefined) {
      api.tree(libId, path).catch(() => []).then((nodes) =>
        setDirChildren((prev) => ({ ...prev, [key]: nodes }))
      );
    }
  };

  const refreshLibrary = (libId: string) => {
    const prefix = libId + "\n";
    // Re-fetch the currently-open levels in place (fetches stay outside the
    // state updaters so the updaters remain pure).
    if (libOpen[libId]) {
      api.tree(libId).catch(() => []).then((nodes) =>
        setRoots((prev) => ({ ...prev, [libId]: nodes }))
      );
    }
    for (const key of Object.keys(dirOpen)) {
      if (dirOpen[key] && key.startsWith(prefix)) {
        const path = key.slice(prefix.length);
        api.tree(libId, path).catch(() => []).then((nodes) =>
          setDirChildren((prev) => ({ ...prev, [key]: nodes }))
        );
      }
    }
    // Drop caches for closed levels so they reload fresh on the next expand.
    if (!libOpen[libId]) {
      setRoots((prev) => {
        if (prev[libId] === undefined) return prev;
        const next = { ...prev };
        delete next[libId];
        return next;
      });
    }
    setDirChildren((prev) => {
      let changed = false;
      const next = { ...prev };
      for (const key of Object.keys(prev)) {
        if (key.startsWith(prefix) && !dirOpen[key]) {
          delete next[key];
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  };

  return { roots, libOpen, dirOpen, dirChildren, toggleLib, toggleDir, refreshLibrary };
}

// TreeDir renders one directory node and lazily loads its children
// (one level per API call) when expanded. Expansion state is owned by
// the shared TreeState so it persists across route changes.
//
// Exported because the move destination picker renders a second tree from
// its own useTreeState() instance — TreeDir reaches for nothing but the
// `tree` it is handed, and its indentation is an inline style, so it drops
// into a modal unchanged.
export function TreeDir({
  library,
  node,
  depth,
  activePrefix,
  tree,
  onSelect,
}: {
  library: string;
  node: TreeNode;
  depth: number;
  activePrefix?: string;
  tree: TreeState;
  onSelect: (path: string) => void;
}) {
  const key = treeKey(library, node.path);
  const open = tree.dirOpen[key];
  const children = tree.dirChildren[key];
  const active = activePrefix === node.path;

  const toggle = (e: React.MouseEvent) => {
    e.stopPropagation();
    tree.toggleDir(library, node.path);
  };

  return (
    <li>
      <span
        className={active ? "dir active" : "dir"}
        style={{ paddingLeft: 10 + depth * 14 }}
        onClick={() => onSelect(node.path)}
      >
        <span className="caret" onClick={node.has_children ? toggle : undefined}>
          {node.has_children ? (open ? "▾" : "▸") : ""}
        </span>
        {node.name}
        {node.files > 0 && <span className="count path-dim">{node.files}</span>}
      </span>
      {open && children && (
        <ul className="tree">
          {children.map((c) => (
            <TreeDir
              key={c.path}
              library={library}
              node={c}
              depth={depth + 1}
              activePrefix={activePrefix}
              tree={tree}
              onSelect={onSelect}
            />
          ))}
        </ul>
      )}
    </li>
  );
}

// SidebarSection is a top-level collapsible group header (Libraries,
// Collections). rightAction renders an optional right-aligned control
// (e.g. the Collections "＋ New") without toggling the section.
function SidebarSection({
  title,
  open,
  onToggle,
  rightAction,
  children,
}: {
  title: string;
  open: boolean;
  onToggle: () => void;
  rightAction?: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <div className="nav-section">
      <div className="nav-section-head" onClick={onToggle}>
        <span className="caret">{open ? "▾" : "▸"}</span>
        <span className="nav-section-title">{title}</span>
        {rightAction && (
          <span className="nav-section-action" onClick={(e) => e.stopPropagation()}>
            {rightAction}
          </span>
        )}
      </div>
      {open && children}
    </div>
  );
}

export function Sidebar({
  libs,
  params,
  tree,
  onBrowse,
  collections,
  onEditLayout,
  activeCollectionId,
  onOpenCollection,
  canManageLibraries,
  activeTool,
  albumArt,
}: {
  libs: Library[];
  params: SearchParams;
  tree: TreeState;
  // library "" is the cross-library scope, not a missing argument — see
  // the "All libraries" row below.
  onBrowse: (library: string, prefix: string) => void;
  // Arranged as the user arranged them; what they hid is left out here.
  collections: LayoutTree;
  onEditLayout: (edit: LayoutEdit) => void;
  activeCollectionId?: string;
  onOpenCollection: (id: string) => void;
  canManageLibraries: boolean;
  // The duplicate finder on screen, if any — highlights its entry, and
  // keeps the chosen kind when switching between Identical and Similar.
  activeTool?: { mode: DupMode; noun: DupNoun };
  // Tools › Album art (TC-0228): `show` when the caller can write at least
  // one library (the entry then appears whenever the server has the
  // feature, on or off: it is how anyone finds it); `active` on its page.
  albumArt?: { show: boolean; active?: boolean };
}) {
  const [libsOpen, setLibsOpen] = useState(true);
  const artFeature = useArtworkFeature(!!albumArt?.show);
  // The to-review count: hidden at 0 and while off, re-read on mount and
  // when a run or a decision changes the results; never polled.
  const artCount = formatCount(useArtworkReviewCount(!!artFeature?.enabled));
  const [collsOpen, setCollsOpen] = useState(true);
  const [toolsOpen, setToolsOpen] = useState(true);
  const toolNoun = activeTool?.noun ?? "images";
  const shown = visibleTree(collections);
  const collectionItem = ({ collection: c }: CollNode) => (
    <li key={c.id}>
      <span
        className={c.id === activeCollectionId ? "dir active" : "dir"}
        onClick={() => onOpenCollection(c.id)}
        title={
          c.membership === "dynamic"
            ? `saved search · ${c.type} · members follow the criteria`
            : `${c.type}${c.ordered ? " · ordered" : ""}`
        }
      >
        {/* A saved search is badged rather than filed under a section of its
            own: it is the same object with the same sharing, syncing and
            playback, so splitting the list would imply a difference that is
            not there. Its count is deliberately not shown — for a dynamic
            collection that number is a live query per row. */}
        {c.membership === "dynamic" && <span className="coll-badge">🔍 </span>}
        {c.name}
        {c.membership !== "dynamic" && <span className="count path-dim">{c.item_count}</span>}
      </span>
    </li>
  );
  const toggle = (lib: Library) => {
    tree.toggleLib(lib.id);
    onBrowse(lib.id, "");
  };

  return (
    <div className="sidebar">
      <SidebarSection
        title="Libraries"
        open={libsOpen}
        onToggle={() => setLibsOpen((o) => !o)}
        rightAction={
          canManageLibraries ? (
            <a
              className="nav-add nav-gear"
              href="#/settings/libraries"
              title="Library settings"
            >
              ⚙
            </a>
          ) : undefined
        }
      >
        {/* The top level. Selecting it clears the library scope, which is
            what makes a cross-library search reachable without hand-editing
            the URL — the server has always accepted an unscoped search.
            It sits above the list rather than beside a "Home" button so the
            scope model reads off the sidebar: this row, or one library. */}
        <div
          className={!params.library ? "lib active" : "lib"}
          onClick={() => onBrowse("", "")}
          title="Search every library you can read"
        >
          <span className="lib-all-icon">⌂</span>
          All libraries
          <span className="meta">
            {libs.reduce((n, l) => n + l.file_count, 0)} ·{" "}
            {formatSize(libs.reduce((n, l) => n + l.total_size, 0))}
          </span>
        </div>
        {libs.map((lib) => {
          // A library with folders hidden (Settings > Libraries > this
          // library) is still a selectable scope, it just has nothing to
          // expand — no arrow, no tree fetch. That last part matters at
          // scale: `toggle` is what calls tree.toggleLib, so a library never
          // clicked open here never issues the /tree request at all, rather
          // than fetching a large folder list nobody will see.
          const browsable = lib.folder_browsing !== "off";
          return (
            <div key={lib.id}>
              <div
                className={lib.mounted ? "lib" : "lib unmounted"}
                onClick={() => (browsable ? toggle(lib) : onBrowse(lib.id, ""))}
                title={lib.mounted ? lib.path : `${lib.path} (offline — searchable read-only)`}
              >
                {browsable && <span>{tree.libOpen[lib.id] ? "▾" : "▸"}</span>}
                {lib.name}
                {!lib.mounted && (
                  <span className="offline-badge" title="Offline — not mounted; searchable read-only">
                    ⚠ offline
                  </span>
                )}
                <span className="meta">
                  {lib.file_count} · {formatSize(lib.total_size)}
                </span>
              </div>
              {browsable && tree.libOpen[lib.id] && tree.roots[lib.id] && (
                <ul className="tree">
                  {tree.roots[lib.id].map((c) => (
                    <TreeDir
                      key={c.path}
                      library={lib.id}
                      node={c}
                      depth={0}
                      activePrefix={params.library === lib.id ? params.path_prefix : undefined}
                      tree={tree}
                      onSelect={(p) => onBrowse(lib.id, p)}
                    />
                  ))}
                </ul>
              )}
            </div>
          );
        })}
      </SidebarSection>

      <SidebarSection
        title="Collections"
        open={collsOpen}
        onToggle={() => setCollsOpen((o) => !o)}
        rightAction={
          // The gear replaces the old "+ New collection" button — creating
          // one is still one click away, just moved onto the management
          // page itself (not prominent there, per the plan: it's the
          // secondary path, since AddToCollectionModal's inline create is
          // the primary one). Mirrors the Libraries section's own gear
          // above exactly.
          <a className="nav-add nav-gear" href="#/settings/collections" title="Collection settings">
            ⚙
          </a>
        }
      >
        {collections.length === 0 ? (
          <div className="nav-empty">No collections yet.</div>
        ) : shown.length === 0 ? (
          <div className="nav-empty">All hidden. Use ⚙ to show them.</div>
        ) : (
          <ul className="tree">
            {shown.map((n) =>
              n.kind === "collection" ? (
                collectionItem(n)
              ) : (
                <li key={n.id}>
                  <span
                    className="dir"
                    role="button"
                    aria-expanded={!n.collapsed}
                    onClick={() => onEditLayout(patchNode(n.id, { collapsed: !n.collapsed }))}
                  >
                    <span className="caret">{n.collapsed ? "▸" : "▾"}</span> {n.name}
                  </span>
                  {!n.collapsed && (
                    <ul className="tree coll-group">{n.children.map(collectionItem)}</ul>
                  )}
                </li>
              )
            )}
          </ul>
        )}
      </SidebarSection>

      <SidebarSection
        title="TOOLS"
        open={toolsOpen}
        onToggle={() => setToolsOpen((o) => !o)}
      >
        {/* One entry with the two finders nested under it, indented the
            way the folder tree indents a child. The kind is a control on
            the page, not six leaves here. */}
        <ul className="tree">
          <li>
            <a className="dir" href={dupHash(activeTool?.mode ?? "identical", toolNoun)}>
              Find duplicates
            </a>
            <ul className="tree">
              {(["identical", "similar"] as const).map((mode) => (
                <li key={mode}>
                  <a
                    className={activeTool?.mode === mode ? "dir active" : "dir"}
                    style={{ paddingLeft: 24 }}
                    href={dupHash(mode, toolNoun)}
                  >
                    {mode === "identical" ? "Identical" : "Similar"}
                  </a>
                </li>
              ))}
            </ul>
          </li>
          {artFeature && (
            <li>
              <a
                className={albumArt?.active ? "dir active" : "dir"}
                href={ALBUM_ART_HASH}
                title={
                  artFeature.enabled
                    ? "Artwork found online, waiting for a decision"
                    : "Online artwork lookup (off)"
                }
              >
                Album art
                {artCount && (
                  <span className="count path-dim" aria-label={`${artCount} to review`}>
                    {artCount}
                  </span>
                )}
              </a>
            </li>
          )}
        </ul>
      </SidebarSection>
    </div>
  );
}

// relPath shortens a file's library-relative path for display under a
// browsed folder: strip the active prefix (and its trailing slash) so the
// Path column shows only the path relative to the current directory.
export function relPath(path: string, prefix?: string): string {
  if (prefix && path.startsWith(prefix)) {
    const rest = path.slice(prefix.length).replace(/^\//, "");
    if (rest) return rest;
  }
  return path;
}

// Breadcrumbs names the browsed directory as a clickable trail: the
// library name followed by each path segment. Clicking a crumb navigates
// to that ancestor (the library-name crumb -> the whole library).
export function Breadcrumbs({
  libName,
  prefix,
  onNavigate,
}: {
  libName: string;
  prefix?: string;
  onNavigate: (prefix: string) => void;
}) {
  const segs = (prefix ?? "").split("/").filter(Boolean);
  return (
    <nav className="breadcrumbs">
      <span className="crumb" onClick={() => onNavigate("")}>
        {libName}
      </span>
      {segs.map((seg, i) => {
        const p = segs.slice(0, i + 1).join("/");
        const last = i === segs.length - 1;
        return (
          <span key={p}>
            <span className="crumb-sep">/</span>
            <span
              className={last ? "crumb current" : "crumb"}
              onClick={last ? undefined : () => onNavigate(p)}
            >
              {seg}
            </span>
          </span>
        );
      })}
    </nav>
  );
}

// MISSING_CHIPS are the "needs <field>" cleanup filters. They live in
// the advanced panel rather than the main bar: they are used for tagging
// passes, not for everyday browsing, so they should not occupy the most
// prominent slot in the bar.
const MISSING_CHIPS: [string, string][] = [
  ["rating", "needs rating"],
  ["genre", "needs genre"],
  ["title", "needs title"],
  ["artist", "needs artist"],
  ["date", "needs date"],
  ["keywords", "needs keywords"],
  // "location", not "gps": the wire name is gps (search.MissingFields), but
  // the word on screen everywhere else — the detail view's row, the map
  // button — is Location, and a filter that finds photos to geotag should
  // match it. This one is less of a tagging-pass filter than the others: it
  // is how you find the photos an old camera never geotagged, which is the
  // whole of the geo-fill workflow.
  ["gps", "needs location"],
  // Meaningful for video/audio only — a photo always matches it (no
  // embedded-thumbnail concept), same as "gps" always matching a kind
  // that never carries one. Finds candidates for the thumbnail-picker
  // feature without requiring the opt-in auto-embed library setting.
  ["cover", "needs thumbnail"],
];

// HAS_CHIPS are the presence-only structural filters — does a file carry
// a chapter list or a subtitle track at all, never what either says.
// Styled and placed the same way as MISSING_CHIPS (a toggle chip showing
// its own on/off state, at the bottom of the advanced panel): the panel
// has no checkbox anywhere, and going through the generic ADVANCED_KEYS
// chip-echo instead would literally print "has chapters: true" for a
// boolean. Low priority by design — see toggleHas.
const HAS_CHIPS: [keyof SearchParams, string][] = [
  ["has_chapters", "has chapters"],
  ["has_subtitles", "has subtitles"],
];

// missingLabel is the chip text for an active cleanup filter. It reads from
// MISSING_CHIPS rather than interpolating the raw key, so a wire name that is
// not the word users see ("gps") cannot leak onto the chip — and there is no
// second list to keep in step.
function missingLabel(field: string): string {
  return MISSING_CHIPS.find(([k]) => k === field)?.[1] ?? `needs ${field}`;
}

// ADVANCED_TEXT are the substring/exact text filters behind "More
// filters". path and album_artist are included because both are real API
// params that previously counted toward the filter badge while having no
// control at all — the badge could show a count the user could not see
// or clear except via Reset.
const ADVANCED_TEXT: [keyof SearchParams, string][] = [
  ["genre", "Genre"],
  ["album", "Album"],
  ["album_artist", "Album artist"],
  ["artist", "Artist"],
  ["comment", "Comment"],
  ["keyword", "Keyword"],
  ["codec", "Codec"],
  ["path", "Path"],
];

// ADVANCED_KEYS are the filters whose value is not visible anywhere in
// the main bar, so each active one gets a removable chip. Rating, the
// date range and the map area are deliberately excluded: they have their
// own always-visible controls, and a chip would just duplicate them.
const ADVANCED_KEYS: (keyof SearchParams)[] = [
  "genre", "album", "album_artist", "artist", "comment", "keyword", "codec", "path",
];

// activeFilterCount counts what "More filters" hides — the advanced text
// filters plus the missing-field chips. Filters with their own control in
// the bar (rating, dates, map area) are excluded: the badge exists to
// reveal what you cannot otherwise see. The browsed library/path and the
// text query are cleared by other UI and never counted.
function activeFilterCount(p: SearchParams): number {
  const missing = (p.missing ?? "").split(",").filter(Boolean).length;
  // The duration filter lives in the advanced panel but has its own control
  // (no chip), so count it directly to reveal it in the badge.
  const duration = p.min_duration || p.max_duration ? 1 : 0;
  const has = HAS_CHIPS.filter(([k]) => p[k]).length;
  return ADVANCED_KEYS.filter((k) => p[k]).length + missing + duration + has;
}

// Duration is stored in the URL/params as a bound in SECONDS, but entered as
// an integer plus a unit. These convert between the two. The display unit on
// load is the largest that divides the stored seconds evenly, so 300 reads
// back as "5 min" rather than "300 sec".
const DURATION_UNITS: [string, number][] = [
  ["sec", 1],
  ["min", 60],
  ["hr", 3600],
];

function secondsToInput(sec: number): { value: string; unit: string } {
  if (!sec || sec <= 0) return { value: "", unit: "sec" };
  for (const [unit, mult] of [...DURATION_UNITS].reverse()) {
    if (sec % mult === 0) return { value: String(sec / mult), unit };
  }
  return { value: String(sec), unit: "sec" };
}

// DurationFilter is a single "<|> value unit" control for the video/audio
// playback-length filter. It owns local state for the three inputs so the
// operator and unit selections persist while the value box is empty (deriving
// them purely from params would snap them back to defaults before typing). The
// committed value is a single bound in seconds: "<" writes max_duration, ">"
// writes min_duration, and each clears the other.
function DurationFilter({
  params,
  onChange,
}: {
  params: SearchParams;
  onChange: (p: SearchParams) => void;
}) {
  const seconds = Number(params.max_duration ?? params.min_duration ?? "");
  const initial = secondsToInput(seconds);
  const [op, setOp] = useState(params.min_duration ? "gt" : "lt");
  const [value, setValue] = useState(initial.value);
  const [unit, setUnit] = useState(initial.unit);

  // Re-sync from params when they change externally (Reset, a shared URL),
  // not from our own edits — comparing against what we would emit avoids a
  // feedback loop and keeps a half-typed value untouched.
  useEffect(() => {
    setOp(params.min_duration ? "gt" : "lt");
    const next = secondsToInput(seconds);
    setValue(next.value);
    setUnit(next.unit);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [params.min_duration, params.max_duration]);

  const commit = (nextOp: string, nextValue: string, nextUnit: string) => {
    const n = Number(nextValue);
    const mult = DURATION_UNITS.find(([u]) => u === nextUnit)?.[1] ?? 1;
    const rest: SearchParams = { ...params, min_duration: undefined, max_duration: undefined };
    if (Number.isFinite(n) && n > 0) {
      const sec = String(Math.round(n * mult));
      if (nextOp === "gt") rest.min_duration = sec;
      else rest.max_duration = sec;
    }
    onChange(rest);
  };

  return (
    <label className="duration-filter">
      Duration
      <select
        aria-label="Duration comparison"
        value={op}
        onChange={(e) => {
          setOp(e.target.value);
          commit(e.target.value, value, unit);
        }}
      >
        <option value="lt">&lt;</option>
        <option value="gt">&gt;</option>
      </select>
      <input
        type="number"
        min={0}
        step={1}
        size={4}
        aria-label="Duration length"
        value={value}
        onChange={(e) => {
          setValue(e.target.value);
          commit(op, e.target.value, unit);
        }}
      />
      <select
        aria-label="Duration unit"
        value={unit}
        onChange={(e) => {
          setUnit(e.target.value);
          commit(op, value, e.target.value);
        }}
      >
        {DURATION_UNITS.map(([u]) => (
          <option key={u} value={u}>
            {u}
          </option>
        ))}
      </select>
    </label>
  );
}

// searchScopeLabel names what the search box actually covers, which is
// the one thing about a search box that must never be guessed at. Scope is
// the browsed library narrowed to the selected folder, or — at the top
// level, with no library selected — every library the caller can read.
//
// The cross-library case is deliberate now. It used to be unreachable from
// the UI and this label said so; see the dated reversal in
// TC-0004 #2.
function searchScopeLabel(params: SearchParams, libName?: string): string {
  if (!params.library) {
    return params.libraries
      ? `Search ${params.libraries.split(",").length} libraries\u2026`
      : "Search all libraries\u2026";
  }
  if (params.path_prefix) {
    const seg = params.path_prefix.replace(/\/+$/, "").split("/").pop();
    if (seg) return `Search ${seg}\u2026`;
  }
  return `Search ${libName ?? params.library}\u2026`;
}

export function Filters({
  params,
  count,
  hasGeo,
  libName,
  quick,
  onQuick,
  onChange,
  onReset,
  onSaveSearch,
}: {
  params: SearchParams;
  // Undefined on the home screen, where the filter bar is live but no
  // query has been run yet — "0 file(s)" there would read as an empty
  // result rather than as nothing having been asked.
  count?: number;
  // hasGeo is true when the browsed library actually holds geotagged
  // files; the map is a filter over those, so it is pointless without.
  hasGeo: boolean;
  libName?: string;
  // quick is the debounced text-search input, owned by App (it drives
  // params.q on a delay), so the box stays responsive while typing.
  quick: string;
  onQuick: (text: string) => void;
  onChange: (p: SearchParams) => void;
  onReset: () => void;
  // Saves the current filters as a dynamic collection. Omitted where
  // there is nothing to save (a collection view supplies its own
  // criteria), which is why it is optional rather than always rendered
  // and disabled.
  onSaveSearch?: () => void;
}) {
  const [advanced, setAdvanced] = useState(false);
  const [showMap, setShowMap] = useState(false);
  const set = (k: keyof SearchParams, v: string) =>
    onChange({ ...params, [k]: v || undefined });

  const missing = new Set((params.missing ?? "").split(",").filter(Boolean));
  const toggleMissing = (f: string) => {
    const next = new Set(missing);
    next.has(f) ? next.delete(f) : next.add(f);
    set("missing", [...next].join(","));
  };
  const activeCount = activeFilterCount(params);
  const scoped = !!params.library;

  return (
    <div className="filters">
      <div className="filter-row">
        <div className="quick-wrap">
          <input
            className="quick"
            placeholder={searchScopeLabel(params, libName)}
            title={
              "Full-text over title, artist, album, genre, comment, keywords, date and path \u2014 whole words, \"phrases\", -negation" +
              (scoped ? "" : " \u2014 across every library you can read")
            }
            value={quick}
            onChange={(e) => onQuick(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape") onQuick("");
            }}
          />
          {quick && (
            <button
              type="button"
              className="quick-clear"
              aria-label="Clear search"
              onClick={() => onQuick("")}
            >
              ×
            </button>
          )}
        </div>
        <label>
          Rating
          <select value={params.min_rating ?? ""} onChange={(e) => set("min_rating", e.target.value)}>
            <option value="">any</option>
            {[1, 2, 3, 4, 5].map((n) => (
              <option key={n} value={n}>
                {"\u2605".repeat(n)}+
              </option>
            ))}
          </select>
        </label>
        <label className="date-range">
          Date
          <input
            type="date"
            aria-label="Earliest date"
            value={params.date_from ?? ""}
            max={params.date_to || undefined}
            onChange={(e) => set("date_from", e.target.value)}
          />
          <span className="date-sep">–</span>
          <input
            type="date"
            aria-label="Latest date"
            value={params.date_to ?? ""}
            min={params.date_from || undefined}
            onChange={(e) => set("date_to", e.target.value)}
          />
          {(params.date_from || params.date_to) && (
            <button
              type="button"
              className="link-btn"
              title="Clear the date range"
              onClick={() => onChange({ ...params, date_from: undefined, date_to: undefined })}
            >
              ×
            </button>
          )}
        </label>
        {hasGeo && (
          <button
            className={params.bbox ? "primary" : undefined}
            onClick={() => setShowMap(true)}
            title="Filter by location on a map"
          >
            📍 Location
          </button>
        )}
        <button onClick={() => setAdvanced(!advanced)}>
          {advanced ? "Fewer filters" : "More filters"}
          {activeCount > 0 ? ` (${activeCount})` : ""}
        </button>
        <button onClick={onReset} title="Clear all filters and the search">
          Reset
        </button>
        {onSaveSearch && (
          <button
            onClick={onSaveSearch}
            disabled={!hasActiveQuery(params)}
            title={
              hasActiveQuery(params)
                ? "Save these filters as a collection that re-runs itself"
                : "Set a filter first — there is nothing to save yet"
            }
          >
            Save search
          </button>
        )}
        {count !== undefined && <span className="result-count">{count} file(s)</span>}
      </div>

      {/* Chips for filters with no visible control of their own, so an
          active filter is never hidden behind the "More filters" panel. */}
      {(params.bbox || ADVANCED_KEYS.some((k) => params[k]) || missing.size > 0) && (
        <div className="filter-row chips">
          {params.bbox && (
            <span
              className="chip on"
              title="Filtering to the region selected on the map"
              onClick={() => set("bbox", "")}
            >
              📍 map area ✕
            </span>
          )}
          {ADVANCED_KEYS.filter((k) => params[k]).map((k) => (
            <span
              key={k}
              className="chip on"
              title={`Remove the ${k} filter`}
              onClick={() => set(k, "")}
            >
              {k.replace("_", " ")}: {params[k]} ✕
            </span>
          ))}
          {[...missing].map((f) => (
            <span
              key={f}
              className="chip on"
              title="Remove this cleanup filter"
              onClick={() => toggleMissing(f)}
            >
              {missingLabel(f)} ✕
            </span>
          ))}
        </div>
      )}

      {advanced && (
        <div className="filter-row advanced">
          {ADVANCED_TEXT.map(([k, label]) => (
            <label key={k}>
              {label}
              <input
                value={params[k] ?? ""}
                onChange={(e) => set(k, e.target.value)}
                placeholder={
                  k === "keyword"
                    ? "exact, comma-sep"
                    : k === "codec"
                      ? "h264, -hevc…"
                      : k === "path"
                        ? "*.png"
                        : undefined
                }
                title={
                  k === "keyword"
                    ? "Exact keyword match (comma-separated; all must be present)"
                    : k === "codec"
                      ? "A video's video codec or an audio file's codec, as ffprobe names it (h264, hevc, mpeg4, av1, aac…). Comma-separated; any may match. Prefix with - to exclude (-hevc = everything not HEVC). h265 = hevc."
                      : k === "path"
                      ? "Substring, or ls-style wildcards (*, ?). Case-insensitive."
                      : undefined
                }
                size={10}
              />
            </label>
          ))}
          <DurationFilter params={params} onChange={onChange} />
          <span className="adv-sep">Needs tagging:</span>
          {MISSING_CHIPS.map(([f, label]) => (
            <span
              key={f}
              className={missing.has(f) ? "chip on" : "chip"}
              onClick={() => toggleMissing(f)}
            >
              {label}
            </span>
          ))}
          {/* Structural presence, not content search — low priority, so
              it sits last in the panel. */}
          <span className="adv-sep">Has:</span>
          {HAS_CHIPS.map(([k, label]) => (
            <span
              key={k}
              className={params[k] === "true" ? "chip on" : "chip"}
              onClick={() => set(k, params[k] === "true" ? "" : "true")}
            >
              {label}
            </span>
          ))}
        </div>
      )}

      {/* No library gate: at the cross-library scope MapSearch takes an
          undefined library and plots every readable one. The button that
          opens this is already gated on the has_gps probe, which asks the
          same scope-aware question. */}
      {showMap && (
        <Modal title="Filter by location" wide onClose={() => setShowMap(false)}>
          <div className="modal-body map-modal-body">
            <MapSearch
              library={params.library}
              params={params}
              hasArea={!!params.bbox}
              onSearchArea={(bbox) => {
                set("bbox", bbox);
                setShowMap(false);
              }}
              onClear={() => {
                set("bbox", "");
                setShowMap(false);
              }}
            />
          </div>
        </Modal>
      )}
    </div>
  );
}

// musicGlyph stands in for the artwork a track does not have. Drawn in
// currentColor so it follows the theme, like listIcon below.
const musicGlyph = (
  <svg viewBox="0 0 24 24" aria-hidden="true">
    <path
      fill="currentColor"
      d="M9 3v11.3A3.5 3.5 0 1 0 11 17.5V8h6V3H9z"
    />
  </svg>
);

// GridThumb renders a media thumbnail with a clean placeholder when
// generation fails (e.g. library unmounted) instead of the browser's
// broken-image icon. width requests a specific cached max-edge from the
// server (smaller for denser grids / list rows); omit for the default.
export function GridThumb({
  file,
  width,
  className,
}: {
  file: MediaFile;
  width?: number;
  className?: string;
}) {
  const [failed, setFailed] = useState(false);
  // Nothing to fetch for an audio file without embedded artwork
  // (has_cover) or a video file with no video stream and no cover picture:
  // asking anyway only logs a 404 per tile. See hasNoPicture.
  const noArt = hasNoPicture(file);
  // A busy server (503) is retried, audio included: a track is only asked
  // for when its scan found artwork (hasNoPicture above), so a miss is no
  // longer the normal case and a cold first view of a page of tracks is
  // exactly when the server is busy. See busyretry.ts.
  const img = useBusyRetry(api.thumbURL(file.id, mediaVersion(file), undefined, width), () => setFailed(true));
  if (failed || noArt) {
    // A track without artwork is ordinary, not a fault: a quiet glyph, and
    // no request was made for it, so nothing reaches the console.
    return file.type === "audio" ? (
      <div className={joinClass("noimg", "noimg-audio", className)} role="img" aria-label="no artwork">
        {musicGlyph}
      </div>
    ) : (
      <div className={joinClass("noimg", className)}>no preview</div>
    );
  }
  return (
    <img
      className={className}
      src={img.src}
      loading="lazy"
      alt={file.title ?? file.path}
      onError={img.onError}
    />
  );
}

function joinClass(...c: (string | undefined)[]): string {
  return c.filter(Boolean).join(" ");
}

// useHoverPreview drives one grid tile's video hover slideshow (the video
// hover preview item, stages 4 and 8). `hover` is undefined for a non-video
// file or a library with the feature off — MediaGrid decides that, not this
// hook, so every branch below can assume `hover` set means "go".
//
// A 250ms dwell (HOVER_DWELL_MS, a constant — see the item's decisions)
// gates the start, so a pointer merely crossing the grid does not trigger
// it. Every frame, frame 0 included, is then preloaded with `new Image()`
// — the idiom detail.tsx's neighbour warm-up already uses — and readiness
// comes from `decode()`, which resolves when a frame can be *painted*
// rather than merely when its bytes arrived.
//
// ⚠️ The overlay element is not rendered until frame 0 has decoded, and
// that gate is the whole of stage 8b. An <img> whose src has not decoded
// paints its own background box, and .tile-hover inherits `background:
// #000` from the `.photo-grid img` rule — so rendering it the instant the
// dwell fired covered the poster with an opaque black rectangle for the
// length of the fetch and decode. It read as "the slideshow starts on a
// black frame", and it was worst on a clip never hovered before, whose
// frame 0 is in no cache and may still be rendering server-side. Frame 0
// used to be the one frame nothing preloaded, which is what left the
// visible element to do the fetching in view. The Apple client never had
// this bug because HoverPreviewLoader holds `currentImage` nil until frame
// 0 decodes; this is deliberately the same shape.
//
// ⚠️ Preloading only ever marks a frame ready or failed. It never advances
// the frame itself: the interval is the *only* thing that advances. On a
// fast or local server every preload can resolve within milliseconds of
// the others (they all fire from the same effect), so an `onload` that
// also advanced raced the whole set past in a handful of milliseconds
// instead of holding one frame per intervalMs — the "flies by, looks like
// nanoseconds" bug. Frame 0's readiness *starts* the interval; it does not
// advance anything.
//
// When the next frame has not decoded yet by the time its tick comes
// around, the current one holds — never a loading indicator, per the
// item's no-loading-indicator rule — and a later tick picks it up. A frame
// that will *never* arrive is a different case: the route 404s an
// out-of-range index by design, so a failed frame is stepped over rather
// than held on, or one bad index would freeze the cycle on its predecessor
// for the rest of the hover. The cycle loops past the last frame back to
// the first for as long as the pointer stays on the tile; leaving reverts
// to the poster immediately, from whatever frame it was on.
// How many times one hover reloads a frame the server was too busy to
// render (each after its Retry-After, about 2 s): about ten seconds of
// dwell, after which the frame waits for the next hover.
const MAX_HOVER_RETRIES = 5;

function useHoverPreview(
  file: MediaFile,
  hover: { frameCount: number; intervalMs: number } | undefined,
  suppress: boolean,
) {
  const [active, setActive] = useState(false);
  // Frame 0 has decoded and the overlay may be shown. Deliberately
  // separate from `active` ("the dwell elapsed, frames are being
  // fetched"): the gap between the two is exactly the window the black
  // frame was visible in.
  const [ready0, setReady0] = useState(false);
  const [frame, setFrame] = useState(0);
  const dwellRef = useRef<number>();
  const intervalRef = useRef<number>();
  const readyRef = useRef<boolean[]>([]);
  // Frames that will never arrive (a 404, a genuinely failed render), as
  // distinct from ones merely not decoded yet. Only the first kind may be
  // stepped over.
  const failedRef = useRef<boolean[]>([]);
  const startedRef = useRef(false);
  // Read once per mount, not on every render — the setting cannot change
  // out from under an open tab.
  const reducedRef = useRef<boolean | undefined>(undefined);
  if (reducedRef.current === undefined) reducedRef.current = prefersReducedMotion();

  // ⚠️ Read as primitives, never as the `hover` object: MediaGridTile
  // rebuilds that object on every render, so an effect depending on it
  // re-ran on every tick of the very slideshow it was driving.
  const frameCount = hover?.frameCount ?? 0;
  const intervalMs = hover?.intervalMs ?? 0;

  const stop = () => {
    window.clearTimeout(dwellRef.current);
    window.clearInterval(intervalRef.current);
    startedRef.current = false;
    setActive(false);
    setReady0(false);
    setFrame(0);
  };

  // Reset if this tile gets reused for a different file (a re-sort, a page
  // of "Load more"), and unconditionally on unmount. Decode state lives
  // for the life of one file rather than one hover: re-hovering a tile
  // whose frames already decoded should not have to rediscover that.
  useEffect(() => {
    readyRef.current = [];
    failedRef.current = [];
    return stop;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [file.id, mediaVersion(file)]);

  // A range-select sweep starting mid-hover must revert immediately, same
  // as a mouseleave — see rangeselect.ts's pointer-capture sweep, which a
  // real mouseleave may never fire for on the tiles it passes over.
  useEffect(() => {
    if (suppress) stop();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [suppress]);

  const tryAdvance = () => {
    setFrame((cur) => {
      for (let step = 1; step <= frameCount; step++) {
        const next = (cur + step) % frameCount;
        if (failedRef.current[next]) continue;
        return readyRef.current[next] ? next : cur;
      }
      return cur;
    });
  };

  // Preload every frame, frame 0 included. Under reduced motion only frame
  // 0 is fetched: that mode shows it in place of the poster and stops
  // there, so the rest of the set would be pure waste.
  //
  // ⚠️ A frame that fails is not necessarily broken. The server renders
  // hover frames in a small non-blocking pool and answers 503 + Retry-After
  // when it is full, which is routine when the pointer reaches a new tile
  // while the last one's frames are still rendering. Treating that as a dead
  // frame marked frame 0 failed for the life of the tile, and the slideshow
  // then never started however long the pointer stayed (TC-0183). So a
  // failure is probed (probeBusy): busy means wait and load it again while
  // the hover lasts; only a permanent answer (the route's 404 for an
  // out-of-range index, a genuinely failed render) marks it failed. A frame
  // still busy after MAX_HOVER_RETRIES is left not-ready for this hover
  // only, so the next hover asks again.
  //
  // Leaving the tile cancels what is still loading (src cleared, probe
  // aborted). The server renders under the request's context, so that frees
  // its slot for the tile the pointer moved to, instead of finishing frames
  // nobody will see while the new tile's frames are refused.
  useEffect(() => {
    if (!active || !frameCount) return;
    const count = reducedRef.current ? 1 : frameCount;
    let cancelled = false;
    const loading = new Set<HTMLImageElement>();
    const timers: number[] = [];
    const probes = new AbortController();
    const load = (index: number, attempt: number) => {
      const img = new Image();
      loading.add(img);
      const ready = () => {
        loading.delete(img);
        if (cancelled) return;
        readyRef.current[index] = true;
        if (index === 0) setReady0(true);
      };
      const url = api.previewURL(file.id, mediaVersion(file), index);
      const src = attempt === 0 ? url : withRetry(url, attempt);
      img.src = src;
      // decode() resolves when the frame can be painted, not merely when
      // it finished downloading — the distinction the black-frame fix
      // turns on. It rejects for a genuinely broken image, but engines
      // also reject it spuriously, so fall back to the element's own load
      // state rather than treating every rejection as a dead frame.
      img.decode().then(ready, async () => {
        if (img.complete && img.naturalWidth > 0) return ready();
        loading.delete(img);
        if (cancelled) return;
        const waitMs = await probeBusy(src, probes.signal);
        if (cancelled) return;
        if (waitMs === null) {
          failedRef.current[index] = true;
          return;
        }
        if (attempt >= MAX_HOVER_RETRIES) return;
        timers.push(window.setTimeout(() => !cancelled && load(index, attempt + 1), waitMs));
      });
    };
    for (let i = 0; i < count; i++) {
      if (failedRef.current[i]) continue;
      if (readyRef.current[i]) {
        if (i === 0) setReady0(true);
        continue;
      }
      load(i, 0);
    }
    return () => {
      cancelled = true;
      timers.forEach((t) => window.clearTimeout(t));
      probes.abort();
      // Clearing src makes the browser drop the request, which the server
      // sees as a cancelled render. Only frames still in flight: a decoded
      // one has nothing left to cancel.
      loading.forEach((img) => img.removeAttribute("src"));
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, frameCount, file.id, mediaVersion(file)]);

  // Frame 0's decode starts the interval — not mount, not the dwell, and
  // not the visible element's own load. Starting it any earlier spends the
  // first interval decoding rather than displaying, the lesson already
  // recorded against detail.tsx's photo dwell timer.
  useEffect(() => {
    if (!active || !ready0 || !intervalMs) return;
    if (startedRef.current || reducedRef.current) return;
    startedRef.current = true;
    intervalRef.current = window.setInterval(tryAdvance, intervalMs);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, ready0, intervalMs]);

  if (!hover) {
    return {
      active: false,
      showing: false,
      frame: 0,
      onMouseEnter: () => {},
      onMouseLeave: () => {},
      onFrameError: () => {},
    };
  }

  return {
    active,
    // What the tile actually renders on. The overlay exists only once
    // frame 0 can be painted; before that the poster stays, which is both
    // the fix for the black frame and the no-loading-indicator rule
    // applied to the first frame as well as the rest.
    showing: active && ready0,
    frame,
    onMouseEnter: () => {
      if (suppress) return;
      dwellRef.current = window.setTimeout(() => {
        startedRef.current = false;
        setFrame(0);
        setActive(true);
      }, HOVER_DWELL_MS);
    },
    onMouseLeave: stop,
    // A broken frame (feature disabled mid-hover, a genuinely failed
    // render) reverts to the poster rather than leaving a broken-image
    // icon in place of it. Near-unreachable now that only an
    // already-decoded frame is ever put in the visible element; kept as a
    // backstop.
    onFrameError: stop,
  };
}

// fileKind returns a file's own media kind — what decides how it is
// rendered and which actions it allows. A "mixed" library holds several
// kinds, so never substitute the library type for this. libTypes is only
// a fallback for records stored before per-file kinds were written.
export function fileKind(file: MediaFile, libTypes?: Record<string, string>): string {
  return file.type ?? libTypes?.[file.library] ?? "";
}

// kindsForType lists the media kinds a library type can hold, mirroring
// config.KindsFor in Go.
export function kindsForType(type?: string): string[] {
  switch (type) {
    case "video":
      return ["video"];
    case "photo":
      return ["photo"];
    case "audio":
      return ["audio"];
    case "mixed":
      return ["video", "photo", "audio"];
    default:
      return [];
  }
}

// ViewKind is a browse layout: List (thumbnail-led rows, fixed layout),
// Table (configurable columns) or Grid (thumbnails). All three are valid
// for every media type — there is no per-type exception any more — and
// viewsForType orders them default-first for the type. Mirrors
// config.ValidViews / config.DefaultViewFor in Go.
export type ViewKind = "list" | "table" | "grid";

export function viewsForType(type?: string): ViewKind[] {
  switch (type) {
    case "video":
      return ["list", "table", "grid"];
    case "audio":
      return ["list", "table", "grid"];
    case "photo":
      return ["grid", "list", "table"];
    case "mixed":
      return ["grid", "list", "table"];
    default:
      return [];
  }
}

export function defaultViewForType(type?: string): ViewKind {
  return viewsForType(type)[0] ?? "list";
}

// GridSize is the photo-grid thumbnail size step; each maps to a tile CSS
// class and the cached thumbnail max-edge to request.
export type GridSize = "s" | "m" | "l";

export const GRID_SIZES: Record<GridSize, { cls: string; w: number }> = {
  s: { cls: "sz-s", w: 160 },
  m: { cls: "sz-m", w: 320 },
  l: { cls: "sz-l", w: 640 },
};

// loadView/loadGridSize resolve a browse scope's remembered view and grid
// size. Shared by App.tsx (per-library and cross-library scopes) and
// CollectionView (the `collection:{id}` scope) — one precedence chain
// rather than two copies of it: the viewer's remembered choice for this
// scope, then the scope's own admin-set default (a library's or a
// collection's default_view, passed in by the caller), then the type
// default. Mirrors config.ValidViews/DefaultViewFor in Go.
export function loadView(scopeKey: string, def: string | undefined, type?: string): ViewKind {
  const valid = viewsForType(type);
  const stored = localStorage.getItem(`tc-view:${scopeKey}`);
  if (stored && valid.includes(stored as ViewKind)) return stored as ViewKind;
  if (def && valid.includes(def as ViewKind)) return def as ViewKind;
  return defaultViewForType(type);
}
export function loadGridSize(scopeKey: string): GridSize {
  const s = localStorage.getItem(`tc-grid-size:${scopeKey}`);
  return s === "s" || s === "m" || s === "l" ? s : "m";
}
// loadGridInfo resolves whether a scope's grid tiles show their filename +
// duration/rating caption (the video hover preview item, stage 9). There is
// no central prefs module in this codebase — every preference is a
// localStorage call beside the component that owns it, same as
// loadGridSize above — and it defaults on, matching what the web grid has
// always shown.
export function loadGridInfo(scopeKey: string): boolean {
  return localStorage.getItem(`tc-grid-info:${scopeKey}`) !== "0";
}

// MediaGrid is the grid browse view shared by photo and video libraries:
// thumbnails with a filename + secondary-line (date or length) + stars
// caption. width is the thumbnail max-edge to request; sizeClass sets the
// tile dimensions. selection adds per-tile checkboxes — the same API the
// table uses, so bulk actions work without switching to list view (which
// matters most for photo libraries, where grid is the default).
export function MediaGrid({
  files,
  onOpen,
  type,
  width,
  sizeClass,
  selection,
  libs,
  showInfo = true,
}: {
  files: MediaFile[];
  // The index is the item's offset in the result set — "Load more"
  // appends, so the array position is the queue position. Opening a file
  // therefore starts a session at the right place rather than at the top.
  onOpen: (id: string, index: number) => void;
  type?: string;
  width?: number;
  sizeClass?: string;
  selection?: TableSelection;
  // The libraries `files` may belong to, for the grid hover-preview
  // slideshow (a per-library setting — see hoverpreview.ts). A file's own
  // library, not the scope's type, decides whether it gets one: a cross-
  // library scope or a collection mixes libraries with different settings.
  // Omit where hover preview should never apply (nothing regresses —
  // every tile just behaves as it did before this stage).
  libs?: Library[];
  // Whether tiles show the filename + duration/rating caption (the info
  // toggle, stage 9). A client-local display preference, not a library
  // setting — see loadGridInfo above — so it defaults on here rather than
  // resolving anything server-side.
  showInfo?: boolean;
}) {
  const range = useRangeSelect(files, selection);
  const libsById = new Map(libs?.map((l) => [l.id, l]));
  if (files.length === 0)
    return <div className="empty">No {type === "photo" ? "photos" : "items"} match.</div>;
  return (
    <>
      {selection && (
        <div className="grid-select-bar">
          <label>
            <HeaderCheck
              checked={selection.allLoaded}
              indeterminate={selection.someLoaded}
              onChange={selection.toggleAll}
            />
            Select all on this page
          </label>
        </div>
      )}
      <SelectAllBanner selection={selection} loaded={files.length} />
      <div
        className={joinClass(
          "photo-grid",
          sizeClass,
          range.dragging ? "range-dragging" : undefined,
        )}
      >
        {files.map((f, i) => (
          <MediaGridTile
            key={f.id}
            file={f}
            index={i}
            width={width}
            selection={selection}
            range={range}
            lib={libsById.get(f.library)}
            onOpen={onOpen}
            showInfo={showInfo}
          />
        ))}
      </div>
    </>
  );
}

// MediaGridTile is one tile of MediaGrid, split out so the hover-preview
// slideshow's state (useHoverPreview) is a proper per-tile hook instance —
// calling it inside the .map() above instead would call a variable number
// of hooks per render, which React does not allow.
function MediaGridTile({
  file,
  index,
  width,
  selection,
  range,
  lib,
  onOpen,
  showInfo,
}: {
  file: MediaFile;
  index: number;
  width?: number;
  selection?: TableSelection;
  range: RangeSelect;
  // This file's own library, looked up by MediaGrid — undefined when the
  // caller passed no `libs` (nothing regresses; hover preview simply never
  // activates) or the file's library isn't among them.
  lib?: Library;
  onOpen: (id: string, index: number) => void;
  showInfo?: boolean;
}) {
  const isVideo = file.type === "video";
  // Photo/audio libraries structurally never hold a video file (KindsFor /
  // kindsForType), so isVideo alone already rules them out here — the
  // server-side resolver's photo/audio force-off (stage 1) has nothing
  // left to do on this path.
  // A video-kind file with no video stream has no frames to sample.
  const hover =
    isVideo && lib?.hover_preview && !noVideoStream(file)
      ? {
          frameCount: hoverPreviewFrameCount(lib.hover_preview_frames),
          intervalMs: hoverPreviewIntervalMs(lib.hover_preview_interval_ms),
        }
      : undefined;
  const hp = useHoverPreview(file, hover, range.dragging);
  return (
    <figure
      {...{ [SEL_ID_ATTR]: file.id }}
      className={joinClass(
        selection?.isSelected(file.id) ? "selected" : undefined,
        // Album art is square; a 4:3 tile would crop a quarter of it away.
        file.type === "audio" ? "audio" : undefined,
      )}
      onClick={() => onOpen(file.id, index)}
      title={file.path}
    >
      <div className="tile" onMouseEnter={hp.onMouseEnter} onMouseLeave={hp.onMouseLeave}>
        <GridThumb file={file} width={width} />
        {hp.showing && (
          // Layered over the poster GridThumb above — .tile is already
          // position: relative for the badge below, so this needs no CSS
          // restructuring of its own. Rendered only once frame 0 has
          // decoded: an <img> that hasn't paints its own background over
          // the poster, which is what the black first frame was.
          <img
            className="tile-hover"
            src={api.previewURL(file.id, mediaVersion(file), hp.frame)}
            alt=""
            onError={hp.onFrameError}
          />
        )}
        {selection && (
          // The checkbox sits over the thumbnail, so its click must
          // not also open the file behind it.
          <label
            className="tile-select"
            onClick={(e) => e.stopPropagation()}
            {...range.gutterProps(file.id)}
          >
            <input
              type="checkbox"
              checked={selection.isSelected(file.id)}
              onChange={() => range.onCheckboxChange(file.id)}
              aria-label={`Select ${file.title ?? file.path}`}
            />
          </label>
        )}
        {isVideo && (
          <span className="tile-badge" aria-label="video">
            ▶
          </span>
        )}
      </div>
      {showInfo && (
        // Rendered only when the info toggle is on — an off toggle skips
        // this element outright, since that reflow happens once, on a
        // deliberate click. The info line stays visible during the hover
        // preview too: the tile and thumbnail are a fixed size regardless,
        // so hiding it bought nothing and only left a jittery-looking gap.
        <figcaption>
          <span className="name">{file.title ?? file.path.split("/").pop()}</span>
          <span className="line2">
            {isVideo
              ? formatDuration(file.duration)
              : file.type === "audio"
                ? ([file.artist, file.album].filter(Boolean).join(" — ") || "–")
                : file.date
                  ? file.date.slice(0, 10)
                  : "–"}{" "}
            <Stars file={file} />
          </span>
        </figcaption>
      )}
    </figure>
  );
}

// MediaList is the `list` view: a fixed-layout row of thumbnail + name +
// secondary line (artist/album, or the date/duration a photo/video row has
// no artist for) + stars, matching Apple's MediaRow (44pt thumb, subtitle,
// then stars / duration / size). It deliberately ignores the library's
// `columns` config — that picker only ever governed `table`'s columns, and
// giving `list` a second, competing say over the same field (notably
// `thumb`) is the overlap the view-mode/column-config split in the plan
// exists to avoid. If this row ever needs to be configurable, that is a new
// decision, not a fallthrough from FileTable's columns.
//
// onMove/onRemove are CollectionView's own affordances, not a browse-view
// concept: an ordered static collection is manually reordered, and only
// `list` has anywhere for a per-row control to live (a grid tile and a
// table row don't) — the same reason ItemRow (its collections-only
// predecessor) carried them. App.tsx's browse calls simply omit them.
export function MediaList({
  files,
  onOpen,
  selection,
  ordered,
  onMove,
  onRemove,
}: {
  files: MediaFile[];
  // Index as in MediaGrid/FileTable: the row's offset in the result set.
  onOpen: (id: string, index: number) => void;
  selection?: TableSelection;
  ordered?: boolean;
  onMove?: (index: number, dir: -1 | 1) => void;
  onRemove?: (id: string) => void;
}) {
  const range = useRangeSelect(files, selection);
  if (files.length === 0) return <div className="empty">No files match.</div>;
  return (
    <>
      {selection && (
        <div className="grid-select-bar">
          <label>
            <HeaderCheck
              checked={selection.allLoaded}
              indeterminate={selection.someLoaded}
              onChange={selection.toggleAll}
            />
            Select all on this page
          </label>
        </div>
      )}
      <SelectAllBanner selection={selection} loaded={files.length} />
      <div className={joinClass("media-list", range.dragging ? "range-dragging" : undefined)}>
        {files.map((f, i) => {
          const isAV = f.type === "video" || f.type === "audio";
          // Mirrors Apple's MediaFile.subtitle: artist and album, joined,
          // when either is present — nil (here, undefined) for a photo.
          const subtitle = [f.artist, f.album].filter(Boolean).join(" — ") || undefined;
          return (
            <div
              key={f.id}
              {...{ [SEL_ID_ATTR]: f.id }}
              className={joinClass("media-list-row", selection?.isSelected(f.id) ? "selected" : undefined)}
              onClick={() => onOpen(f.id, i)}
              title={f.path}
            >
              {onMove && ordered && (
                <span className="reorder" onClick={(e) => e.stopPropagation()}>
                  <button disabled={i === 0} title="Move up" onClick={() => onMove(i, -1)}>
                    ▲
                  </button>
                  <button disabled={i === files.length - 1} title="Move down" onClick={() => onMove(i, 1)}>
                    ▼
                  </button>
                </span>
              )}
              {selection && (
                // The checkbox is its own gutter, as in FileTable/MediaGrid,
                // so a sweep can start here without also opening the file.
                <label
                  className="media-list-select"
                  onClick={(e) => e.stopPropagation()}
                  {...range.gutterProps(f.id)}
                >
                  <input
                    type="checkbox"
                    checked={selection.isSelected(f.id)}
                    onChange={() => range.onCheckboxChange(f.id)}
                    aria-label={`Select ${f.title ?? f.path}`}
                  />
                </label>
              )}
              {/* 160 is the smallest size the server's thumb endpoint will
                  render (see thumbSizes in internal/server/media.go); CSS
                  scales it down to the 44px display size, same as
                  cell-thumb does for FileTable's thumb column. */}
              <GridThumb file={f} width={160} className="media-list-thumb" />
              <div className="media-list-info">
                <span className="media-list-name">{f.title ?? f.path.split("/").pop()}</span>
                {subtitle && <span className="media-list-subtitle">{subtitle}</span>}
                <span className="media-list-meta">
                  <Stars file={f} />
                  {isAV && f.duration ? <span>{formatDuration(f.duration)}</span> : null}
                  <span>{formatSize(f.size)}</span>
                </span>
              </div>
              {onRemove && (
                <button
                  className="coll-item-remove"
                  title="Remove from collection"
                  onClick={(e) => {
                    e.stopPropagation();
                    onRemove(f.id);
                  }}
                >
                  ×
                </button>
              )}
            </div>
          );
        })}
      </div>
    </>
  );
}

const listIcon = (
  <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
    <g fill="currentColor">
      <circle cx="2" cy="4" r="1.2" />
      <circle cx="2" cy="8" r="1.2" />
      <circle cx="2" cy="12" r="1.2" />
      <rect x="5" y="3.2" width="9" height="1.6" rx="0.8" />
      <rect x="5" y="7.2" width="9" height="1.6" rx="0.8" />
      <rect x="5" y="11.2" width="9" height="1.6" rx="0.8" />
    </g>
  </svg>
);

const gridIcon = (
  <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
    <g fill="currentColor">
      <rect x="2" y="2" width="5" height="5" rx="1" />
      <rect x="9" y="2" width="5" height="5" rx="1" />
      <rect x="2" y="9" width="5" height="5" rx="1" />
      <rect x="9" y="9" width="5" height="5" rx="1" />
    </g>
  </svg>
);

// tableIcon is hand-drawn like its two siblings — there is no icon library
// in this app (react and react-dom are the only dependencies) and none is
// being added for one glyph.
const tableIcon = (
  <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
    <g fill="none" stroke="currentColor" strokeWidth="1.3">
      <rect x="1.5" y="3" width="13" height="10" rx="1" />
      <line x1="1.5" y1="6.5" x2="14.5" y2="6.5" />
      <line x1="6.5" y1="6.5" x2="6.5" y2="13" />
    </g>
  </svg>
);

// ViewSwitcher is the segmented list/table/grid toggle shown in the
// results header. All three are always offered: since stage 1 every
// media type accepts every view, so there is no per-type gate here any
// more — only the ordering (viewsForType) differs per type, and this
// switcher does not care about order.
export function ViewSwitcher({
  view,
  onChange,
}: {
  view: ViewKind;
  onChange: (v: ViewKind) => void;
}) {
  return (
    <div className="seg-toggle" role="group" aria-label="View">
      <button
        className={view === "list" ? "active" : ""}
        aria-pressed={view === "list"}
        title="List view"
        onClick={() => onChange("list")}
      >
        {listIcon}
      </button>
      <button
        className={view === "table" ? "active" : ""}
        aria-pressed={view === "table"}
        title="Table view"
        onClick={() => onChange("table")}
      >
        {tableIcon}
      </button>
      <button
        className={view === "grid" ? "active" : ""}
        aria-pressed={view === "grid"}
        title="Grid view"
        onClick={() => onChange("grid")}
      >
        {gridIcon}
      </button>
    </div>
  );
}

// PLAY_LABELS names the two entries each playable kind contributes to the
// play menu. Vagueness is not acceptable here: the difference between "in
// this order" and "random" is the whole feature, so each entry says which
// it is and carries a description spelling out the scope.
//
// All three kinds are listed since the queue became a mode of the file
// view: one surface renders every kind, so a photo slideshow and a
// foreground audio queue are the same machinery as random video. Audio
// plays *modally* here — the background-music case still wants a pop-up
// player that outlives route changes, and that stays a separate surface
// (tracked separately).
const PLAY_LABELS: Record<string, { random: string; ordered: string }> = {
  video: { random: "Play random videos", ordered: "Play videos in this order" },
  photo: { random: "Shuffle photos", ordered: "View photos in this order" },
  audio: { random: "Shuffle audio", ordered: "Play audio in this order" },
};

// PLAYABLE_KINDS is what the play menu can currently offer, for callers
// filtering the kinds their view actually holds.
export const PLAYABLE_KINDS = Object.keys(PLAY_LABELS);

// Shuffle is a standing preference, not a per-press choice, so it is
// remembered globally — the same `tc-` prefix and validate-on-read
// fallback as the auto-advance and view keys.
const SHUFFLE_KEY = "tc-shuffle";

function loadShuffle(): boolean {
  return localStorage.getItem(SHUFFLE_KEY) === "1";
}

// PlayControls is the ▶ button plus a standing shuffle toggle, for the
// head of anything playable — a library's browse bar or a collection.
//
// It replaced a single ▶ dropdown that offered "Shuffle audio" and "Play
// audio in this order" as two entries per kind. Shuffle is a mode you are
// in, not a decision you retake on every press, and as menu entries it was
// neither visible (you could not see whether the last thing you played was
// shuffled) nor reachable in one click. Splitting it also halves the menu:
// what is left is only ever the *kind* question, and with one playable
// kind there is no menu at all.
export function PlayControls({
  kinds,
  randomNote = "Shuffles everything this view matches, not just the loaded page.",
  orderNote = "Starts at the top and plays straight through.",
  onPlay,
}: {
  kinds: string[];
  randomNote?: string;
  orderNote?: string;
  onPlay: (kind: string, random: boolean) => void;
}) {
  const [shuffle, setShuffle] = useState(loadShuffle);
  const playable = kinds.filter((k) => PLAY_LABELS[k]);
  if (playable.length === 0) return null;

  const toggle = () => {
    const next = !shuffle;
    setShuffle(next);
    localStorage.setItem(SHUFFLE_KEY, next ? "1" : "0");
  };

  return (
    <span className="play-controls">
      <button
        className={"shuffle-toggle" + (shuffle ? " on" : "")}
        aria-pressed={shuffle}
        onClick={toggle}
        title={shuffle ? randomNote : orderNote}
      >
        🔀 Shuffle
      </button>
      {playable.length === 1 ? (
        // Nothing to choose, so nothing to open. One kind means the ▶ is
        // the whole control.
        <button
          className="play-trigger"
          onClick={() => onPlay(playable[0], shuffle)}
          title={shuffle ? randomNote : orderNote}
        >
          ▶ Play
        </button>
      ) : (
        // Kind-scoped, and it has to stay that way: there is no mixed
        // queue, so a view holding videos and photos offers each on its
        // own and nothing that would interleave the two.
        <MenuButton label="Play" icon="▶" triggerClass="play-trigger">
          {(close) => (
            <>
              {playable.map((k) => (
                <MenuItem
                  key={k}
                  label={shuffle ? PLAY_LABELS[k].random : PLAY_LABELS[k].ordered}
                  description={shuffle ? randomNote : orderNote}
                  onClick={() => {
                    close();
                    onPlay(k, shuffle);
                  }}
                />
              ))}
            </>
          )}
        </MenuButton>
      )}
    </span>
  );
}

const KIND_LABELS: Record<string, string> = {
  video: "Videos",
  photo: "Photos",
  audio: "Audio",
};

// KindFilter is the All / Photos / Videos / Audio control shown for
// libraries that can hold more than one kind. It drives the ?kind= search
// filter, so it narrows the actual result set rather than just hiding
// tiles — the count in the filter bar stays honest.
export function KindFilter({
  kinds,
  value,
  onChange,
}: {
  kinds: string[];
  value?: string;
  onChange: (kind: string | undefined) => void;
}) {
  return (
    <div className="kind-filter">
      <div className="seg-toggle" role="group" aria-label="Media kind">
        <button
          className={!value ? "active" : ""}
          aria-pressed={!value}
          onClick={() => onChange(undefined)}
        >
          All
        </button>
        {kinds.map((k) => (
          <button
            key={k}
            className={value === k ? "active" : ""}
            aria-pressed={value === k}
            onClick={() => onChange(k)}
          >
            {KIND_LABELS[k] ?? k}
          </button>
        ))}
      </div>
    </div>
  );
}

// GridSizeStepper is the small/medium/large thumbnail-size control shown
// alongside the switcher when a grid-default library is in grid view.
export function GridSizeStepper({
  size,
  onChange,
}: {
  size: GridSize;
  onChange: (s: GridSize) => void;
}) {
  return (
    <div className="seg-toggle size-stepper" role="group" aria-label="Thumbnail size">
      {(["s", "m", "l"] as GridSize[]).map((s) => (
        <button
          key={s}
          className={size === s ? "active" : ""}
          aria-pressed={size === s}
          title={`${s.toUpperCase()} thumbnails`}
          onClick={() => onChange(s)}
        >
          {s.toUpperCase()}
        </button>
      ))}
    </div>
  );
}

// GridInfoToggle is the (i) control beside GridSizeStepper that shows or
// hides each grid tile's filename + duration/rating caption (the video
// hover preview item, stage 9). A standalone on/off button, not a
// segmented group like size — same .shuffle-toggle pattern PlayControls
// already uses for shuffle, which is the house idiom for exactly this
// shape of control.
export function GridInfoToggle({ on, onChange }: { on: boolean; onChange: (v: boolean) => void }) {
  return (
    <button
      className={"shuffle-toggle" + (on ? " on" : "")}
      aria-pressed={on}
      title={on ? "Hide filename and details" : "Show filename and details"}
      onClick={() => onChange(!on)}
    >
      ℹ Info
    </button>
  );
}

// SortKey mirrors search.SortKeys in Go — sorting is done by the server
// (over the whole result set), so a column is only sortable if the
// server can order by it. Duration still lives inside the JSON document
// rather than in a generated column and is not sortable.
type SortKey =
  | "path"
  | "title"
  | "artist"
  | "album"
  | "album_artist"
  | "genre"
  | "date"
  | "rating"
  | "mtime"
  | "size";

// ColumnDef describes one selectable list-view column: how to label,
// sort, size, and render it, and which media *kinds* it applies to. The
// keys of COLUMN_DEFS are the server-stored column identifiers and the
// kind lists must match config.columnTypes in Go exactly — the server
// validates a library's stored selection against its own table, so a
// column missing here is silently dropped from the picker. A library
// type's valid keys are the union over the kinds it holds
// (availableColumns), never a "mixed" entry in this table.
interface ColumnDef {
  label: string;
  sortKey?: SortKey;
  numeric?: boolean;
  types: string[]; // media kinds this column applies to
  width?: number; // default width; omitted = flexes to fill (path)
  cellClass?: string;
  title?: (f: MediaFile) => string | undefined;
  // headerTitle is the tooltip on the column header, for a column whose name
  // does not say what it holds or sorts by.
  headerTitle?: string;
  render: (f: MediaFile, prefix?: string) => React.ReactNode;
}

const AV = ["video", "audio"];
const ALL = ["video", "audio", "photo"];

export const COLUMN_DEFS: Record<string, ColumnDef> = {
  thumb: { label: "Preview", types: ["video", "photo", "audio"], width: 72, cellClass: "cell-thumb", render: (f) => <GridThumb file={f} width={160} /> },
  rating: { label: "Rating", sortKey: "rating", types: ALL, width: 100, render: (f) => <Stars file={f} /> },
  genre: { label: "Genre", sortKey: "genre", types: AV, width: 90, render: (f) => f.genre ?? "–" },
  artist: { label: "Artist", sortKey: "artist", types: AV, width: 180, render: (f) => f.artist ?? "–" },
  title: { label: "Title", sortKey: "title", types: ALL, width: 260, title: (f) => f.title, render: (f) => f.title ?? "–" },
  album: { label: "Album", sortKey: "album", types: AV, width: 180, title: (f) => f.album, render: (f) => f.album ?? "–" },
  album_artist: { label: "Album Artist", sortKey: "album_artist", types: AV, width: 180, render: (f) => f.album_artist ?? "–" },
  date: { label: "Date", sortKey: "date", headerTitle: "Sorts by the date tag, or by the file's modified time when it has none", types: ALL, width: 100, render: (f) => (f.date ? f.date.slice(0, 10) : "–") },
  comment: { label: "Comment", types: AV, width: 200, title: (f) => f.comment, render: (f) => f.comment ?? "–" },
  catalog_number: { label: "Catalog #", types: AV, width: 110, render: (f) => f.catalog_number ?? "–" },
  track: { label: "Track", numeric: true, types: AV, width: 60, render: (f) => f.track ?? "–" },
  duration: { label: "Length", numeric: true, types: AV, width: 70, render: (f) => formatDuration(f.duration) },
  res: { label: "Res", numeric: true, types: ["video"], width: 70, render: (f) => (f.height ? `${f.height}p` : "–") },
  bitrate: { label: "Bitrate", numeric: true, types: AV, width: 80, render: (f) => formatBitrate(f.bitrate) },
  video_codec: { label: "Video", types: ["video"], width: 90, render: (f) => f.video_codec ?? "–" },
  audio_codec: { label: "Audio", types: AV, width: 90, render: (f) => f.audio_codec ?? "–" },
  sample_rate: { label: "Sample Rate", numeric: true, types: ["audio"], width: 100, render: (f) => (f.sample_rate ? `${(f.sample_rate / 1000).toFixed(1)} kHz` : "–") },
  channels: { label: "Channels", numeric: true, types: ["audio"], width: 80, render: (f) => f.channels ?? "–" },
  chapters: { label: "Chapters", numeric: true, types: ["video"], width: 80, render: (f) => f.chapters?.length ?? 0 },
  size: { label: "Size", sortKey: "size", numeric: true, types: ALL, width: 90, render: (f) => formatSize(f.size) },
  mtime: { label: "Modified", sortKey: "mtime", numeric: true, types: ALL, width: 110, render: (f) => new Date(f.mtime * 1000).toLocaleDateString() },
  path: { label: "Path", sortKey: "path", types: ALL, cellClass: "path-dim", title: (f) => f.path, render: (f, prefix) => relPath(f.path, prefix) },
  // Which library a row came from. Only meaningful when the view spans
  // more than one, which is why it is in GLOBAL_COLUMNS and in no
  // per-type default — inside a library every row would say the same
  // thing. Not sortable: search.SortKeys does not offer `library` (the
  // default order already leads with it), and the sortable set here is
  // pinned to what the server can actually order by.
  library: { label: "Library", types: ALL, width: 110, cellClass: "path-dim", title: (f) => f.library, render: (f) => f.library },
};

// GLOBAL_COLUMNS is the fallback column set for the no-library view
// (a cross-library search, or a saved search that spans libraries), where
// files may be of mixed types and there is no per-library selection to
// honour. Kept to broadly-applicable AV columns that render gracefully
// for any file.
//
// `library` leads because it is the one thing these rows have that a
// single-library table does not need: without it a cross-library result
// gives no way to tell where a file came from. The CLI's tabular output
// has carried a LIBRARY column for exactly this reason since before the
// dashboard could reach a cross-library view at all.
//
// `size` is here so a cross-library view can be sorted by it (sorting is
// by column header, and there is no per-view column picker here) — the
// "largest files still in h264, across every library" re-encode hunt.
export const GLOBAL_COLUMNS = ["library", "rating", "artist", "title", "duration", "size", "path"];

// defaultColumns mirrors config.DefaultColumns in Go: the per-type
// fallback used when a library has no explicit Columns selection.
export function defaultColumns(type?: string): string[] {
  switch (type) {
    case "video":
      return ["rating", "genre", "artist", "title", "duration", "res", "path"];
    case "audio":
      return ["title", "artist", "album", "duration", "rating", "genre", "bitrate", "path"];
    case "photo":
      return ["title", "rating", "date", "path"];
    case "mixed":
      return ["title", "rating", "date", "duration", "path"];
    default:
      return [];
  }
}

// availableColumns lists every column key valid for a library type, in
// the canonical COLUMN_DEFS order (used by the column-configuration
// picker). A type's keys are the union over the kinds it can hold, so a
// mixed library offers every column its files might fill — mirroring
// config.ValidColumnKeys in Go.
export function availableColumns(type?: string): string[] {
  const kinds = kindsForType(type);
  return Object.keys(COLUMN_DEFS).filter((k) =>
    COLUMN_DEFS[k].types.some((t) => kinds.includes(t))
  );
}

// resolveColumns returns the effective column keys for a library: its
// stored selection filtered to keys valid for the type, or the per-type
// default when unset/empty.
export function resolveColumns(type?: string, columns?: string[]): string[] {
  const valid = new Set(availableColumns(type));
  const chosen = (columns ?? []).filter((k) => valid.has(k));
  return chosen.length > 0 ? chosen : defaultColumns(type);
}

// sortableColumns returns the columns of a library type that the server can
// order a browse by: those that carry a sortKey, displayed or not. This is
// exactly the set that is valid as a default_sort (see config.ValidateLibrary),
// so both the settings picker and the browse default-sort logic build on it.
export function sortableColumns(type?: string): string[] {
  return availableColumns(type).filter((k) => COLUMN_DEFS[k]?.sortKey);
}

// defaultSortForType is the sort a library of this type opens in when it sets
// none: newest first, by date for video, photo and mixed and by modified time
// for audio. It mirrors config.DefaultSortFor in Go and exists only to name the
// default in the settings picker, where the type being edited may not be the
// saved one: what the dashboard actually applies is the server's
// effective_sort (librarySort). Change them together.
export function defaultSortForType(type?: string): { key: SortKey; desc: boolean } {
  const t = type === "music" ? "audio" : type;
  const visual = t === "video" || t === "photo" || t === "photos" || t === "mixed";
  return { key: visual ? "date" : "mtime", desc: true };
}

// librarySort is the sort the dashboard opens a library in when the viewer has
// not chosen one. The server reports it (effective_sort, effective_sort_dir:
// the library's own default sort, else its type's). A listing without those
// fields, from a server older than the capability, falls back to the library's
// own default sort alone. A key that no longer applies to the library's type is
// ignored, so a stale value cannot reach the server as a 400.
export function librarySort(lib: Library): { key: SortKey; desc: boolean } | undefined {
  const key = lib.effective_sort ?? lib.default_sort;
  if (!key || !sortableColumns(lib.type).includes(key)) return undefined;
  const dir = lib.effective_sort ? lib.effective_sort_dir : lib.default_sort_dir;
  return { key: key as SortKey, desc: dir === "desc" };
}

const DEFAULT_WIDTHS: Record<string, number> = Object.fromEntries(
  Object.entries(COLUMN_DEFS)
    .filter(([, d]) => d.width !== undefined)
    .map(([k, d]) => [k, d.width!])
);

const WIDTHS_KEY = "tc-column-widths";

function loadWidths(): Record<string, number> {
  try {
    return { ...DEFAULT_WIDTHS, ...JSON.parse(localStorage.getItem(WIDTHS_KEY) ?? "{}") };
  } catch {
    return { ...DEFAULT_WIDTHS };
  }
}

// SelectionActions is the selection half of the browse bar: a count, an
// action dropdown (extensible; "Edit metadata…" for now), and Clear. It
// used to be a bar of its own, sticky above the results and rendered only
// while something was selected — which meant the 0 -> 1 selection made a
// 41px row enter flow and shoved the list down *mid-gesture*, so a drag
// begun at the top of an unscrolled list came up a row short (once the
// container is scrolled, scroll anchoring hides it, which is why it read
// as intermittent). It now lives inside the row that is always there.
export function SelectionActions(
  props: {
    count: number;
    allMode: boolean;
    total: number;
    onEdit: () => void;
    // onAddToCollection is offered only for an explicit id selection (not
    // "all matching"), since collections take an explicit file-id list.
    onAddToCollection?: () => void;
    // onRemove drops the selection from the collection being viewed —
    // CollectionView's own action, offered nowhere else. Distinct from
    // onDelete: it changes membership, not bytes, so it sits with the
    // ordinary actions rather than behind the destructive separator.
    onRemove?: () => void;
    // onOrganize is offered only when the caller can write the active
    // library and it has a structure template (see App).
    onOrganize?: () => void;
    // onSetDate is offered only when the caller can write the active
    // library (no structure template needed — see App).
    onSetDate?: () => void;
    // onRefresh is offered on the same terms as onSetDate — a re-read can
    // itself write (a backfilled date, a normalized container), so it
    // needs write access but no structure template.
    onRefresh?: () => void;
    // onValidate runs "Check files for damage" over the selection, on the
    // same terms as onRefresh (a changed file is re-read, nothing else is
    // written).
    onValidate?: () => void;
    // onMovConvert remuxes .mov files to .mp4 (video/audio copied, never
    // re-encoded), so it is offered on the same byte-touching terms as
    // onMove/onDelete rather than onRefresh's lighter one — see App.
    onMovConvert?: () => void;
    // onMove is offered on the same terms as onDelete — it touches bytes,
    // so it needs a mounted, writable library (see App). Unlike organize it
    // needs no structure template: the destination is chosen, not rendered.
    onMove?: () => void;
    // onConvert re-encodes photos, so it is offered on the same terms as
    // onDelete (it touches bytes) plus a photo in the selection. App also
    // drops the format the selection is already in — see convertFormats.
    onConvert?: (format: "heic" | "jpeg") => void;
    // convertFormats bounds which targets onConvert may be called with.
    convertFormats?: ("heic" | "jpeg")[];
    // onTranscribe runs a batch speech-to-text pass, offered on the same
    // byte-touching terms as onConvert, plus a video/audio file in the
    // selection — a photo has no audio track. See App.transcribeCandidate.
    onTranscribe?: () => void;
    // onEncodeApply runs a batch h265 re-encode against a stored profile
    // (video cutter item stage 5), offered on the same byte-touching terms
    // as onTranscribe, plus a video file in the selection — an encoding
    // profile has no meaning for audio or photos. See App.encodeApplyCandidate.
    onEncodeApply?: () => void;
    // onArtworkLookup opens "Artwork Lookup…" (TC-0228): offered when the
    // selection holds audio, lookups are on and the caller can write a
    // library; one file opens the one-file dialog, more the bulk run (see
    // routeLookup).
    onArtworkLookup?: () => void;
    // onDownload saves the selection as one ZIP.
    onDownload?: () => void;
    // onDelete is offered only when the caller can write the active
    // library AND it is mounted — deleting touches bytes (see App).
    onDelete?: () => void;
    onClear: () => void;
  },
) {
  const {
    count,
    allMode,
    total,
    onEdit,
    onAddToCollection,
    onRemove,
    onOrganize,
    onSetDate,
    onRefresh,
    onValidate,
    onMovConvert,
    onMove,
    onConvert,
    convertFormats = [],
    onTranscribe,
    onEncodeApply,
    onArtworkLookup,
    onDownload,
    onDelete,
    onClear,
  } = props;
  return (
    <>
      <span className="sel-count">
        {allMode ? `All ${total} matching selected` : `${count} selected`}
      </span>
      <select
        className="sel-action"
        value=""
        onChange={(e) => {
          if (e.target.value === "edit") onEdit();
          else if (e.target.value === "collection") onAddToCollection?.();
          else if (e.target.value === "remove") onRemove?.();
          else if (e.target.value === "organize") onOrganize?.();
          else if (e.target.value === "setdate") onSetDate?.();
          else if (e.target.value === "refresh") onRefresh?.();
          else if (e.target.value === "validate") onValidate?.();
          else if (e.target.value === "movconvert") onMovConvert?.();
          else if (e.target.value === "move") onMove?.();
          else if (e.target.value === "convert-heic") onConvert?.("heic");
          else if (e.target.value === "convert-jpeg") onConvert?.("jpeg");
          else if (e.target.value === "transcribe") onTranscribe?.();
          else if (e.target.value === "encode") onEncodeApply?.();
          else if (e.target.value === "artwork") onArtworkLookup?.();
          else if (e.target.value === "download") onDownload?.();
          else if (e.target.value === "delete") onDelete?.();
        }}
      >
        <option value="">Actions…</option>
        {onDownload && <option value="download">Download…</option>}
        <option value="edit">Edit metadata…</option>
        {onAddToCollection && !allMode && (
          <option value="collection">Add to collection…</option>
        )}
        {onRemove && <option value="remove">Remove from collection</option>}
        {onOrganize && <option value="organize">Organize…</option>}
        {onSetDate && <option value="setdate">Set date from file time…</option>}
        {onRefresh && <option value="refresh">Refresh metadata from file…</option>}
        {onValidate && <option value="validate">Validate (check for damage)…</option>}
        {onMovConvert && <option value="movconvert">Convert to MP4…</option>}
        {onMove && <option value="move">Move to folder…</option>}
        {onConvert &&
          convertFormats.map((f) => (
            <option key={f} value={`convert-${f}`}>
              Convert to {f === "heic" ? "HEIC" : "JPEG"}…
            </option>
          ))}
        {onTranscribe && <option value="transcribe">Transcribe speech to text…</option>}
        {onEncodeApply && <option value="encode">Encode…</option>}
        {onArtworkLookup && <option value="artwork">Artwork Lookup…</option>}
        {/* Last, behind a separator: a destructive entry should not sit
            flush against the others in a list people scan quickly. */}
        {onDelete && <option disabled>──────────</option>}
        {onDelete && <option value="delete">Delete…</option>}
      </select>
      <button onClick={onClear}>Clear</button>
    </>
  );
}

// BatchOutcome reports what a bulk action actually did: the tally, then the
// skipped and failed lists. Skips are collapsed and failures are open,
// because a skip is usually expected ("already in place") while a failure
// is the thing the user opened the modal to find out about.
//
// Shared by organize, delete and move, which had drifted into three
// byte-identical copies differing only in the verb. `labels` maps the
// machine status codes of the calling action onto prose; a code with no
// entry falls through to itself, so a new server-side status degrades to
// something readable rather than blank.
export function BatchOutcome({
  verb,
  count,
  requested,
  skipped,
  failed,
  labels,
  children,
}: {
  verb: string;
  count: number;
  requested: number;
  skipped: BatchItem[];
  failed: BatchItem[];
  labels: Record<string, string>;
  children?: React.ReactNode;
}) {
  return (
    <div className="edit-form">
      <div className="bulk-note">
        {verb} <b>{count}</b> of {requested} file(s).
        {children}
      </div>
      {skipped.length > 0 && (
        <details>
          <summary>{skipped.length} skipped</summary>
          <ul className="batch-list">
            {skipped.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> — {labels[s.reason] ?? s.reason}
              </li>
            ))}
          </ul>
        </details>
      )}
      {failed.length > 0 && (
        <details open>
          <summary>{failed.length} failed</summary>
          <ul className="batch-list">
            {failed.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> — {s.reason}
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}

// JobQueueHint is the one line every detached-batch modal (encode, convert,
// transcribe) shows while its pass is running: closing the dialog does not
// stop the pass, and this is where to find it again — the Job Queue page
// (TC-0132),
// reachable from the Jobs button in the topbar. A plain hash link, like the
// other in-app cross-links (e.g. "Add a library" in App.tsx) — no need to
// thread App's navigate() through three unrelated modals for this.
export function JobQueueHint() {
  return (
    <div className="bulk-note muted">
      Closing this dialog does not stop it — track it any time from{" "}
      <a href="#/settings/jobs">Job Queue</a> (or the Jobs button at the top).
    </div>
  );
}

// TableSelection is the row-selection API the browse view passes to
// FileTable (checkboxes + "select all matching"). Absent = no selection.
export interface TableSelection {
  isSelected: (id: string) => boolean;
  allLoaded: boolean; // every loaded row selected
  someLoaded: boolean; // at least one loaded row selected
  toggleAll: () => void;
  // setRange replaces the selection with `base` (loaded ids), then sets
  // every row between fromId and toId in loaded order to `on`. It is the
  // single write path for rows: a plain click is the one-row case
  // (from === to), so there is no second way to flip a checkbox that
  // could drift from this one. An "all" selection demotes to ids, as
  // toggleAll does.
  setRange: (base: ReadonlySet<string>, fromId: string, toId: string, on: boolean) => void;
  mode: "ids" | "all";
  total: number; // total matching (across pages)
  onSelectAllMatching: () => void;
}

// HeaderCheck is a tri-state checkbox (indeterminate isn't a JSX prop).
// Exported for the library page's trash list, which is a selectable table
// of its own without being a FileTable.
export function HeaderCheck({
  checked,
  indeterminate,
  onChange,
}: {
  checked: boolean;
  indeterminate: boolean;
  onChange: () => void;
}) {
  const ref = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (ref.current) ref.current.indeterminate = indeterminate && !checked;
  }, [indeterminate, checked]);
  return <input ref={ref} type="checkbox" checked={checked} onChange={onChange} />;
}

// SelectAllBanner escalates a full-page selection to the whole result set:
// it appears once every loaded row/tile is picked and more match than are
// loaded, and becomes a note once "all matching" is in effect. Shared by
// the list and grid views so both can drive the same bulk actions.
function SelectAllBanner({
  selection,
  loaded,
}: {
  selection?: TableSelection;
  loaded: number;
}) {
  if (!selection) return null;
  if (selection.mode === "all")
    return <div className="select-all-banner">All {selection.total} matching files selected.</div>;
  if (!selection.allLoaded || selection.total <= loaded) return null;
  return (
    <div className="select-all-banner">
      All {loaded} on this page selected.
      <button onClick={selection.onSelectAllMatching}>
        Select all {selection.total} matching
      </button>
    </div>
  );
}

export function FileTable({
  files,
  onOpen,
  selection,
  prefix,
  columns,
  sort,
  onSort,
}: {
  files: MediaFile[];
  // Index as in MediaGrid: the row's offset in the result set, which is
  // the cursor position a session opened from this row starts at.
  onOpen: (id: string, index: number) => void;
  selection?: TableSelection;
  prefix?: string;
  // sort reflects the server-side ordering currently in effect (undefined
  // = the server default, library then path). onSort requests a new one;
  // omit it to render an unsortable table.
  sort?: { key: string; desc: boolean };
  onSort?: (key: SortKey, desc: boolean) => void;
  columns: string[];
}) {
  // Resolve the requested column keys to their defs, dropping any unknown
  // key so a stale/invalid selection never crashes the table.
  const cols = columns.map((key) => ({ key, def: COLUMN_DEFS[key] })).filter((c) => c.def);
  const [widths, setWidths] = useState<Record<string, number>>(loadWidths);
  const range = useRangeSelect(files, selection);

  const startResize = (key: string, e: React.MouseEvent) => {
    e.preventDefault();
    e.stopPropagation();
    const startX = e.clientX;
    const startW = widths[key] ?? 120;
    const move = (ev: MouseEvent) =>
      setWidths((w) => {
        const next = { ...w, [key]: Math.max(50, startW + ev.clientX - startX) };
        localStorage.setItem(WIDTHS_KEY, JSON.stringify(next));
        return next;
      });
    const up = () => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  // Sorting is server-side: clicking a header re-runs the query ordered
  // by that key, so it orders the whole result set rather than only the
  // rows already paged in. Clicking the active key flips direction.
  const clickSort = (key?: SortKey) => {
    if (!key || !onSort) return;
    onSort(key, sort?.key === key && !sort.desc);
  };

  if (files.length === 0) return <div className="empty">No files match.</div>;

  return (
    <>
      <SelectAllBanner selection={selection} loaded={files.length} />
      <table className={joinClass("files", range.dragging ? "range-dragging" : undefined)}>
        <colgroup>
          {selection && <col style={{ width: 34 }} />}
          {cols.map((c) => (
            <col key={c.key} style={widths[c.key] ? { width: widths[c.key] } : undefined} />
          ))}
        </colgroup>
        <thead>
          <tr>
            {selection && (
              <th className="sel">
                <HeaderCheck
                  checked={selection.allLoaded}
                  indeterminate={selection.someLoaded}
                  onChange={selection.toggleAll}
                />
              </th>
            )}
            {cols.map(({ key, def }) => (
              <th
                key={key}
                className={
                  (def.numeric ? "num" : "") +
                  (sort && sort.key === def.sortKey ? " sorted" : "") +
                  (def.sortKey && onSort ? " sortable" : "")
                }
                onClick={() => clickSort(def.sortKey)}
                title={def.headerTitle}
              >
                {def.label}
                {sort && sort.key === def.sortKey ? (sort.desc ? " ↓" : " ↑") : ""}
                <span className="resizer" onMouseDown={(e) => startResize(key, e)} />
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {files.map((f, i) => (
            <tr
              key={f.id}
              {...{ [SEL_ID_ATTR]: f.id }}
              className={selection?.isSelected(f.id) ? "selected" : ""}
              onClick={() => onOpen(f.id, i)}
            >
              {selection && (
                <td
                  className="sel"
                  onClick={(e) => e.stopPropagation()}
                  {...range.gutterProps(f.id)}
                >
                  <input
                    type="checkbox"
                    checked={selection.isSelected(f.id)}
                    // The keyboard path; a pointer-driven change was
                    // already applied by the gutter and is ignored there.
                    onChange={() => range.onCheckboxChange(f.id)}
                  />
                </td>
              )}
              {cols.map(({ key, def }) => (
                <td
                  key={key}
                  className={[def.numeric ? "num" : "", def.cellClass ?? ""].join(" ").trim() || undefined}
                  title={def.title?.(f)}
                >
                  {def.render(f, prefix)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

// EditorTitlebar is a full-page editor's one-row header: Back, the file's
// name (one line, ellipsis, the full name as its tooltip), and the editor's
// own actions (Save) at the right. Pinned like the media view's header
// (.detail-sticky + .detail-titlebar) so Back and Save stay reachable when
// scrolled down. Shared by the chapter and subtitle editors.
export function EditorTitlebar({
  backHref,
  onBack,
  name,
  children,
}: {
  backHref: string;
  onBack: () => void;
  name: string;
  children?: React.ReactNode;
}) {
  return (
    <div className="detail-sticky editor-titlebar-sticky">
      <div className="detail-titlebar editor-titlebar">
        <a className="back" href={backHref} onClick={onBack}>
          ← Back to details
        </a>
        <h2 title={name}>{name}</h2>
        {children}
      </div>
    </div>
  );
}

// GlobeIcon marks every interface-language control (TC-0220). It is
// recognized without reading anything, so someone who cannot read the word
// "Language" in the current interface can still find where to change it.
// Inline SVG, sized to the text it sits beside.
export function GlobeIcon() {
  return (
    <svg className="inline-icon" width="1em" height="1em" viewBox="0 0 24 24" fill="none"
      stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"
      aria-hidden="true">
      <circle cx="12" cy="12" r="10" />
      <ellipse cx="12" cy="12" rx="4" ry="10" />
      <path d="M2 12h20" />
      <path d="M3.5 7h17M3.5 17h17" />
    </svg>
  );
}

// InfoIcon is the ⓘ that opens a page's keyboard-shortcuts dialog (the
// media view's menu row, the chapter editor's hint). Inline SVG: glyphs
// like ⌨ render inconsistently.
export function InfoIcon() {
  return (
    <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor"
      strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <circle cx="12" cy="12" r="10" />
      <path d="M12 16v-5" />
      <path d="M12 8h.01" />
    </svg>
  );
}

export function PencilIcon() {
  return (
    <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
      strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M12 20h9" />
      <path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z" />
    </svg>
  );
}

// SettingsLink opens a library's or collection's settings page: a pencil for
// someone who can change them, an info icon for someone who can only read
// them. The page itself shows no form to a reader, and the server refuses.
export function SettingsLink({ href, name, canEdit }: { href: string; name: string; canEdit: boolean }) {
  const label = `${canEdit ? "Edit settings" : "Details"}: ${name}`;
  return (
    <a className="icon-btn settings-link" href={href} title={label} aria-label={label} draggable={false}>
      {canEdit ? <PencilIcon /> : <InfoIcon />}
    </a>
  );
}
