import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  api,
  Collection,
  DeleteResult,
  Library,
  HOME_SCREEN_EVENT,
  HomeScreen,
  MediaFile,
  MediaKind,
  PhotoFormat,
  SearchParams,
  Selector,
  SessionInfo,
  Unauthorized,
  LayoutEntry,
} from "./api";
import { AccountMenu } from "./admin";
import {
  Breadcrumbs,
  defaultViewForType,
  FileTable,
  Filters,
  GLOBAL_COLUMNS,
  GRID_SIZES,
  GridInfoToggle,
  GridSize,
  GridSizeStepper,
  KindFilter,
  kindsForType,
  loadGridInfo,
  loadGridSize,
  loadView,
  Login,
  MediaGrid,
  MediaList,
  PLAYABLE_KINDS,
  PlayControls,
  resolveColumns,
  librarySort,
  SelectionActions,
  Sidebar,
  TableSelection,
  useTreeState,
  ViewKind,
  ViewSwitcher,
  viewsForType,
} from "./components";
import { BulkEditModal } from "./bulkedit";
import { OrganizeModal } from "./organize";
import { SetDateModal } from "./setdate";
import { DownloadModal } from "./downloadfiles";
import { RefreshModal } from "./refreshfiles";
import { ValidateModal } from "./validatefiles";
import { MovConvertModal } from "./movconvert";
import { DeleteModal } from "./deletefiles";
import { MoveModal } from "./movefiles";
import { UploadModal } from "./uploadfiles";
import { ConvertModal } from "./convertfiles";
import { TranscribeBatchModal } from "./transcribebatch";
import { parseAlbumArtRoute, routeLookup } from "./artworklookup";
import { ArtworkLookupDialog, useArtworkFeature, useArtworkLookup, useArtworkRefresh } from "./artworklookupdialog";
import { ArtworkLookupManyDialog } from "./artworklookupmany";
import { AlbumArtPage } from "./artworkresults";
import { EncodeApplyModal } from "./encodeapply";
import { DuplicatesView } from "./duplicates";
import { ChapterEditor } from "./chapters";
import { ThumbnailPicker } from "./thumbnailpicker";
import { CutRoute } from "./cutroute";
import { SubtitleEditor } from "./subtitles";
import { FileDetail, loadAutoAdvance } from "./detail";
import { PopupPlayer, useAudioSession } from "./popup";
import { LibraryDetail, SettingsFrame, SettingsPage } from "./settings";
import { JobDetailPage } from "./jobs";
import {
  AddToCollectionModal,
  CollectionDetail,
  CollectionView,
  EditCollectionModal,
  SaveSearchModal,
} from "./collections";
import { buildTree, LayoutEdit, toEntries } from "./collectionlayout";
import { firstItem, playSourceLabel } from "./queue";
import { useScrollRestore } from "./scrollrestore";
import { confirmLeave } from "./leaveguard";
import { applyRange } from "./rangeselect";
import {
  dupRedirect,
  fileHash,
  hasActiveQuery,
  parseDupRoute,
  isBrowseRoute,
  isPlayRoute,
  paramsFromHash,
  paramsToHash,
  paramsToSavedQuery,
  savedQueryToParams,
  parseFileRoute,
  parsePlayRoute,
  PlaySession,
  sameParams,
  startPlayHash,
} from "./routes";

const PAGE_SIZE = 200;

// The collection route. Module-level because the saved-search redirect
// effect must run above the session early-returns, where the route-match
// locals are not in scope yet — and two copies of it would drift.
const COLLECTION_ROUTE_RE = /^#\/collections\/([0-9a-f]{24})$/;

// GLOBAL_SCOPE_KEY stands in for "no library" in the per-library
// preference keys, so a cross-library view remembers its own list/grid
// choice and thumbnail size instead of borrowing whichever library was
// browsed last. It is a reserved id: library ids are validated against
// [a-z0-9][a-z0-9_-]* server-side, so no real library can collide with it.
const GLOBAL_SCOPE_KEY = "*all*";

// Selection is the browse-view row selection: an explicit id set, or
// "all matching" (the whole current filter/browse across pages).
type Selection = { mode: "ids"; ids: Set<string> } | { mode: "all"; count: number };

// Tiny hash router: "#/" browse, "#/file/<id>" detail. navigate pushes a
// history entry; replace swaps the current one — used for filter changes,
// so tweaking a filter doesn't bury the previous page under a dozen
// back-button steps.
function useHashRoute(): [string, (h: string) => void, (h: string) => void] {
  const [hash, setHash] = useState(window.location.hash || "#/");
  // The route actually shown, for putting it back when a leave guard
  // (leaveguard.ts) refuses a navigation.
  const shown = useRef(hash);
  useEffect(() => {
    const onChange = () => {
      const next = window.location.hash || "#/";
      if (next === shown.current) return;
      if (!confirmLeave()) {
        // A hash change cannot be cancelled, only undone. replaceState fires
        // no hashchange, so this does not ask a second time.
        history.replaceState(null, "", shown.current);
        return;
      }
      shown.current = next;
      setHash(next);
    };
    window.addEventListener("hashchange", onChange);
    return () => window.removeEventListener("hashchange", onChange);
  }, []);
  const replace = (h: string) => {
    // replaceState fires no hashchange, so the route state is updated here.
    history.replaceState(null, "", h);
    shown.current = h;
    setHash(h);
  };
  return [hash, (h) => (window.location.hash = h), replace];
}

export default function App() {
  // session: undefined = still checking, null = signed out.
  const [session, setSession] = useState<SessionInfo | null>();
  // Shown on the sign-in page after the very first account is created, which
  // is the moment anonymous access ends and the open session with it.
  const [loginNotice, setLoginNotice] = useState<{ text: string; username: string }>();
  // Dismissing the open-mode notice (below) is remembered per browser, not
  // per account — there is no account yet when it matters.
  const [openNoticeDismissed, setOpenNoticeDismissed] = useState(
    () => localStorage.getItem("tc_open_notice_dismissed") === "1"
  );
  const [route, navigate, replaceRoute] = useHashRoute();
  // Filters live in the URL, so a search is linkable and survives reload.
  const [params, setParams] = useState<SearchParams>(() =>
    paramsFromHash(window.location.hash)
  );
  const [quick, setQuick] = useState(
    () => paramsFromHash(window.location.hash).q ?? ""
  );
  const [files, setFiles] = useState<MediaFile[]>([]);
  useArtworkRefresh(files, (fresh) => setFiles((prev) => prev.map((f) => fresh.get(f.id) ?? f)));
  const [total, setTotal] = useState(0);
  // Per-kind counts over the whole match, asked for only where they are
  // needed (a mixed library): they say which play-menu entries the
  // current folder and filters can actually honour, without fetching a
  // single file to find out.
  const [kinds, setKinds] = useState<Record<string, number>>({});
  // Results belong to the library they were fetched from, so switching
  // library drops them *during render* rather than waiting for the next
  // page to arrive. The view (list vs grid) is re-resolved from the new
  // library immediately, so a page left on screen would be the previous
  // library's files laid out under the new library's view — a photo grid
  // firing a thumbnail request per stale file, all of it competing with
  // the query that is about to replace them. Adjusting state in render is
  // the documented way to do this: an effect would clear them only after
  // the browser had already committed those <img> elements and started
  // fetching. Filter and folder changes *within* one library deliberately
  // keep their page, where the stale rows have the same shape as the ones
  // replacing them and clearing would only flicker.
  const [resultsLib, setResultsLib] = useState(params.library);
  if (resultsLib !== params.library) {
    setResultsLib(params.library);
    setFiles([]);
    setTotal(0);
    setKinds({});
  }
  const [libs, setLibs] = useState<Library[]>([]);
  const [collections, setCollections] = useState<Collection[]>([]);
  const [showSaveSearch, setShowSaveSearch] = useState(false);
  // The saved search currently being viewed, if any. Tracked explicitly
  // rather than matched by value, because the moment a filter is tweaked
  // the values stop matching — and that is exactly the state in which we
  // still need to know which search is open, to offer to update it.
  const [openSearch, setOpenSearch] = useState<string | undefined>();
  const [editSearch, setEditSearch] = useState<Collection | undefined>();
  const [showUpload, setShowUpload] = useState(false);
  const [addToColl, setAddToColl] = useState<{ fileIds: string[]; kinds: string[] } | null>(null);
  const [error, setError] = useState("");
  const debounce = useRef<number>();
  // Sidebar tree expansion state lives here (not in Sidebar) so it
  // survives the Sidebar unmounting on the file-detail route.
  const tree = useTreeState();

  useEffect(() => {
    api.session().then(setSession);
  }, []);

  // The pre-split tools routes (#/tools/images …) and a bare
  // #/tools/duplicates land on a real finder page. Replaced, not pushed,
  // so Back does not bounce through the old URL.
  useEffect(() => {
    const to = dupRedirect(route);
    if (to) replaceRoute(to);
  }, [route]);

  const loadLibs = () => api.libraries().then(setLibs).catch(() => {});
  const loadCollections = () => api.collections().then(setCollections).catch(() => {});
  // The user's own groups, order and hidden set (collectionlayout.ts).
  const [layout, setLayout] = useState<LayoutEntry[]>([]);
  const loadLayout = () => api.collectionLayout().then(setLayout).catch(() => {});
  // Saves run one at a time, and each re-reads the layout and the list and
  // applies the edit to those: the server stores the layout whole, so saving
  // this page's copy would undo a change made in another tab. The screen
  // shows the edit at once.
  const layoutSaves = useRef<Promise<void>>(Promise.resolve());
  const layoutPending = useRef(0);
  const editLayout = (edit: LayoutEdit) => {
    setLayout((l) => toEntries(edit(buildTree(l, collections))));
    if (!session?.username) return; // no account to save to
    layoutPending.current++;
    layoutSaves.current = layoutSaves.current.then(async () => {
      let saved: LayoutEntry[] | undefined;
      try {
        const [stored, colls] = await Promise.all([api.collectionLayout(), api.collections()]);
        saved = await api.setCollectionLayout(toEntries(edit(buildTree(stored, colls))));
      } catch (e) {
        alert(`Could not save the collections layout: ${e instanceof Error ? e.message : e}`);
      }
      // Not while a later edit is waiting: this result does not have it yet.
      if (--layoutPending.current > 0) return;
      if (saved) setLayout(saved);
      else loadLayout();
    });
  };
  const collTree = useMemo(() => buildTree(layout, collections), [layout, collections]);
  // Patches one sidebar row in place from a fresher Collection fetched
  // elsewhere (e.g. CollectionView's own GET, which is always live),
  // instead of refetching the whole list. Skips the update — and so the
  // re-render — when nothing actually changed.
  const patchCollection = (c: Collection) =>
    setCollections((prev) =>
      prev.map((x) =>
        x.id === c.id && (x.item_count !== c.item_count ||
          x.total_size !== c.total_size ||
          x.volume_leveling !== c.volume_leveling)
          ? {
              ...x,
              item_count: c.item_count,
              total_size: c.total_size,
              // Read during playback, so a change made elsewhere is picked up.
              volume_leveling: c.volume_leveling,
            }
          : x
      )
    );
  useEffect(() => {
    if (session) {
      loadLibs();
      loadCollections();
      loadLayout();
    }
  }, [session]);

  // homeScreen is the server-wide choice of what the All-libraries home
  // shows before any search. Undefined until read, during which the home
  // shows neither results nor the prompt, so neither flashes before the
  // other. An unreadable setting means the default, newest.
  const [homeScreen, setHomeScreen] = useState<HomeScreen>();
  useEffect(() => {
    if (!session) return;
    let live = true;
    api
      .settings()
      .then((s) => live && setHomeScreen(s.home_screen ?? "newest"))
      .catch(() => live && setHomeScreen("newest"));
    return () => {
      live = false;
    };
  }, [session]);
  useEffect(() => {
    const on = (e: Event) => setHomeScreen((e as CustomEvent<HomeScreen>).detail);
    window.addEventListener(HOME_SCREEN_EVENT, on);
    return () => window.removeEventListener(HOME_SCREEN_EVENT, on);
  }, []);

  const libTypes = Object.fromEntries(libs.map((l) => [l.id, l.type]));
  const libWritable = Object.fromEntries(libs.map((l) => [l.id, l.writable]));
  // libMounted gates features that need the actual file bytes. Any future
  // byte-touching action (download, playlist sync) should check
  // libMounted (available at all) and libWritable (mutations) before
  // offering itself, the way playback/editing do — an offline library is
  // searchable read-only but has no accessible files.
  const libMounted = Object.fromEntries(libs.map((l) => [l.id, l.mounted]));

  // The pop-up audio session lives here — not in the URL and not in a
  // context. The hash describes the *view*, and it cannot describe
  // playback that outlives the route, which is the whole point of this
  // player. App is the only place above every route, and hoisting into it
  // follows `useTreeState`'s precedent; a context would be a new
  // dependency for one consumer.
  //
  // ⚠️ **Above the `session` early returns below.** Placed after them this
  // is a conditionally-called hook, and React fails the whole app with
  // error #310 the moment you sign in — which is exactly what happened.
  const audio = useAudioSession(
    (f) => libMounted[f.library] !== false,
    loadAutoAdvance(),
    (id) => !!collections.find((c) => c.id === id)?.volume_leveling
  );
  const libColumns = Object.fromEntries(
    libs.map((l) => [l.id, resolveColumns(l.type, l.columns)])
  );

  // Browse view state for the selected library. Re-resolved whenever the
  // library changes (or its config loads): stored toggle → admin default →
  // per-type default. Audio has a single view, so the switcher is hidden.
  const currentType = params.library ? libTypes[params.library] : undefined;
  const currentLib = params.library
    ? libs.find((l) => l.id === params.library)
    : undefined;

  // effectiveParams applies the current library's configured default sort
  // when the viewer has not chosen an explicit one. The default lives on the
  // library, not in the URL, so URLs stay clean and Reset (which clears
  // params.sort) re-applies it. It is threaded through the query, the list's
  // sort indicator, and the play/queue entry points so the queue order
  // matches what is shown. A column-header click writes params.sort and
  // overrides this; a stale default (a column that no longer applies to the
  // library's type) is ignored, falling back to the server's library/path order.
  //
  // The default is the server's effective_sort (the library's own, else its
  // type's: newest first), and it is **never applied to a text search**: with
  // search text and no sort the viewer chose, the server ranks by relevance,
  // and sending a sort would replace that ranking with a list of every match by
  // date. A filter without text (rating, keyword, kind) is browsing and gets it.
  //
  // The home (no scope, no filter) with home_screen "newest" lists every
  // readable file newest capture date first — what the Apple client's All
  // Libraries shows — unless the viewer picked a sort.
  const homeNewest = !hasActiveQuery(params) && homeScreen === "newest";
  const effectiveParams = useMemo<SearchParams>(() => {
    if (homeNewest && !params.sort) return { ...params, sort: "date", order: "desc" };
    if (params.sort || params.q?.trim() || !currentLib) return params;
    const s = librarySort(currentLib);
    if (!s) return params;
    return { ...params, sort: s.key, order: s.desc ? "desc" : undefined };
  }, [params, currentLib, homeNewest]);

  // openSearchColl is the saved search currently open, if any — hoisted
  // above the view-scope block below (it's normally computed alongside
  // searchDirty, further down) because an open saved search gets its own
  // view scope there rather than inheriting the library it happens to
  // query.
  const openSearchColl = openSearch
    ? collections.find((c) => c.id === openSearch && c.membership === "dynamic")
    : undefined;

  const [view, setView] = useState<ViewKind>("list");
  const [gridSize, setGridSize] = useState<GridSize>("m");
  const [showInfo, setShowInfo] = useState(true);
  // A cross-library view has no library config to resolve against, so it
  // takes the "mixed" type: its files really can be of any kind, which is
  // exactly what mixed means everywhere else in the app. A saved search
  // gets its own scope key, collection:{id} — the same shape as the Apple
  // client's mm-view:collection:{uuid} default — so opening it neither
  // reads nor overwrites the library's own remembered view, whether the
  // search happens to be scoped to one library or spans all of them.
  const scopeKey = openSearchColl
    ? `collection:${openSearchColl.id}`
    : params.library ?? GLOBAL_SCOPE_KEY;
  const scopeType = openSearchColl
    ? openSearchColl.type
    : params.library
      ? currentType
      : "mixed";
  const scopeDefaultView = openSearchColl ? openSearchColl.default_view : currentLib?.default_view;
  useEffect(() => {
    setView(loadView(scopeKey, scopeDefaultView, scopeType));
    setGridSize(loadGridSize(scopeKey));
    setShowInfo(loadGridInfo(scopeKey));
  }, [scopeKey, scopeDefaultView, scopeType]);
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

  // hasGeo drives the Location (map) filter control: the map plots the
  // geotagged files in scope, so it is only offered when that scope
  // actually has some. Asking the search endpoint for a single has_gps
  // row is far cheaper than /points, which is unpaginated.
  //
  // The probe follows the scope rather than requiring a library. At the
  // cross-library scope it asks unscoped — which is the honest question,
  // since geotagged photos usually live in more than one library and the
  // filter is most useful precisely there.
  //
  // Gating on data rather than on library type is deliberate and predates
  // this: it is what makes a photo library with no geotags not offer the
  // control, and what lets a video library that *does* have geotags offer
  // it. Only an audio-only scope is ruled out up front, since no audio
  // file carries coordinates and the request would always come back 0.
  const [hasGeo, setHasGeo] = useState(false);
  useEffect(() => {
    if (!session || !kindsForType(scopeType).some((k) => k !== "audio")) {
      setHasGeo(false);
      return;
    }
    let live = true;
    api
      .search({
        ...(params.library ? { library: params.library } : {}),
        ...(params.libraries ? { libraries: params.libraries } : {}),
        has_gps: "true",
        limit: "1",
      })
      .then((r) => live && setHasGeo(r.total > 0))
      .catch(() => live && setHasGeo(false));
    return () => {
      live = false;
    };
  }, [session, params.library, params.libraries, scopeType]);

  // loadPage fetches one page; append grows the current result set for
  // "load more", otherwise it replaces (a fresh query).
  // Only a library that can hold several kinds needs the count map; for
  // any other, the library type already says which kinds are possible.
  // Requests are not cancellable, so each one is stamped and only the
  // newest may write the results: switching library twice in quick
  // succession must not let the first query's response land on top of the
  // second's, which would put one library's files under another's view —
  // the same mismatch the reset above exists to prevent.
  const wantKinds = currentType === "mixed";
  const reqGen = useRef(0);
  const loadPage = useCallback(
    (p: SearchParams, offset: number, append: boolean) => {
      const gen = ++reqGen.current;
      api
        .search({
          ...p,
          ...(wantKinds ? { with_kinds: "1" } : {}),
          limit: String(PAGE_SIZE),
          offset: String(offset),
        })
        .then((r) => {
          if (reqGen.current !== gen) return;
          setFiles((prev) => (append ? [...prev, ...r.results] : r.results));
          setTotal(r.total);
          setKinds(r.kinds ?? {});
          setError("");
        })
        .catch((e) => {
          if (reqGen.current !== gen) return;
          if (e instanceof Unauthorized) setSession(null);
          else setError(String(e.message ?? e));
        });
    },
    [wantKinds]
  );

  useEffect(() => {
    if (!session) return;
    if (hasActiveQuery(params) || homeNewest) loadPage(effectiveParams, 0, false);
    else {
      // Clearing the query also supersedes whatever is still in flight.
      reqGen.current++;
      setFiles([]);
      setTotal(0);
      setKinds({});
      setError("");
    }
  }, [session, params, effectiveParams, loadPage, homeNewest]);

  // Row selection for bulk actions. Cleared on any new query.
  const [selection, setSelection] = useState<Selection>({ mode: "ids", ids: new Set() });
  const [bulkSel, setBulkSel] = useState<Selector | null>(null);
  const [organizeSel, setOrganizeSel] = useState<Selector | null>(null);
  const [setDateSel, setSetDateSel] = useState<Selector | null>(null);
  const [refreshSel, setRefreshSel] = useState<Selector | null>(null);
  const [downloadSel, setDownloadSel] = useState<Selector | null>(null);
  const [validateSel, setValidateSel] = useState<Selector | null>(null);
  const [movConvertSel, setMovConvertSel] = useState<Selector | null>(null);
  const [deleteSel, setDeleteSel] = useState<Selector | null>(null);
  // The move modal also needs the library the files came from (to tell an
  // intra-library move from a cross-library one), snapshotted alongside the
  // selector so navigating underneath the modal cannot change it.
  const [moveSel, setMoveSel] = useState<{ selector: Selector; library: string } | null>(null);
  // The convert modal is opened per target format, so the format is
  // snapshotted alongside the selector rather than chosen inside the
  // dialog — the action the user picked already named it.
  const [convertSel, setConvertSel] =
    useState<{ selector: Selector; format: PhotoFormat } | null>(null);
  const [transcribeSel, setTranscribeSel] = useState<Selector | null>(null);
  const [encodeApplySel, setEncodeApplySel] = useState<Selector | null>(null);
  // "Artwork Lookup…" (TC-0228): one audio file opens the one-file dialog,
  // more the bulk run (routeLookup). Snapshotted like the others.
  const [artOne, setArtOne] = useState<MediaFile | null>(null);
  const [artManySel, setArtManySel] = useState<Selector | null>(null);
  // Whether the caller can write any library: the Album art entry and the
  // lookup actions need write access (Revision §1).
  const canWriteAny =
    !!session && (session.admin || Object.values(session.roles ?? {}).includes("admin"));
  // On: the selection bar offers the entry. The feature (on or off): the
  // Album art page explains it while off.
  const artworkLookup = useArtworkLookup(canWriteAny);
  const artworkFeature = useArtworkFeature(canWriteAny);
  useEffect(() => setSelection({ mode: "ids", ids: new Set() }), [params]);

  const fileIds = files.map((f) => f.id);
  const selCount = selection.mode === "all" ? selection.count : selection.ids.size;
  const clearSelection = () => setSelection({ mode: "ids", ids: new Set() });

  // Keep the sticky column headers pinned just below the (also sticky)
  // browse header — the browse bar plus the search/filter row — by
  // publishing its live height as --browse-bar-h on the scroll container.
  // It wraps on a narrow window and grows when "More filters" opens, so
  // its height is measured rather than assumed.
  const contentRef = useRef<HTMLDivElement>(null);
  const collContentRef = useRef<HTMLDivElement>(null);
  // A callback ref, not useRef: the effect below has to run exactly when
  // the bar mounts and unmounts. Keyed off a dep list it silently missed
  // the mount — the bar does not exist on the first render (the session is
  // still resolving), and neither selCount nor view changes afterwards, so
  // the height was never published and the column headers pinned at 0,
  // underneath the bar.
  const [browseBar, setBrowseBar] = useState<HTMLDivElement | null>(null);
  // Remember where the list was when opening a file, so "Back to results"
  // returns to the same spot instead of the top. Keyed by the view's route,
  // so a new query starts fresh. The browse and collection scroll
  // containers each get their own.
  const browseScroll = useScrollRestore(route, contentRef);
  const collScroll = useScrollRestore(route, collContentRef);
  useLayoutEffect(() => {
    const root = document.documentElement;
    if (!browseBar) {
      root.style.removeProperty("--browse-bar-h");
      return;
    }
    const sync = () =>
      root.style.setProperty("--browse-bar-h", `${browseBar.offsetHeight}px`);
    sync();
    const ro = new ResizeObserver(sync);
    ro.observe(browseBar);
    return () => {
      ro.disconnect();
      root.style.removeProperty("--browse-bar-h");
    };
  }, [browseBar]);
  const tableSelection: TableSelection = {
    mode: selection.mode,
    total,
    isSelected: (id) => selection.mode === "all" || selection.ids.has(id),
    allLoaded:
      files.length > 0 &&
      (selection.mode === "all" || fileIds.every((id) => selection.ids.has(id))),
    someLoaded: selection.mode === "all" || fileIds.some((id) => selection.ids.has(id)),
    setRange: (base, fromId, toId, on) =>
      setSelection({ mode: "ids", ids: applyRange(base, fileIds, fromId, toId, on) }),
    toggleAll: () =>
      setSelection((sel) => {
        const all =
          sel.mode !== "all" && files.length > 0 && fileIds.every((id) => sel.ids.has(id));
        if (sel.mode === "all" || all) return { mode: "ids", ids: new Set() };
        const base = sel.mode === "ids" ? new Set(sel.ids) : new Set<string>();
        fileIds.forEach((id) => base.add(id));
        return { mode: "ids", ids: base };
      }),
    onSelectAllMatching: () => setSelection({ mode: "all", count: total }),
  };
  // Snapshot the selector when opening the bulk modal so its summary
  // fetch isn't retriggered by unrelated re-renders.
  const openBulk = () =>
    setBulkSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openOrganize = () =>
    setOrganizeSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openSetDate = () =>
    setSetDateSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openDownload = () =>
    setDownloadSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openRefresh = () =>
    setRefreshSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openValidate = () =>
    setValidateSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openMovConvert = () =>
    setMovConvertSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openDelete = () =>
    setDeleteSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openMove = () =>
    setMoveSel({
      selector: selection.mode === "all" ? { query: params } : { ids: [...selection.ids] },
      library: params.library ?? "",
    });
  const openConvert = (format: PhotoFormat) =>
    setConvertSel({
      selector: selection.mode === "all" ? { query: params } : { ids: [...selection.ids] },
      format,
    });
  const openTranscribeBatch = () =>
    setTranscribeSel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openEncodeApply = () =>
    setEncodeApplySel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  const openArtworkLookup = () => {
    const r = routeLookup(
      selection.mode === "all"
        ? { mode: "all", count: selection.count }
        : { mode: "ids", ids: [...selection.ids] },
      files
    );
    if (r.kind === "one") setArtOne(r.file);
    else if (r.kind === "many")
      setArtManySel(selection.mode === "all" ? { query: params } : { ids: [...selection.ids] });
  };

  // The kinds actually present in the selection — never the library type,
  // which is "mixed" for a library holding several. A single-kind library
  // answers straight from the type; otherwise read the selected files. A
  // selection spanning kinds is fine now: it simply needs a mixed collection,
  // which is what the modal filters for.
  const selectionKinds = (): string[] => {
    const libKinds = kindsForType(currentType);
    if (libKinds.length === 1) return libKinds;
    const chosen =
      selection.mode === "ids" ? files.filter((f) => selection.ids.has(f.id)) : files;
    return [...new Set(chosen.map((f) => f.type))].filter(Boolean);
  };

  // Libraries this caller may move files *into*. Library.writable reports
  // that the mount is read-write, not that the caller has permission —
  // /api/libraries filters only on read access — so the role check is done
  // here, mirroring identity.canWrite (internal/server/auth.go). It matters
  // more for a destination than for the other actions: an unwritable
  // destination library fails the whole request with 403 rather than
  // showing up as a per-file status.
  const uploadTargets = (): Library[] =>
    libs.filter(
      (l) =>
        l.mounted &&
        l.writable &&
        !!session &&
        (session.admin || session.roles?.[l.id] === "admin")
    );

  const moveTargets = (): Library[] => {
    const kinds = selectionKinds();
    return libs.filter(
      (l) =>
        l.mounted &&
        l.writable &&
        !!session &&
        (session.admin || session.roles?.[l.id] === "admin") &&
        kinds.every((k) => kindsForType(l.type).includes(k))
    );
  };

  // Conversion targets worth offering for the current selection. Photos
  // only — a video's conversion is `tidecomb convert`, a different and lossless
  // operation — and a format is dropped when every selected photo is
  // already in it, since re-encoding those is pure quality loss. In "all
  // matching" mode this can only read the loaded rows, which is why the
  // server still decides per file.
  const convertFormats = (): PhotoFormat[] => {
    const chosen =
      selection.mode === "ids" ? files.filter((f) => selection.ids.has(f.id)) : files;
    const photos = chosen.filter((f) => f.type === "photo");
    if (photos.length === 0) return [];
    const allMatch = (re: RegExp) => photos.every((f) => re.test(f.path));
    const out: PhotoFormat[] = [];
    if (!allMatch(/\.(heic|heif)$/i)) out.push("heic");
    if (!allMatch(/\.jpe?g$/i)) out.push("jpeg");
    return out;
  };

  // Whether the batch transcribe action is worth offering for the current
  // selection: any video or audio file. A photo has no audio track. Same
  // "all matching" limitation as convertFormats — the server still decides
  // per file (container, readiness) either way.
  const transcribeCandidate = (): boolean => {
    const kinds = selectionKinds();
    return kinds.includes("video") || kinds.includes("audio");
  };

  // Whether applying an encoding profile is worth offering: any video file
  // in the selection — an encoding profile is video-first (video cutter
  // item stage 4/5), so it has no meaning for audio or photos. Same "all
  // matching" limitation as transcribeCandidate: the server still decides
  // per file (container, streams) either way.
  const encodeApplyCandidate = (): boolean => selectionKinds().includes("video");

  // Whether "Artwork Lookup…" is worth offering: lookups on, and audio in
  // the selection (one file of another kind offers nothing). The server
  // still decides per file: art-less audio in libraries the caller writes.
  const artworkCandidate = (): boolean =>
    !!artworkLookup &&
    routeLookup(
      selection.mode === "all"
        ? { mode: "all", count: selection.count }
        : { mode: "ids", ids: [...selection.ids] },
      files
    ).kind !== "none";

  // browseHash is the current results view as a URL — used by every
  // "back to results" link so returning from a detail page restores the
  // filters rather than dropping to an empty browse.
  const browseHash = paramsToHash(params);

  // playKinds is what the play menu may offer over the current view.
  // Two honest drivers, per library type: a single-kind library's type
  // already answers it exactly, and a mixed one needs real counts over
  // the *current* result set so no entry appears for a kind this folder
  // or filter holds none of. An explicit ?kind= narrows it further —
  // the menu should never offer to play what the view has filtered out.
  const playKinds = (
    wantKinds
      ? Object.keys(kinds).filter((k) => kinds[k] > 0)
      : kindsForType(currentType)
  )
    .filter((k) => PLAYABLE_KINDS.includes(k))
    .filter((k) => !params.kind || params.kind === k);

  const updateParams = (p: SearchParams) => {
    setParams(p);
    // A detail page owns its own URL; it can refresh params (after an
    // edit) without yanking the user back to the results.
    if (route.startsWith("#/file/")) return;
    const h = paramsToHash(p);
    // Changing a filter rewrites the current entry; arriving from another
    // route (a collection, say) pushes one, so Back still leaves.
    if (isBrowseRoute(route)) replaceRoute(h);
    else navigate(h);
  };

  // A dynamic collection is a saved search, and its natural surface is the
  // browse view with its criteria hydrated — not the curated item list
  // CollectionView renders, which has no columns, no grid and no paging.
  // The redirect lives here rather than at the click so a pasted or
  // reloaded #/collections/{id} lands in the same place.
  //
  // It must sit above the session early-returns below: a hook that only
  // runs once a session exists changes the hook order between renders,
  // which React rejects outright (error #310).
  const collRouteID = route.match(COLLECTION_ROUTE_RE)?.[1];
  useEffect(() => {
    if (!collRouteID) return;
    const c = collections.find((x) => x.id === collRouteID);
    if (!c || c.membership !== "dynamic") return;
    const p = savedQueryToParams(c.query);
    setOpenSearch(c.id);
    setParams(p);
    replaceRoute(paramsToHash(p));
  }, [collRouteID, collections]);

  // Back/forward (and a pasted link) drive the filters from the URL.
  // Guarded by sameParams so our own replaceRoute doesn't loop.
  useEffect(() => {
    if (!isBrowseRoute(route)) return;
    const p = paramsFromHash(route);
    if (sameParams(p, params)) return;
    setParams(p);
    setQuick(p.q ?? "");
  }, [route]);

  // onQuick debounces typing into params.q. Clearing (the ✕ button or
  // Escape, both of which pass "") drops the filter immediately rather
  // than waiting out the debounce.
  const onQuick = (text: string) => {
    setQuick(text);
    window.clearTimeout(debounce.current);
    if (text === "") {
      updateParams({ ...params, q: undefined });
      return;
    }
    debounce.current = window.setTimeout(
      () => updateParams({ ...params, q: text }),
      300
    );
  };

  // onSort re-runs the query ordered by a column. Sorting is server-side,
  // so it orders every match rather than just the loaded page.
  const onSort = (key: string, desc: boolean) =>
    updateParams({ ...params, sort: key, order: desc ? "desc" : undefined });

  // Picking something to browse from the sidebar.
  //
  // **Changing library clears the filters.** They were chosen against a
  // different set of files and usually mean nothing in the new one — a geo
  // filter carried out of a photo saved search into a video library matches
  // nothing at all, and an empty grid reads as a broken library rather than
  // as an active filter, especially with the advanced panel collapsed.
  //
  // **Leaving a saved search always clears**, whichever library is picked
  // and even if it is the same one. A saved search sets the whole filter bar
  // when it opens: those criteria *are* the search, not filters the user
  // built up, so they should not outlive it. Without this, opening a global
  // saved search and then clicking "All libraries" kept every criterion,
  // because the library id had not actually changed.
  //
  // **Changing folder inside the same library keeps them.** Narrowing an
  // already-filtered view by directory is the case worth protecting, and it
  // is the one place the old behaviour was right.
  const onBrowse = (library?: string, prefix?: string) => {
    const sameLibrary = (library || "") === (params.library || "");
    if (sameLibrary && !openSearch) {
      updateParams({ ...params, library, path_prefix: prefix || undefined });
      return;
    }
    setQuick("");
    setOpenSearch(undefined);
    updateParams({ library, path_prefix: prefix || undefined });
  };

  // Reset clears all filters, the quick search and the sort, keeping the
  // browsed library/directory context. Column widths (persisted
  // separately) are intentionally preserved.
  const onReset = () => {
    setQuick("");
    setOpenSearch(undefined);
    // via updateParams, so the cleared filters reach the URL too.
    updateParams({ library: params.library, path_prefix: params.path_prefix });
  };

  if (session === undefined) return null;
  if (!session)
    return (
      <Login
        notice={loginNotice?.text}
        initialUsername={loginNotice?.username}
        onSuccess={(s) => {
          setLoginNotice(undefined);
          setSession(s);
        }}
      />
    );

  // switchSession applies an identity change (impersonation start/stop):
  // browse state is reset because the new identity may not see the same
  // libraries.
  // The first account switches anonymous access off for good, so the session
  // the admin was using stops working. Say so on the sign-in page, with the
  // new username filled in, instead of leaving a page that quietly stops
  // loading.
  const firstAccountCreated = (username: string) => {
    setLoginNotice({
      text: `Account "${username}" was created. Anonymous access is now off, so sign in with it to continue.`,
      username,
    });
    setQuick("");
    setParams({});
    setSession(null);
    navigate("#/");
  };

  const switchSession = (s: SessionInfo) => {
    setQuick("");
    setParams({});
    setSession(s);
    navigate("#/");
  };

  // A user can reach the Library settings page if they are a global admin
  // or hold admin (writable) on at least one library — the same rule that
  // gates add/edit/delete there.
  const canManageLibraries =
    !!session && (session.admin || libs.some((l) => l.writable));

  // #/play is an entry URL, not a surface: a menu entry can name the
  // source and the seed but not a file id it has not fetched yet, so the
  // resolver below looks up the first item and replaces itself with the
  // canonical #/file/{id}?… URL.
  const playing = isPlayRoute(route) ? parsePlayRoute(route) : undefined;
  // One parse for all four file routes — plain or collection-scoped,
  // file or chapter editor — each of which may carry a play session.
  const fileRoute = parseFileRoute(route);
  // An optional ?section= names a block to scroll to (Album art's link to
  // Setup's Online integrations).
  const settingsMatch = route.match(/^#\/settings(?:\/([a-z]+))?(?:\?section=[a-z-]+)?$/);
  const libraryMatch = route.match(/^#\/libraries\/([a-z0-9][a-z0-9_-]*)$/);
  // The collection Settings drill-in — distinct from COLLECTION_ROUTE_RE
  // (#/collections/{id}), which browses the collection's items.
  const collectionSettingsMatch = route.match(
    /^#\/settings\/collections\/([0-9a-f]{24})$/
  );
  // The job detail drill-in (job-queue tracker item stage 5) — like
  // collectionSettingsMatch, distinct from settingsMatch because that
  // regex's group is anchored to a single path segment of lowercase
  // letters only (finding 10) and so can never match a second segment. A
  // job id is "<kind>:<scope>" (jobs.go), reaching the hash
  // encodeURIComponent'd (JobQueuePage's row links), so it is decoded back
  // here rather than matched as bare characters.
  const jobSettingsMatch = route.match(/^#\/settings\/jobs\/([^/]+)$/);
  const collectionMatch = route.match(COLLECTION_ROUTE_RE);
  const dupRoute = parseDupRoute(route);
  const albumArtRoute = parseAlbumArtRoute(route);

  // Whether the filter bar still matches what the open saved search
  // (openSearchColl, hoisted above with the view-scope block) stores.
  // "Dirty" is what turns Save into Update: adjusting the filters of a
  // saved search should be able to change that search, not only spawn
  // another one.
  const searchDirty =
    !!openSearchColl &&
    paramsToSavedQuery(params) !== paramsToSavedQuery(savedQueryToParams(openSearchColl.query));
  // openFile starts a session over the current browse results at the row
  // that was clicked, so prev/next work from an ordinary click rather
  // than only from the play menu.
  const openFile = (id: string, index: number) =>
    navigate(fileHash({ id, session: { params: effectiveParams, index } }));

  // Where a file page's Back link goes. A session carries the view it was
  // started from, so a pasted or reloaded link still returns somewhere
  // sensible even though this component's own browse state is empty. The
  // shuffle keys come off first: "Back to results" must not land on a
  // randomly ordered list, and a seedless sort=random would have the
  // server roll a fresh one.
  const fileBackHref = (() => {
    if (!fileRoute) return browseHash;
    if (fileRoute.collection) return `#/collections/${fileRoute.collection}`;
    if (!fileRoute.session) return browseHash;
    const p = { ...fileRoute.session.params, seed: undefined };
    if (p.sort === "random") {
      p.sort = undefined;
      p.order = undefined;
    }
    return paramsToHash(p);
  })();
  const backLabelFor = (s?: PlaySession) =>
    s ? playSourceLabel(s.params) : "Back to results";

  return (
    <>
      {audio.portal}
      <div className="topbar">
        <a href="#/" className="home-btn" aria-label="Home">
          <svg
            width="20"
            height="20"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
            strokeLinejoin="round"
            aria-hidden="true"
          >
            <path d="M3 9l9-7 9 7v11a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z" />
            <path d="M9 22V12h6v10" />
          </svg>
        </a>
        {/* Not a link: this is the app name, not a second way home. It will
            change once the app is rebranded. */}
        <span className="brand">
          Tidecomb<span className="brand-sub"> Media Server</span>
        </span>
        <div className="topbar-right">
          {session.impersonating && (
            <span className="impersonation">
              Viewing as <b>{session.username}</b>
              <button
                onClick={() =>
                  api.stopImpersonating().then(switchSession).catch(() => {})
                }
              >
                Stop
              </button>
            </span>
          )}
          {uploadTargets().length > 0 && (
            <button className="upload-btn" onClick={() => setShowUpload(true)}>
              Upload
            </button>
          )}
          {/* Job Queue button (job-queue tracker item stage 6): the direct
              route to "what is running right now" from anywhere in the app,
              not gated on write access anywhere — the Job Queue page itself
              isn't (GET /api/jobs is s.auth, not adminOnly), and every
              detached batch modal now points back here too (JobQueueHint,
              components.tsx). */}
          <button className="upload-btn" onClick={() => navigate("#/settings/jobs")}>
            Jobs
          </button>
          {(session.username || session.admin) && (
            <AccountMenu session={session} onSignedOut={() => setSession(null)} />
          )}
        </div>
      </div>
      {/* Only a genuine open-mode identity has no username at all (a
          token-login session is named "token") — this is "anonymous" from
          the account menu, spelled out with what it means and a way to
          stop being anonymous. Dismissible: open mode is a deliberately
          supported permanent setup for local/single-user use, not
          something to nag about forever. */}
      {!session.username && !openNoticeDismissed && (
        <div className="notice open-mode-notice">
          <span>
            Running without a login — anyone on this machine has full access.
          </span>
          <div className="notice-actions">
            <a href="#/settings/users">Set up an account</a>
            <button
              onClick={() => {
                localStorage.setItem("tc_open_notice_dismissed", "1");
                setOpenNoticeDismissed(true);
              }}
            >
              Dismiss
            </button>
          </div>
        </div>
      )}
      {playing ? (
        <div className="main">
          <div className="content">
            <PlayRedirect
              session={playing}
              libMounted={libMounted}
              onResolved={replaceRoute}
              backHref={
                playing.collection ? `#/collections/${playing.collection}` : browseHash
              }
              backLabel={playSourceLabel(playing.params, playing.collection)}
            />
          </div>
        </div>
      ) : settingsMatch ? (
        <div className="main">
          <div className="content">
            <SettingsPage
              libs={libs}
              session={session}
              onSession={switchSession}
              onFirstAccount={firstAccountCreated}
              onLibrariesChanged={loadLibs}
              onCollectionsChanged={loadCollections}
              layout={layout}
              onEditLayout={session.username ? editLayout : undefined}
              section={settingsMatch[1]}
            />
          </div>
        </div>
      ) : libraryMatch ? (
        <div className="main">
          <div className="content">
            <SettingsFrame session={session} active="libraries">
              <LibraryDetail
                lib={libs.find((l) => l.id === libraryMatch[1])}
                canManage={session.admin}
                onChanged={loadLibs}
                onBack={() => navigate("#/settings/libraries")}
              />
            </SettingsFrame>
          </div>
        </div>
      ) : collectionSettingsMatch ? (
        <div className="main">
          <div className="content">
            <CollectionDetail
              collection={collections.find((c) => c.id === collectionSettingsMatch[1])}
              onChanged={loadCollections}
              onBack={() => navigate("#/settings/collections")}
            />
          </div>
        </div>
      ) : jobSettingsMatch ? (
        <div className="main">
          <div className="content">
            <JobDetailPage id={decodeURIComponent(jobSettingsMatch[1])} />
          </div>
        </div>
      ) : fileRoute?.chapters ? (
        <div className="main">
          <div className="content">
            <ChapterEditor
              id={fileRoute.id}
              libs={libs}
              libTypes={libTypes}
              libWritable={libWritable}
              libMounted={libMounted}
              session={session}
              // Back to the file, session and all, so editing chapters
              // mid-queue does not cost you your place.
              onBack={() => navigate(fileHash({ ...fileRoute, chapters: false }))}
              backHref={fileHash({ ...fileRoute, chapters: false })}
              onSaved={(updated) =>
                setFiles((prev) =>
                  prev.map((f) => (f.id === updated.id ? updated : f))
                )
              }
            />
          </div>
        </div>
      ) : fileRoute?.thumbnail ? (
        <div className="main">
          <div className="content">
            <ThumbnailPicker
              id={fileRoute.id}
              libTypes={libTypes}
              libWritable={libWritable}
              libMounted={libMounted}
              session={session}
              // Back to the file, session and all, so picking a
              // thumbnail mid-queue does not cost you your place.
              onBack={() => navigate(fileHash({ ...fileRoute, thumbnail: false }))}
              backHref={fileHash({ ...fileRoute, thumbnail: false })}
              onSaved={(updated) =>
                setFiles((prev) =>
                  prev.map((f) => (f.id === updated.id ? updated : f))
                )
              }
            />
          </div>
        </div>
      ) : fileRoute?.cut ? (
        <div className="main">
          <div className="content">
            <CutRoute
              id={fileRoute.id}
              libTypes={libTypes}
              libWritable={libWritable}
              libMounted={libMounted}
              session={session}
              // Back to the file, session and all, so cutting mid-queue
              // does not cost you your place.
              onBack={() => navigate(fileHash({ ...fileRoute, cut: false }))}
              backHref={fileHash({ ...fileRoute, cut: false })}
              onSaved={(updated) =>
                setFiles((prev) =>
                  prev.map((f) => (f.id === updated.id ? updated : f))
                )
              }
            />
          </div>
        </div>
      ) : fileRoute?.subtitles ? (
        <div className="main">
          <div className="content">
            <SubtitleEditor
              id={fileRoute.id}
              libTypes={libTypes}
              libWritable={libWritable}
              libMounted={libMounted}
              session={session}
              // Back to the file, session and all, so editing subtitles
              // mid-queue does not cost you your place.
              onBack={() => navigate(fileHash({ ...fileRoute, subtitles: false }))}
              backHref={fileHash({ ...fileRoute, subtitles: false })}
              onSaved={(updated) =>
                setFiles((prev) =>
                  prev.map((f) => (f.id === updated.id ? updated : f))
                )
              }
            />
          </div>
        </div>
      ) : fileRoute ? (
        <div className="main">
          <div className="content">
            <FileDetail
              audio={audio}
              id={fileRoute.id}
              libs={libs}
              libTypes={libTypes}
              libWritable={libWritable}
              libMounted={libMounted}
              session={session}
              play={fileRoute.session}
              // The collection this page was opened from, which swaps
              // Delete… for Remove from collection in its File menu.
              collection={fileRoute.collection ?? fileRoute.session?.collection}
              // replace, not push: Back leaves the session rather than
              // walking the queue backwards one history entry per item.
              onStep={replaceRoute}
              onBack={() => navigate(fileBackHref)}
              backHref={fileBackHref}
              backLabel={
                fileRoute.collection ? "Back to collection" : backLabelFor(fileRoute.session)
              }
              chaptersHref={fileHash({ ...fileRoute, chapters: true })}
              thumbnailHref={fileHash({ ...fileRoute, thumbnail: true })}
              cutHref={fileHash({ ...fileRoute, cut: true })}
              subtitlesHref={fileHash({ ...fileRoute, subtitles: true })}
              onFileUpdated={(updated) =>
                setFiles((prev) =>
                  prev.map((f) => (f.id === updated.id ? updated : f))
                )
              }
              onFileDeleted={(deletedId) => {
                // Drop the row in place (mirrors the list-view delete's
                // clean path) so returning to the list doesn't show a
                // phantom that 404s on click.
                setFiles((prev) => prev.filter((f) => f.id !== deletedId));
                setTotal((t) => Math.max(0, t - 1));
                if (params.library) {
                  tree.refreshLibrary(params.library);
                  loadCollections();
                }
              }}
            />
          </div>
        </div>
      ) : dupRoute ? (
        <div className="main">
          <Sidebar
            libs={libs}
            params={params}
            tree={tree}
            onBrowse={onBrowse}
            collections={collTree}
            onEditLayout={editLayout}
            onOpenCollection={(id) => navigate(`#/collections/${id}`)}
            canManageLibraries={canManageLibraries}
            activeTool={dupRoute}
            albumArt={{ show: canWriteAny }}
          />
          <div className="content">
            <DuplicatesView
              mode={dupRoute.mode}
              noun={dupRoute.noun}
              libs={libs}
              session={session}
              onNavigate={navigate}
            />
          </div>
        </div>
      ) : albumArtRoute ? (
        <div className="main">
          <Sidebar
            libs={libs}
            params={params}
            tree={tree}
            onBrowse={onBrowse}
            collections={collTree}
            onEditLayout={editLayout}
            onOpenCollection={(id) => navigate(`#/collections/${id}`)}
            canManageLibraries={canManageLibraries}
            albumArt={{ show: canWriteAny, active: true }}
          />
          <div className="content">
            <AlbumArtPage
              route={albumArtRoute}
              feature={canWriteAny ? artworkFeature : null}
              libs={libs}
              session={session}
              onNavigate={navigate}
            />
          </div>
        </div>
      ) : collectionMatch ? (
        <div className="main">
          <Sidebar
            libs={libs}
            params={params}
            tree={tree}
            onBrowse={onBrowse}
            collections={collTree}
            onEditLayout={editLayout}
            activeCollectionId={collectionMatch[1]}
            onOpenCollection={(id) => navigate(`#/collections/${id}`)}
            canManageLibraries={canManageLibraries}
            albumArt={{ show: canWriteAny }}
          />
          <div className="content" ref={collContentRef} onScroll={collScroll.onScroll}>
            <CollectionView
              id={collectionMatch[1]}
              session={session}
              libs={libs}
              onChanged={loadCollections}
              onCollectionInfo={patchCollection}
              onBack={() => navigate(browseHash)}
            />
          </div>
        </div>
      ) : (
        <div className="main">
          <Sidebar
            libs={libs}
            params={params}
            tree={tree}
            onBrowse={onBrowse}
            collections={collTree}
            onEditLayout={editLayout}
            onOpenCollection={(id) => navigate(`#/collections/${id}`)}
            canManageLibraries={canManageLibraries}
            albumArt={{ show: canWriteAny }}
          />
          <div className="content" ref={contentRef} onScroll={browseScroll.onScroll}>
            {libs.length === 0 ? (
              <div className="empty placeholder">
                <p>No libraries yet.</p>
                {canManageLibraries ? (
                  <p>
                    <a href="#/settings/libraries">Add a library</a> to start
                    scanning your media.
                  </p>
                ) : (
                  <p>Ask an admin to add one.</p>
                )}
              </div>
            ) : (
              <>
                {/* One control row, always present. The breadcrumb trail and
                    the view controls share it because the crumbs rarely reach
                    half the width; the selection actions now share it too,
                    replacing the view controls while rows are selected. They
                    used to arrive as a bar of their own, which made the first
                    selection insert a row and shove the list down under the
                    pointer that was still dragging over it. Nothing enters or
                    leaves flow here — only what the row holds changes. On a
                    narrow screen the row wraps, which is the stacked layout it
                    replaced. */}
                {/* The browse bar and the search/filter row pin together, as
                    one sticky header: refining or clearing a search 200 rows
                    down a list must not mean scrolling back to the top first.
                    The wrapper is what gets measured for --browse-bar-h, so
                    the table's column headers pin below both. */}
                <div className="browse-head" ref={setBrowseBar}>
                <div className={`browse-bar${selCount > 0 ? " selecting" : ""}`}>
                  {openSearchColl ? (
                    // A saved search replaces the trail: it is a scope in
                    // its own right, and its criteria (not a folder path)
                    // are what produced these rows.
                    <div className="breadcrumbs">
                      <span className="crumb current">
                        🔍 {openSearchColl.name}
                        {searchDirty && <span className="saved-dirty"> · edited</span>}
                      </span>
                      {searchDirty && (
                        <button
                          className="link-btn saved-update"
                          title="Store the current filters as this saved search's criteria"
                          onClick={() => {
                            api
                              .updateCollection(openSearchColl.id, {
                                query: paramsToSavedQuery(params),
                              })
                              .then(loadCollections)
                              .catch((e) => setError(String(e.message ?? e)));
                          }}
                        >
                          Update
                        </button>
                      )}
                      {/* A saved search has no CollectionView to manage it
                          from — its surface is this browse view — so
                          rename and delete live here. Without them a saved
                          search could be created and never got rid of. */}
                      <button
                        className="link-btn saved-update"
                        title="Rename this saved search"
                        onClick={() => setEditSearch(openSearchColl)}
                      >
                        Edit
                      </button>
                      {openSearchColl.is_owner && (
                        <button
                          className="link-btn saved-update"
                          title="Delete this saved search"
                          onClick={() => {
                            if (!confirm(`Delete the saved search "${openSearchColl.name}"?`)) return;
                            api
                              .deleteCollection(openSearchColl.id)
                              .then(() => {
                                setOpenSearch(undefined);
                                loadCollections();
                              })
                              .catch((e) => setError(String(e.message ?? e)));
                          }}
                        >
                          Delete
                        </button>
                      )}
                    </div>
                  ) : params.library ? (
                    <Breadcrumbs
                      libName={libs.find((l) => l.id === params.library)?.name ?? params.library}
                      prefix={params.path_prefix}
                      onNavigate={(p) =>
                        updateParams({
                          ...params,
                          library: params.library,
                          path_prefix: p || undefined,
                        })
                      }
                    />
                  ) : (
                    // No library chosen is a cross-library search, which has
                    // no trail to draw — but the row still says what the
                    // results are scoped to rather than sitting empty.
                    <div className="breadcrumbs">
                      <span className="crumb current">All libraries</span>
                    </div>
                  )}
                  <div className="browse-bar-controls">
                    {selCount > 0 ? (
                      <SelectionActions
                        count={selCount}
                        allMode={selection.mode === "all"}
                        total={total}
                        onEdit={openBulk}
                        onAddToCollection={() =>
                          setAddToColl({
                            fileIds: selection.mode === "ids" ? [...selection.ids] : [],
                            kinds: selectionKinds(),
                          })
                        }
                        onOrganize={
                          currentLib && currentLib.writable && currentLib.structure
                            ? openOrganize
                            : undefined
                        }
                        onSetDate={
                          currentLib && currentLib.writable ? openSetDate : undefined
                        }
                        onDownload={openDownload}
                        onRefresh={
                          // Unlike the byte-touching actions below, this
                          // never needs a currentLib: it only reads the
                          // file and rewrites its DB record, and the
                          // backend already resolves each file's own
                          // library editability and reports blocked ones
                          // individually in the summary — exactly what a
                          // selection spanning libraries (or made from
                          // cross-library search, with no currentLib at
                          // all) needs.
                          openRefresh
                        }
                        onValidate={
                          // Same terms as onRefresh, for the same reason:
                          // the backend gates each file's library itself.
                          openValidate
                        }
                        onMovConvert={
                          // Byte-touching, like move/delete/convert — not
                          // onRefresh's lighter gate, since this remuxes
                          // the file, not just re-reads it.
                          currentLib && currentLib.writable && currentLib.mounted
                            ? openMovConvert
                            : undefined
                        }
                        onMove={
                          // Same gate as delete (it touches bytes), and it needs
                          // somewhere to move to — but not a structure template,
                          // which is the whole point of a chosen destination.
                          currentLib && currentLib.writable && currentLib.mounted && moveTargets().length > 0
                            ? openMove
                            : undefined
                        }
                        onConvert={
                          // Same byte-touching gate as delete, plus a photo in
                          // the selection that is not already in every format
                          // on offer.
                          currentLib &&
                          currentLib.writable &&
                          currentLib.mounted &&
                          convertFormats().length > 0
                            ? openConvert
                            : undefined
                        }
                        convertFormats={convertFormats()}
                        onTranscribe={
                          // Same byte-touching gate as convert, plus a
                          // video/audio file in the selection.
                          currentLib &&
                          currentLib.writable &&
                          currentLib.mounted &&
                          transcribeCandidate()
                            ? openTranscribeBatch
                            : undefined
                        }
                        onArtworkLookup={artworkCandidate() ? openArtworkLookup : undefined}
                        onEncodeApply={
                          // Same byte-touching gate as transcribe, plus a
                          // video file in the selection. With no current
                          // library (a cross-library search) it is still
                          // offered: the plan resolves each file's own
                          // library (libDeletable) and reports an offline
                          // or read-only one per file, like onRefresh.
                          (!currentLib || (currentLib.writable && currentLib.mounted)) &&
                          encodeApplyCandidate()
                            ? openEncodeApply
                            : undefined
                        }
                        onDelete={
                          // Deleting touches bytes, so unlike organize/setdate
                          // this checks mounted as well as writable. With no
                          // current library (a cross-library search) it is
                          // still offered, like onEncodeApply: the plan
                          // resolves each file's own library (libDeletable)
                          // and reports an offline or read-only one per file.
                          !currentLib || (currentLib.writable && currentLib.mounted)
                            ? openDelete
                            : undefined
                        }
                        onClear={clearSelection}
                      />
                    ) : (
                      <>
                        {/* Deliberately not under the view-switcher
                            condition below. An audio library has a single
                            view, so gating the row on "more than one view"
                            would leave it with no controls row at all —
                            and audio is the type that will want shuffle
                            most once it has a player. It renders nothing
                            when the view holds no playable kind.

                            None of these are gated on a library any more:
                            a cross-library result set is a view like any
                            other, and the play cursor is (source params,
                            seed, index), which never needed one. */}
                        <PlayControls
                          kinds={playKinds}
                          onPlay={(kind, random) =>
                            navigate(startPlayHash({ params: effectiveParams }, kind, random))
                          }
                        />
                        {view === "grid" && (
                          <>
                            <GridSizeStepper size={gridSize} onChange={onGridSizeChange} />
                            <GridInfoToggle on={showInfo} onChange={onGridInfoChange} />
                          </>
                        )}
                        {viewsForType(scopeType).length > 1 && (
                          <ViewSwitcher view={view} onChange={onViewChange} />
                        )}
                      </>
                    )}
                  </div>
                </div>
                <Filters
                  params={params}
                  count={hasActiveQuery(params) || homeNewest ? total : undefined}
                  hasGeo={hasGeo}
                  libName={currentLib?.name}
                  quick={quick}
                  onQuick={onQuick}
                  onChange={updateParams}
                  onReset={onReset}
                  onSaveSearch={() => setShowSaveSearch(true)}
                />
                </div>
                {error && <div className="empty">{error}</div>}
                {kindsForType(scopeType).length > 1 && (
                  <KindFilter
                    kinds={kindsForType(scopeType)}
                    value={params.kind}
                    onChange={(kind) => updateParams({ ...params, kind })}
                  />
                )}
                {!hasActiveQuery(params) && !homeNewest ? (
                  // Home with home_screen "blank" (or not yet read, which
                  // draws nothing so the prompt cannot flash before the
                  // newest media replace it). The filter bar above is
                  // already live and already scoped to every readable
                  // library, so this is a prompt rather than a dead end —
                  // the placeholder it replaced ("select a library")
                  // described a UI that could not search until you did.
                  homeScreen === "blank" && (
                    <div className="empty placeholder">
                      Search across every library, or pick one on the left to
                      browse it. Filters are scoped to whatever you pick.
                    </div>
                  )
                ) : view === "grid" && viewsForType(scopeType).includes("grid") ? (
                  <MediaGrid
                    files={files}
                    onOpen={openFile}
                    type={scopeType}
                    width={GRID_SIZES[gridSize].w}
                    sizeClass={GRID_SIZES[gridSize].cls}
                    selection={tableSelection}
                    libs={libs}
                    showInfo={showInfo}
                  />
                ) : view === "table" && viewsForType(scopeType).includes("table") ? (
                  <FileTable
                    files={files}
                    onOpen={openFile}
                    selection={tableSelection}
                    prefix={params.path_prefix}
                    columns={
                      (params.library && libColumns[params.library]) ||
                      (params.library
                        ? resolveColumns(libTypes[params.library])
                        : GLOBAL_COLUMNS)
                    }
                    sort={
                      effectiveParams.sort
                        ? { key: effectiveParams.sort, desc: effectiveParams.order === "desc" }
                        : undefined
                    }
                    onSort={onSort}
                  />
                ) : (
                  <MediaList files={files} onOpen={openFile} selection={tableSelection} />
                )}
                {files.length < total && (
                  <div className="load-more">
                    <button onClick={() => loadPage(effectiveParams, files.length, true)}>
                      Load more ({files.length} of {total})
                    </button>
                  </div>
                )}
              </>
            )}
          </div>
        </div>
      )}
      {bulkSel && (
        <BulkEditModal
          selector={bulkSel}
          onClose={() => setBulkSel(null)}
          onDone={() => {
            setBulkSel(null);
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {organizeSel && (
        <OrganizeModal
          selector={organizeSel}
          onClose={() => setOrganizeSel(null)}
          onDone={(movedAny) => {
            setOrganizeSel(null);
            clearSelection();
            loadPage(params, 0, false);
            if (movedAny && params.library) tree.refreshLibrary(params.library);
          }}
        />
      )}
      {convertSel && (
        <ConvertModal
          selector={convertSel.selector}
          format={convertSel.format}
          onClose={() => setConvertSel(null)}
          onDone={(convertedAny) => {
            setConvertSel(null);
            clearSelection();
            // Every converted file changed its name, so the loaded rows and
            // the folder tree are both stale.
            loadPage(params, 0, false);
            if (convertedAny && params.library) tree.refreshLibrary(params.library);
          }}
        />
      )}
      {transcribeSel && (
        <TranscribeBatchModal
          selector={transcribeSel}
          onClose={() => setTranscribeSel(null)}
          onDone={() => {
            setTranscribeSel(null);
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {artOne && artworkLookup && (
        <ArtworkLookupDialog
          file={artOne}
          state={artworkLookup}
          username={session.username}
          onClose={() => setArtOne(null)}
          onApplied={(f) => setFiles((prev) => prev.map((x) => (x.id === f.id ? f : x)))}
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
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {encodeApplySel && (
        <EncodeApplyModal
          selector={encodeApplySel}
          onClose={() => setEncodeApplySel(null)}
          onDone={() => {
            setEncodeApplySel(null);
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {setDateSel && (
        <SetDateModal
          selector={setDateSel}
          onClose={() => setSetDateSel(null)}
          onDone={() => {
            setSetDateSel(null);
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {downloadSel && <DownloadModal selector={downloadSel} onClose={() => setDownloadSel(null)} />}
      {refreshSel && (
        <RefreshModal
          selector={refreshSel}
          onClose={() => setRefreshSel(null)}
          onDone={() => {
            setRefreshSel(null);
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {validateSel && (
        <ValidateModal
          selector={validateSel}
          onClose={() => setValidateSel(null)}
          onDone={(changedAny) => {
            setValidateSel(null);
            clearSelection();
            if (changedAny) loadPage(params, 0, false);
          }}
        />
      )}
      {movConvertSel && (
        <MovConvertModal
          selector={movConvertSel}
          onClose={() => setMovConvertSel(null)}
          onDone={() => {
            setMovConvertSel(null);
            clearSelection();
            loadPage(params, 0, false);
          }}
        />
      )}
      {deleteSel && (
        <DeleteModal
          selector={deleteSel}
          onClose={() => setDeleteSel(null)}
          onDone={(result) => {
            setDeleteSel(null);
            clearSelection();
            // Remove the deleted rows in place rather than refetching page
            // one, which would drop every loaded "Load more" page and drop
            // the user back near the top. Only the clean, id-selected case
            // can be resolved exactly (all requested ids were deleted, and
            // selection ids are always loaded rows); a query-mode delete or
            // any skip/failure falls back to a fresh page-one load.
            const clean = result.failed.length === 0 && result.skipped.length === 0;
            // Which libraries' trees may now be stale. Read before the rows
            // are dropped below: a cross-library delete spans several, and
            // an "all matching" one can only be bounded by the loaded rows.
            const touched = new Set(
              params.library
                ? [params.library]
                : files
                    .filter((f) => !deleteSel.ids || deleteSel.ids.includes(f.id))
                    .map((f) => f.library)
            );
            if (deleteSel.ids && clean) {
              const removed = new Set(deleteSel.ids);
              setFiles((prev) => prev.filter((f) => !removed.has(f.id)));
              setTotal((t) => Math.max(0, t - removed.size));
            } else {
              loadPage(params, 0, false);
            }
            if (result.deleted > 0) {
              // Folder counts change, and membership was purged, so the
              // tree and the collection list are both stale.
              touched.forEach((id) => tree.refreshLibrary(id));
              loadCollections();
              loadLibs(); // the sidebar's file count and size (TC-0238)
            }
          }}
        />
      )}
      {moveSel && (
        <MoveModal
          selector={moveSel.selector}
          libs={moveTargets()}
          sourceLibrary={moveSel.library}
          onClose={() => setMoveSel(null)}
          onDone={(result, destLibrary) => {
            const from = moveSel.library;
            setMoveSel(null);
            clearSelection();
            // Always a fresh page one, unlike delete's in-place row removal:
            // a moved file only leaves the current view when the destination
            // falls outside the active path filter, and the rows that stay
            // are showing a path that just changed. Refetching is the only
            // answer that is right in both cases.
            loadPage(params, 0, false);
            if (result.moved > 0) {
              // Folder counts changed on both sides, and the destination may
              // be a folder that did not exist in the tree until now.
              if (from) tree.refreshLibrary(from);
              if (destLibrary && destLibrary !== from) tree.refreshLibrary(destLibrary);
              loadLibs(); // both libraries' counts moved (TC-0238)
            }
          }}
        />
      )}
      {showUpload && (
        <UploadModal
          libs={uploadTargets()}
          library={
            params.library && uploadTargets().some((l) => l.id === params.library)
              ? params.library
              : uploadTargets()[0]?.id ?? ""
          }
          onClose={() => setShowUpload(false)}
          onDone={(uploadedAny, destLibrary) => {
            setShowUpload(false);
            if (!uploadedAny) return;
            // A committed upload is indexed immediately — no scan — so the
            // list and the folder tree are both stale the moment it lands.
            loadPage(params, 0, false);
            if (destLibrary) tree.refreshLibrary(destLibrary);
            // The sidebar's file count and size come from the library list,
            // which the server now keeps current on every commit (TC-0238).
            loadLibs();
          }}
        />
      )}
      {editSearch && (
        <EditCollectionModal
          collection={editSearch}
          onClose={() => setEditSearch(undefined)}
          onSaved={() => {
            setEditSearch(undefined);
            loadCollections();
          }}
          onFrozen={(c) => {
            // Now static: its natural surface is CollectionView, not this
            // browse view — leaving openSearch set would try to keep
            // rendering it as a saved search that no longer exists.
            setEditSearch(undefined);
            setOpenSearch(undefined);
            loadCollections();
            navigate(`#/collections/${c.id}`);
          }}
        />
      )}
      {showSaveSearch && (
        <SaveSearchModal
          params={effectiveParams}
          libs={libs}
          onClose={() => setShowSaveSearch(false)}
          onCreated={(c) => {
            setShowSaveSearch(false);
            loadCollections();
            navigate(`#/collections/${c.id}`);
          }}
        />
      )}
      {addToColl && (
        <AddToCollectionModal
          fileIds={addToColl.fileIds}
          kinds={addToColl.kinds}
          onClose={() => setAddToColl(null)}
          onAdded={loadCollections}
        />
      )}
      {/* Last, so it floats over whatever route is up. It renders nothing
          until something is actually playing. */}
      <PopupPlayer
        audio={audio}
        onOpen={(f) => navigate(fileHash({ id: f.id }))}
      />
    </>
  );
}

// PlayRedirect turns a #/play entry URL into a real file URL. The menu
// that built it knew the source and the seed but not which file comes
// first — that needs a fetch — so #/play is the one URL a session can be
// named by before anything has been resolved. Once it has, the session
// lives on a canonical #/file/{id}?… URL like every other file view, and
// this route is never seen again.
function PlayRedirect({
  session,
  libMounted,
  onResolved,
  backHref,
  backLabel,
}: {
  session: PlaySession;
  libMounted: Record<string, boolean>;
  onResolved: (hash: string) => void;
  backHref: string;
  backLabel: string;
}) {
  const [error, setError] = useState("");
  const [empty, setEmpty] = useState(false);
  const key = JSON.stringify(session);

  useEffect(() => {
    let alive = true;
    firstItem(session, (f) => libMounted[f.library] !== false)
      .then((first) => {
        if (!alive) return;
        if (!first) {
          setEmpty(true);
          return;
        }
        onResolved(
          fileHash({
            id: first.file.id,
            collection: session.collection,
            session: { ...session, index: first.index },
          })
        );
      })
      .catch((e: Error) => {
        if (alive) setError(String(e.message ?? e));
      });
    return () => {
      alive = false;
    };
    // key covers the session; libMounted is deliberately not a trigger —
    // it only ever relaxes the predicate, and re-resolving on it would
    // re-roll a session that has already moved on.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);

  if (error) return <div className="empty">{error}</div>;
  if (empty) {
    return (
      <div className="detail">
        <a className="back" href={backHref}>
          ← {backLabel}
        </a>
        <div className="empty placeholder">
          Nothing here to play
          {session.params.kind ? ` — no ${session.params.kind} files match this view` : ""}.
        </div>
      </div>
    );
  }
  return <div className="empty">Loading…</div>;
}
