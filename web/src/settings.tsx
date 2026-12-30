// Settings screen: a left navigation of large buttons (Libraries, Users,
// Account) plus the selected section's content. Both the nav and the
// content are access-aware — Users is global-admin only, Libraries is
// visible to any signed-in user (the API already filters libraries to
// what the caller may see, and add/edit/delete are admin-only), and
// Account (change password) is only for a real, non-impersonating account.
import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { languageOptionLabel } from "./languages";
import { ActivitySection } from "./activity";
import { FolderPickerModal } from "./folderpicker";
import { folderNameOf } from "./foldername";
import { ColumnsEditor, FormRow, SaveBar } from "./formparts";
import { useLeaveGuard } from "./leaveguard";
import { paramsToHash } from "./routes";
import {
  api,
  DamagedFiles,
  DeviceToken,
  EncodingProfile,
  ServerInfo,
  StorageStatus,
  formatSize,
  prettyLabel,
  Library,
  LibraryEvent,
  LibraryInput,
  ScanAllStatus,
  ScanMode,
  ScanResult,
  ScanStatus,
  SCAN_ALL_JOB_ID,
  SessionInfo,
  VersionInfo,
  PasswordPolicy,
  Settings,
  HomeScreen,
  HOME_SCREEN_EVENT,
  StructureExample,
  TranscodeMode,
  TrashEntry,
  TrashListing,
  LayoutEntry,
} from "./api";
import {
  AdminPage,
  API_TOKENS_HINT,
  ChangePasswordForm,
  UserLanguageSelect,
} from "./admin";
import { CollectionsPage } from "./collections";
import type { LayoutEdit } from "./collectionlayout";
import { JobQueuePage } from "./jobs";
import { SetupPage } from "./setup";
import {
  DEFAULT_CHAPTER_THUMB_OFFSET,
  MAX_CHAPTER_THUMB_OFFSET,
  chapterThumbOffset,
} from "./chapterthumbs";
import { DEFAULT_THUMB_TIME, formatThumbOffset, parseThumbOffset } from "./thumboffset";
import {
  DEFAULT_HOVER_PREVIEW_FRAMES,
  DEFAULT_HOVER_PREVIEW_INTERVAL_MS,
  HOVER_PREVIEW_WIDTHS,
  MAX_HOVER_PREVIEW_FRAMES,
  MAX_HOVER_PREVIEW_INTERVAL_MS,
  MIN_HOVER_PREVIEW_FRAMES,
  MIN_HOVER_PREVIEW_INTERVAL_MS,
  hoverPreviewFrameCount,
  hoverPreviewIntervalMs,
  hoverPreviewLoopSeconds,
  hoverPreviewWidth,
} from "./hoverpreview";
import {
  availableColumns,
  COLUMN_DEFS,
  defaultColumns,
  defaultViewForType,
  GlobeIcon,
  HeaderCheck,
  kindsForType,
  MenuButton,
  InfoTip,
  MenuItem,
  Modal,
  defaultSortForType,
  resolveColumns,
  sortableColumns,
  ViewKind,
  viewsForType,
} from "./components";

type Section =
  | "users"
  | "libraries"
  | "collections"
  | "jobs"
  | "server"
  | "setup"
  | "account";

// sectionsFor returns the sections this identity may see, in nav order.
function sectionsFor(session: SessionInfo): Section[] {
  // Collections sits beside Libraries for the same reason: the API
  // already scopes the list to what the caller owns or was granted, so
  // there is nothing to gate here — any signed-in session can see (and
  // may have) collections of their own.
  const out: Section[] = ["libraries", "collections"];
  if (session.admin) out.push("users");
  // Job Queue is deliberately not admin-gated the way Server/Setup below
  // are: a non-admin with write access on a library can start an encode
  // or a transcription, and must be able to see it running (and, later,
  // cancel it). It sits beside Server in nav order because the two read as
  // siblings — Server > Maintenance is scheduled jobs, this is on-demand
  // ones — even though a non-admin sees it with neither of its neighbours.
  out.push("jobs");
  // Server health names filesystem paths and helper binaries — operator
  // information, not library information, so global admins only. Setup
  // sits beside it for the same reason and one more: it reports whether
  // this server may open an outbound connection, and is the only place
  // that can be changed.
  if (session.admin) out.push("server", "setup");
  if (
    session.username &&
    session.username !== "token" &&
    !session.impersonating
  )
    out.push("account");
  return out;
}

const LABELS: Record<Section, string> = {
  users: "Users",
  libraries: "Libraries",
  collections: "Collections",
  jobs: "Job Queue",
  server: "Server",
  setup: "Setup",
  account: "Account",
};

export function SettingsPage({
  libs,
  session,
  onSession,
  onFirstAccount,
  onLibrariesChanged,
  onCollectionsChanged,
  layout,
  onEditLayout,
  section,
}: {
  libs: Library[];
  session: SessionInfo;
  onSession: (s: SessionInfo) => void;
  // The first account just replaced anonymous access; the app must sign out.
  onFirstAccount: (username: string) => void;
  onLibrariesChanged: () => void;
  // Refreshes the sidebar's own (cheap, unstatted) collections list after
  // a create/rename/freeze/delete here — the two lists are deliberately
  // separate fetches (see CollectionsPage), not shared state.
  onCollectionsChanged: () => void;
  // The user's arrangement of the collections list; onEditLayout is absent
  // for a session with no account.
  layout: LayoutEntry[];
  onEditLayout?: (edit: LayoutEdit) => void;
  section?: string;
}) {
  const allowed = sectionsFor(session);
  // Resolve the effective section: the requested one if permitted, else
  // the first available (users for admins, libraries otherwise).
  const active: Section =
    allowed.find((s) => s === section) ?? allowed[0] ?? "libraries";

  return (
    <SettingsFrame session={session} active={active}>
      {active === "users" && (
        <AdminPage
          libs={libs}
          session={session}
          onSession={onSession}
          onFirstAccount={onFirstAccount}
        />
      )}
      {active === "libraries" && (
        <LibrariesPage
          libs={libs}
          session={session}
          canManage={session.admin}
          onChanged={onLibrariesChanged}
        />
      )}
      {active === "collections" && (
        <CollectionsPage onChanged={onCollectionsChanged} layout={layout} onEditLayout={onEditLayout} />
      )}
      {active === "jobs" && <JobQueuePage />}
      {active === "server" && <ServerPage />}
      {active === "setup" && <SetupPage />}
      {active === "account" && (
        <AccountSection session={session} onSession={onSession} />
      )}
    </SettingsFrame>
  );
}

// SettingsFrame is the settings layout: the section nav on the left, the
// page on the right. A page reached from a section (a library's own page,
// from Libraries) renders inside it too, with that section highlighted, so
// the nav does not vanish one click into a section.
export function SettingsFrame({
  session,
  active,
  children,
}: {
  session: SessionInfo;
  active: Section;
  children: React.ReactNode;
}) {
  return (
    <div className="settings">
      <nav className="settings-nav">
        {sectionsFor(session).map((s) => (
          <a key={s} href={`#/settings/${s}`} className={s === active ? "active" : ""}>
            {LABELS[s]}
          </a>
        ))}
        <SourceLink />
      </nav>
      <div className="settings-content">{children}</div>
    </div>
  );
}

// SourceLink offers the server's source code and license. It sits in the nav
// rather than on Server because Server is admin-only and the AGPL's offer of
// source is owed to everyone using the server, not just its operator. It
// renders nothing until /api/version answers (and if it never does), so a
// failure costs a missing footer, never an error.
function SourceLink() {
  const [v, setV] = useState<VersionInfo>();
  useEffect(() => {
    let live = true;
    api.version().then((x) => live && setV(x)).catch(() => {});
    return () => {
      live = false;
    };
  }, []);
  if (!v?.source_url) return null;
  return (
    <div className="settings-nav-source">
      <a href={v.source_url} target="_blank" rel="noreferrer">
        Source code
      </a>
      {v.license && <span> · {v.license}</span>}
    </div>
  );
}

// mixed first: it is the default for a new library (see newDraft), and the
// others narrow it.
const TYPES = ["mixed", "video", "photo", "audio"] as const;

// typeCanConvert mirrors config.TypeCanConvert: the library types tidecomb convert
// applies to, and so the ones for which convert_quality is meaningful. That
// is anything holding video or audio — only a photo library has nothing to
// convert.
const typeCanConvert = (type: string) => {
  const kinds = kindsForType(type);
  return kinds.includes("video") || kinds.includes("audio");
};

// typeHasVideo mirrors config.TypeHasVideo: whether a library of this type
// can hold video at all, and so whether hover preview is ever meaningful
// for it. Only video and mixed qualify.
const typeHasVideo = (type: string) => kindsForType(type).includes("video");

// DEFAULT_STRUCTURE mirrors config.DefaultStructure in the backend: the
// suggested destination-path template pre-filled when a type is chosen.
const DEFAULT_STRUCTURE: Record<string, string> = {
  video: "{genre}/{rating}/{artist} - {title}",
  photo: '{year}/{month"/"}{filename}',
  audio: '{album_artist}/{album}/{track" - "}{title}',
  mixed: '{year}/{month"/"}{filename}',
};

// STRUCTURE_PRESETS are the ready-made layouts the Structure picker offers
// per library type; each type's list includes its DEFAULT_STRUCTURE. They are
// only starting points: the pattern stays editable. The server's
// TestStructurePresetsValidate lists the same templates, so update it with
// this table.
const DATE_TREE = '{year}/{month"/"}{filename}';
const STRUCTURE_PRESETS: Record<string, { label: string; template: string }[]> = {
  video: [
    { label: "Genre / Rating / Artist - Title", template: "{genre}/{rating}/{artist} - {title}" },
    { label: "Year / Month", template: DATE_TREE },
    { label: "Genre", template: "{genre}/{filename}" },
  ],
  photo: [
    { label: "Year / Month", template: DATE_TREE },
    { label: "Year", template: "{year}/{filename}" },
  ],
  audio: [
    { label: "Album Artist / Album / Track - Title", template: '{album_artist}/{album}/{track" - "}{title}' },
    {
      label: "Genre / Album Artist / Album / Track - Title",
      template: '{genre}/{album_artist}/{album}/{track" - "}{title}',
    },
  ],
  mixed: [
    { label: "Year / Month", template: DATE_TREE },
    { label: "Year", template: "{year}/{filename}" },
  ],
};

const ID_MAX = 40;
const ID_RE = /^[a-z0-9][a-z0-9_-]*$/;

// slugifyID derives a database-friendly id from a display name: lowercase,
// runs of non-alphanumerics collapsed to '-', edges trimmed. Mirrors the
// CLI's slugifyID.
function slugifyID(name: string): string {
  let s = name.toLowerCase().trim();
  s = s.replace(/^[^a-z0-9]+|[^a-z0-9]+$/g, "");
  s = s.replace(/[^a-z0-9]+/g, "-");
  if (s.length > ID_MAX) s = s.slice(0, ID_MAX).replace(/[-_]+$/, "");
  return s;
}

// Draft is the Add library form's state. An existing library is edited on
// its own page, through LibDraft.
type Draft = LibraryInput;

function newDraft(): Draft {
  return {
    id: "",
    name: "",
    path: "",
    // mixed indexes every kind of media the folder holds, so a first scan
    // finds everything; the user narrows the type if they want one kind.
    type: "mixed",
    structure: DEFAULT_STRUCTURE.mixed,
    // On by default, per the decision: this is a feature a user knows
    // whether they want, offered at creation rather than left to be
    // discovered in a settings page. Ignored (and not sent) for a type
    // that can't hold video — see the submit handler below.
    hover_preview: true,
    chapter_thumbnails: true,
  };
}

// LibrariesPage lists the libraries the caller can see. Admins can add,
// edit, and remove libraries; non-admins see a read-only list.
// SCAN_TIERS are the three scan depths, listed together in the menu so
// they can be compared. The first is what the Scan button runs: repeating
// it here is deliberate redundancy, because otherwise the button is an
// unlabelled third option and nothing says how it differs from the two
// that *are* described.
//
// confirm is the question the dialog asks before starting; the cheap tier
// leaves it empty and runs immediately, like the button.
const SCAN_TIERS: {
  mode: ScanMode;
  label: string;
  description: string;
  confirm?: (name: string, files: string) => string;
}[] = [
  {
    mode: "pending",
    label: "Scan (default)",
    description:
      "Finds new, changed and deleted files. This is what the Scan button runs.",
  },
  {
    mode: "verify",
    // Named for what it finds, not for how it works. The old copy —
    // "catch tag edits that kept the same date and size" — described an
    // accurate condition that a user has no way to evaluate: whether some
    // tool preserved mtime and size is a fact about exiftool -P, not about
    // their library. So the one pass that reads content never ran. The
    // "worth running after…" sentence is the part that earns the click.
    label: "Check files for damage…",
    description:
      "Reads part of every file to find damaged or incomplete media, and tag " +
      "edits made outside the app. Worth running after copying a library, " +
      "restoring a backup, or when a file fails to play.",
    confirm: (name, files) =>
      `Check all ${files} files in ${name} for damage and outside edits? ` +
      `This reads part of every file, so it can take a while.`,
  },
  {
    mode: "all",
    label: "Rebuild all metadata…",
    description: "Re-reads tags from every file, changed or not. Slowest.",
    confirm: (name, files) =>
      `Re-read tags from all ${files} files in ${name}, whether or not they ` +
      `look changed? This is the slowest option.`,
  },
];

// scanLabel is the Scan button's text. A scan can run for many minutes, so
// a running one reports how far along it is rather than a bare spinner.
function scanLabel(s?: ScanStatus): string {
  if (s?.state !== "running") return "Scan";
  if (s.phase === "queued") return "Queued";
  if (s.total > 0) return `Scanning ${Math.floor((s.done / s.total) * 100)}%`;
  return "Scanning…";
}

// summarize renders a finished scan for the page's status line, including
// the meta_pending / unchanged counters the previous UI dropped.
function summarize(s: ScanStatus): string {
  if (s.error) return `Scan failed: ${s.error}`;
  if (!s.result) return "Scan finished.";
  return summarizeResult(s.result);
}

// summarizeResult is summarize's tally line, shared with the scan-all
// summary, which has a result per library but no ScanStatus around it.
function summarizeResult(r: ScanResult): string {
  return (
    `${r.found} files — ${r.added} added, ${r.updated} updated, ` +
    `${r.moved} moved, ${r.purged} purged, ${r.unchanged} unchanged; ` +
    `metadata ${r.meta_updated} of ${r.meta_pending} re-read` +
    (r.meta_failed ? `, ${r.meta_failed} failed` : "") +
    // Outside the metadata clause on purpose: a verify sweep can check
    // every file, re-read none of them, and still be the pass that finds
    // the damage.
    (r.meta_incomplete ? `; ${r.meta_incomplete} incomplete` : "")
  );
}

// useScanStatus owns one library's background scan: starting it, polling
// while it runs, and reporting the outcome exactly once.
//
// It fetches once on mount too, so a scan started from another tab — or
// before this page was opened — is picked up rather than looking idle.
//
// start() must be the only way a scan is launched from here, because
// "expecting an outcome" is a piece of state the poller cannot infer. A
// scan that fails immediately (or finishes between the POST and the first
// poll) is already idle by the time we look, which is indistinguishable
// from "nothing ever ran" unless we recorded that we started one — and
// getting that wrong swallows the outcome silently, reporting neither a
// summary nor an error.
//
// refreshKey re-fetches when it changes: a scan-all starts this library's
// scan server-side, so nothing here launched it, and without a nudge the
// row would sit idle until the page reloads.
function useScanStatus(
  id: string,
  onFinished: (s: ScanStatus) => void,
  refreshKey?: string
) {
  const [status, setStatus] = useState<ScanStatus>();
  const finished = useRef(onFinished);
  finished.current = onFinished;
  const awaitingOutcome = useRef(false);

  const refresh = useCallback(async () => {
    try {
      const s = await api.scanStatus(id);
      if (s.state === "running") {
        awaitingOutcome.current = true;
      } else if (awaitingOutcome.current) {
        awaitingOutcome.current = false;
        finished.current(s);
      }
      setStatus(s);
    } catch {
      // Transient failure (a restart, a dropped connection): keep the last
      // known state and try again on the next tick rather than blanking the
      // row or surfacing a scary error for a poll.
    }
  }, [id]);

  const start = useCallback(
    async (mode: ScanMode) => {
      // Set before awaiting the poll: the scan may already have failed.
      awaitingOutcome.current = true;
      const s = await api.scanLibrary(id, mode);
      setStatus(s);
      refresh();
    },
    [id, refresh]
  );

  useEffect(() => {
    refresh();
  }, [refresh, refreshKey]);

  const running = status?.state === "running";
  useEffect(() => {
    if (!running) return;
    const t = setInterval(refresh, 1500);
    return () => clearInterval(t);
  }, [running, refresh]);

  return { status, start };
}

// LibraryActions is the Scan button plus the ⋯ menu, shared by the library
// list and the library detail page so the two cannot drift apart (they had:
// only the detail page checked whether the library was mounted).
//
// The ⋯ menu holds only the scan tiers: a library's settings and Remove are
// on its own page, not tucked into a menu. The list row omits the menu
// entirely (menu={false}); the deeper tiers are on the detail page, so a
// second copy on the row was just a click that led back to itself.
function LibraryActions({
  lib,
  onFinished,
  onError,
  menu = true,
  refreshKey,
}: {
  lib: Library;
  onFinished: (s: ScanStatus) => void;
  onError: (msg: string) => void;
  menu?: boolean;
  refreshKey?: string;
}) {
  const { status, start } = useScanStatus(lib.id, onFinished, refreshKey);
  const [confirming, setConfirming] = useState<(typeof SCAN_TIERS)[number]>();
  const running = status?.state === "running";
  const offline = !lib.mounted;
  const blocked = running || offline;

  const launch = async (mode: ScanMode) => {
    setConfirming(undefined);
    onError("");
    try {
      await start(mode);
    } catch (e) {
      onError(String((e as Error).message ?? e));
    }
  };

  return (
    <div className="lib-actions">
      {/* The last scan's failure, until the next one runs. Without it a scan
          that indexed nothing reads as an empty library: the error otherwise
          reaches only the page that started it, once (TC-0184). */}
      {!running && status?.error && (
        <span className="badge failed" title={status.error}>
          Last scan failed
        </span>
      )}
      <button
        className="scan-btn"
        disabled={blocked}
        title={offline ? "Library is offline" : undefined}
        onClick={() => launch("pending")}
      >
        {scanLabel(status)}
      </button>
      {menu && (
        <MenuButton label={`Actions for ${lib.name}`}>
          {(close) => (
            <>
              {SCAN_TIERS.map((tier) => (
                <MenuItem
                  key={tier.mode}
                  label={tier.label}
                  description={tier.description}
                  disabled={blocked}
                  onClick={() => {
                    close();
                    // The cheap tier is the same one-click action as the
                    // button; only the expensive ones ask first.
                    if (tier.confirm) setConfirming(tier);
                    else launch(tier.mode);
                  }}
                />
              ))}
            </>
          )}
        </MenuButton>
      )}
      {confirming?.confirm && (
        <Modal title={confirming.label.replace("…", "")} onClose={() => setConfirming(undefined)}>
          <div className="modal-body">
            <p>{confirming.confirm(lib.name, lib.file_count.toLocaleString())}</p>
            <p className="hint">
              It runs in the background — you can leave this page.
            </p>
            <div className="modal-footer">
              <button onClick={() => setConfirming(undefined)}>Cancel</button>
              <button className="primary" onClick={() => launch(confirming.mode)}>
                Start
              </button>
            </div>
          </div>
        </Modal>
      )}
    </div>
  );
}

// ServerPage answers the two questions an operator arrives with: is this
// server healthy, and why did the thing I just tried not work.
//
// Almost everything here is read-only. These are deployment facts — which
// binaries exist, where the log is, whether the scrape endpoint is served —
// and the flags remain the place those are decided, so the page names the flag
// rather than offering a switch that would let the dashboard widen what a
// compose file describes. Two things break that rule, for different reasons:
// Discovery's toggle can only narrow what --announce permits (turn
// advertising off), never widen it, which is what makes a real switch safe
// here. The server's Name is a second, differently-reasoned exception: unlike
// everything else on this page it is not a deployment fact at all — it is a
// user-facing label with no operational meaning and nothing a compose file
// declares — so letting an operator edit it here widens nothing either.
function ServerPage() {
  const [info, setInfo] = useState<ServerInfo>();
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .serverInfo()
      .then((i) => live && setInfo(i))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  if (error) return <div className="admin"><div className="error">{error}</div></div>;
  if (!info) return <div className="admin"><div className="empty">Loading…</div></div>;

  const missing = info.helpers.filter((h) => !h.found && !h.optional);

  return (
    <div className="admin">
      <h2>Server</h2>
      <p className="hint">
        Most of this page is local to this server and set by flags or
        environment variables, not from here — Name, Language and Discovery
        below are the settings you can change.
      </p>

      <ServerNameSetting />
      <LanguageSetting />
      <PasswordPolicySetting />

      <div className="setting-block">
        <h3>Media tools</h3>
        <p className="hint">
          {missing.length > 0
            ? `${missing.length} required tool(s) missing — the features below are unavailable.`
            : "Every required tool was found."}
        </p>
        <table className="files libraries">
          <thead>
            <tr>
              <th>Tool</th>
              <th>Status</th>
              <th>Enables</th>
              <th>Source</th>
            </tr>
          </thead>
          <tbody>
            {info.helpers.map((h) => (
              <tr key={h.name}>
                <td>
                  <code>{h.name}</code>
                  {h.version && <div className="event-kind">{h.version}</div>}
                </td>
                <td className={h.found ? undefined : h.optional ? undefined : "lib-offline"}>
                  {h.found ? "found" : h.optional ? "not installed" : "MISSING"}
                </td>
                <td className="path-dim cell-wrap">
                  {h.enables}
                  {h.optional && !h.found ? " (optional)" : ""}
                </td>
                <td className="path-dim">
                  {h.source_url && (
                    <a href={h.source_url} target="_blank" rel="noreferrer">
                      source
                    </a>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <div className="setting-block">
        <h3>Maintenance</h3>
        {info.jobs.length === 0 ? (
          <p className="hint">
            No scheduled job has run yet. Jobs are recorded the first time they
            fire.
          </p>
        ) : (
          <table className="files libraries">
            <thead>
              <tr>
                <th>Job</th>
                <th>Scope</th>
                <th>Last run</th>
                <th>Last success</th>
              </tr>
            </thead>
            <tbody>
              {info.jobs.map((j) => (
                <tr key={`${j.job}:${j.scope}`}>
                  <td>{j.job}</td>
                  <td>{j.scope || "server"}</td>
                  <td>{j.last_run ? new Date(j.last_run * 1000).toLocaleString() : "—"}</td>
                  <td className={j.last_error ? "lib-offline" : undefined}>
                    {j.last_error
                      ? j.last_error
                      : j.last_ok
                        ? new Date(j.last_ok * 1000).toLocaleString()
                        : "—"}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <SystemPanel database={info.database} thumbCache={info.thumb_cache} disk={info.disk} />

      <HoverCachePanel hoverCache={info.hover_cache} />

      <JobHistorySetting />

      <StoragePanel storage={info.storage} />

      <LogPanel log={info.log} />

      <DiscoverySetting />
      <TranscodeSetting />
      <EncodingProfilesPanel />

      <div className="setting-block">
        <h3>Metrics</h3>
        <p className="hint">
          {info.metrics.enabled ? (
            <>
              Served at <code>{info.metrics.path}</code> to a scraper presenting
              the metrics token. These numbers stay on this server.
            </>
          ) : (
            <>
              Not served. Set <code>{info.metrics.flag}</code> to enable the
              Prometheus endpoint.
            </>
          )}
        </p>
      </div>
    </div>
  );
}

// DiscoverySetting is the mDNS advertisement toggle: whether native clients
// on the local network can find this server without a typed-in address.
//
// It can only narrow what --announce allows, never widen it — the same
// asymmetry as metrics_enabled. That is what makes it safe to expose a
// switch on this otherwise read-only page at all: --announce (and the
// container's/macOS app's own opt-outs) stay the deployment's ceiling, so a
// compose file still fully describes whether a server can be discovered,
// and this only lets an operator go quiet on a network where they would
// rather not announce, without restarting. This page is admin-only already
// (see sectionsFor), so unlike AlwaysCopySetting there is no canManage prop.
//
// announce_available is false on the macOS app on purpose (see api.ts), so
// this checks announce_external first: without it, a Mac being advertised
// by its own menu-bar app would show the generic "set --announce" text,
// which is actively wrong there — setting it would start a second responder
// fighting the app's own Bonjour registration.
//
// When available and enabled, announce_active/announce_error still need
// checking: discovery.Advertise can fail after the checkbox is drawn (a
// firewall, or another process already on UDP 5353 — untested here, but a
// plausible failure on Windows, which unlike macOS has no wrapper of its
// own and just runs this responder directly). Without this, "enabled" and
// "actually advertising" would look identical even when they are not.
// ServerNameSetting is the one deployment-fact-free field on this page: the
// label a multi-server client shows for this server, e.g. in a switcher.
// Defaults to the host name (discovery.InstanceName — the same function the
// mDNS instance name comes from) until the operator overrides it, which
// matters because two machines in one family can share a host name and the
// override is what keeps a switcher readable rather than showing two
// identical rows. See settingsView.ServerName / db.SettingServerName.
function ServerNameSetting() {
  const [settings, setSettings] = useState<Settings>();
  const [draft, setDraft] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => {
        if (!live) return;
        setSettings(s);
        setDraft(s.server_name);
      })
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const save = async () => {
    setBusy(true);
    setError("");
    try {
      const s = await api.updateSettings({ server_name: draft });
      setSettings(s);
      setDraft(s.server_name);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Name</h3>
      <p className="hint">
        Shown by clients that hold several servers, e.g. a switcher. Defaults
        to this machine's host name — clear the field and save to return to
        that default.
      </p>
      {error && <div className="error">{error}</div>}
      {!settings ? (
        <p className="hint">Loading…</p>
      ) : (
        <div className="ack">
          <input
            type="text"
            value={draft}
            disabled={busy}
            onChange={(e) => setDraft(e.target.value)}
          />{" "}
          <button onClick={save} disabled={busy || draft === settings.server_name}>
            {busy ? "Saving…" : "Save"}
          </button>
        </div>
      )}
    </div>
  );
}

// LanguageSetting is the server's language (db.SettingLanguage): the
// interface language for an account on Auto whose browser language is not
// available, and the default language of a new subtitle track. Its choices
// are the server's own list (Settings.languages).
function LanguageSetting() {
  const [value, setValue] = useState<string>();
  const [languages, setLanguages] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => {
        if (!live) return;
        setValue(s.language);
        setLanguages(s.languages ?? [s.language]);
      })
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const change = async (next: string) => {
    const prev = value;
    setBusy(true);
    setError("");
    setValue(next);
    try {
      const s = await api.updateSettings({ language: next });
      setValue(s.language);
    } catch (e) {
      setValue(prev);
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>
        <GlobeIcon />
        Language
      </h3>
      <p className="hint">
        The server's language: the interface language for an account set to
        Auto whose browser language is not available. Only English is
        translated so far. It is also the default language of a new subtitle
        track.
      </p>
      {error && <div className="error">{error}</div>}
      <select
        value={value ?? ""}
        disabled={value === undefined || busy || languages.length < 2}
        onChange={(e) => change(e.target.value)}
      >
        {languages.map((code) => (
          <option key={code} value={code}>
            {languageOptionLabel(code)}
          </option>
        ))}
      </select>
    </div>
  );
}

function DiscoverySetting() {
  const [settings, setSettings] = useState<Settings>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setSettings(s))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const toggle = async (next: boolean) => {
    if (!settings) return;
    setBusy(true);
    setError("");
    // Optimistic, then corrected from the response, same as AlwaysCopySetting.
    setSettings({ ...settings, announce_enabled: next });
    try {
      const s = await api.updateSettings({ announce_enabled: next });
      setSettings(s);
    } catch (e) {
      setSettings({ ...settings, announce_enabled: !next });
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Discovery</h3>
      {error && <div className="error">{error}</div>}
      {!settings ? (
        <p className="hint">Loading…</p>
      ) : settings.announce_external ? (
        <p className="hint">
          Advertised by the app that started this server (its own Bonjour
          registration, not this responder) — on the macOS app, use its menu
          bar's "Share on Local Network" toggle to change it, not this page.
        </p>
      ) : !settings.announce_available ? (
        <p className="hint">
          Not advertised. This server was started with{" "}
          <code>--announce=false</code>, or is bound to a loopback address
          only — set <code>--announce</code> to allow it.
        </p>
      ) : (
        <>
          <p className="hint">
            Lets native clients on the local network find this server
            without typing an address.
          </p>
          <label className="ack">
            <input
              type="checkbox"
              checked={settings.announce_enabled}
              disabled={busy}
              onChange={(e) => toggle(e.target.checked)}
            />{" "}
            Advertise on the local network (mDNS)
          </label>
          {settings.announce_enabled && !settings.announce_active && settings.announce_error && (
            <p className="error">
              Enabled, but not actually advertising: {settings.announce_error}
            </p>
          )}
        </>
      )}
    </div>
  );
}

// TranscodeSetting is the video transcode fallback's control and its
// running cost.
//
// ⚠️ **This is the one feature that contradicts the project's low-hardware
// position, and the page says so rather than letting an operator discover
// it.** Everything else this server does is deliberately cheap and direct
// play — which every working client uses — is a plain byte-range read. A
// file whose video codec the client cannot decode has to be re-encoded
// live, at roughly a CPU-heavy encode per viewer.
//
// Hence three positions rather than a checkbox. "Remux only" is not a
// slower "off": files that fail on their container or their audio track
// cost a remux and work on hardware that could never re-encode anything,
// so a Raspberry Pi can serve those and decline the rest. Offering only
// on/off would force that machine to choose between stalling badly and
// losing a feature it can afford.
//
// Narrow-only, like the mDNS and metrics switches: --transcode-fallback is
// the deployment's ceiling and this can only move down from it, so a
// compose file still fully describes the most a server will ever spend.
function TranscodeSetting() {
  const [settings, setSettings] = useState<Settings | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setSettings(s))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const choose = async (next: TranscodeMode) => {
    if (!settings) return;
    setBusy(true);
    setError("");
    try {
      // No optimistic update, unlike the toggles above: the server
      // resolves the flag against the choice, so the mode that comes back
      // is not always the one just picked — narrowing a copy-only
      // deployment to "full" leaves it on copy. Showing the click and then
      // correcting it would read as the control fighting the user.
      setSettings(await api.updateSettings({ transcode_mode: next }));
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  const t = settings?.transcode;
  return (
    <div className="setting-block">
      <h3>Video transcoding</h3>
      {error && <div className="error">{error}</div>}
      {!t ? (
        <p className="hint">Loading…</p>
      ) : (
        <>
          <p className="hint">
            Only used when a client cannot play a file <em>directly</em>.
            Direct play is a plain byte-range read and is never affected by
            this. Re-encoding a file's video costs roughly one busy CPU per
            viewer watching such a file; files that fail only on their
            container or their audio track are remuxed instead and cost
            almost nothing. A low-powered machine can serve the cheap cases
            and should not be expected to serve the expensive one.
          </p>
          {!t.ready && (
            <p className="error">
              Unavailable on this server: it needs ffmpeg and a cache
              directory. The choice below is remembered but does nothing
              until both exist.
            </p>
          )}
          {(["full", "copy", "off"] as const).map((m) => (
            <label className="ack" key={m}>
              <input
                type="radio"
                name="transcode-mode"
                checked={t.mode === m}
                // A mode the flag forbids is offered as disabled rather
                // than hidden, so the ceiling is visible instead of a
                // missing option that looks like a bug.
                //
                // ⚠️ Greater-than, not less-than. Only a mode MORE
                // permissive than the flag's ceiling is refused; narrowing
                // is always allowed, which is the entire point of the
                // setting. The first cut had this backwards and disabled
                // every option below the ceiling — caught by looking at the
                // rendered page, not by any test.
                disabled={busy || modeRank(m) > modeRank(t.available)}
                onChange={() => choose(m)}
              />{" "}
              {m === "full"
                ? `Remux and re-encode (up to ${t.max_height}p, ${t.sessions} at a time)`
                : m === "copy"
                  ? "Remux only — no video re-encoding"
                  : "Off — a file that fails to play stays failed"}
            </label>
          ))}
          {t.available !== "full" && (
            <p className="hint">
              This server was started with{" "}
              <code>--transcode-fallback={t.available}</code>, so nothing
              above that is offered.
            </p>
          )}
          {t.stored === "" && (
            <p className="hint">Following <code>--transcode-fallback</code>.</p>
          )}
          <p className="hint">
            Running now: {t.encoding} of {t.sessions} re-encoding,{" "}
            {t.copying} of {t.copy_limit} remuxing.
          </p>
        </>
      )}
    </div>
  );
}

// modeRank orders the transcode modes by how much they permit, so the UI
// can grey out anything above the flag's ceiling. Mirrors the server's own
// ordering; kept as a function rather than an inline comparison because
// which direction is "more" is not obvious from the strings.
function modeRank(m: TranscodeMode): number {
  return m === "full" ? 2 : m === "copy" ? 1 : 0;
}

// codecLabel/audioBitrateLabel spell out what an empty (default) value
// actually means, so the list never shows a blank cell for a profile
// nobody has touched since creating it. crf has no such default any more
// (decision 3 of the encode UI overhaul tracker item: it is always an
// explicit number now, not a named tier), so there is no qualityLabel to
// pair with it — the table shows the number directly.
function codecLabel(c: EncodingProfile["codec"]): string {
  return c === "" || c === "h265" ? "H.265 / HEVC" : "H.264 / AVC";
}
function audioBitrateLabel(b: EncodingProfile["audio_bitrate"]): string {
  return b === "" ? "192k (default)" : b;
}

// EncodingProfilesPanel manages the server-level encoding profiles a
// re-encode/apply action offers (video cutter stage 5). Modelled on
// DeviceTokensPanel below: a small create form above a table, edit in
// place via the same form, delete with a confirm.
function EncodingProfilesPanel() {
  const [profiles, setProfiles] = useState<EncodingProfile[]>([]);
  const [settings, setSettings] = useState<Settings>();
  const [editing, setEditing] = useState<string | null>(null); // profile id, or null for "new"
  const [name, setName] = useState("");
  const [codec, setCodec] = useState<EncodingProfile["codec"]>("");
  // 28 anchors a new profile at the "medium" tier the seeded h265 default
  // uses (decision 5 of the encode UI overhaul tracker item) — crf has no
  // "" empty-means-default convention of its own any more, so a form
  // needs a real starting number rather than an empty string.
  const [crf, setCrf] = useState(28);
  const [audioBitrate, setAudioBitrate] = useState<EncodingProfile["audio_bitrate"]>("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const reload = () => {
    api
      .encodingProfiles()
      .then((r) => setProfiles(r.profiles))
      .catch((e) => setError(String((e as Error).message ?? e)));
    api.settings().then(setSettings).catch(() => {});
  };
  useEffect(reload, []);

  const resetForm = () => {
    setEditing(null);
    setName("");
    setCodec("");
    setCrf(28);
    setAudioBitrate("");
  };

  const edit = (p: EncodingProfile) => {
    setEditing(p.id);
    setName(p.name);
    setCodec(p.codec);
    setCrf(p.crf);
    setAudioBitrate(p.audio_bitrate);
  };

  const save = async () => {
    setBusy(true);
    setError("");
    try {
      if (editing) {
        await api.updateEncodingProfile(editing, { name, codec, crf, audio_bitrate: audioBitrate });
      } else {
        await api.createEncodingProfile({ name, codec, crf, audio_bitrate: audioBitrate });
      }
      resetForm();
      reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  const remove = async (p: EncodingProfile) => {
    if (!confirm(`Delete profile "${p.name}"? This does not affect any file already encoded.`))
      return;
    try {
      await api.deleteEncodingProfile(p.id);
      if (editing === p.id) resetForm();
      reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  const setDefault = async (id: string) => {
    try {
      setSettings(await api.updateSettings({ default_encoding_profile: id }));
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  return (
    <div className="setting-block">
      <h3>Video encoding profiles</h3>
      <p className="hint">
        A named recipe for re-encoding a video on purpose — a codec, the
        source's own frame rate held constant, a raw CRF and an AAC audio
        bitrate. H.265 needs meaningfully fewer bits at the same quality and
        is the default; H.264 remains on offer for compatibility with
        something that has no HEVC decoder. Nothing here changes a file by
        itself; a profile only becomes a re-encode when applied to one,
        which is a separate action.
      </p>
      {error && <div className="error">{error}</div>}
      <div className="edit-form">
        <label>
          Name
          <input value={name} placeholder="Archive" onChange={(e) => setName(e.target.value)} />
        </label>
        <label>
          Codec
          <select
            value={codec}
            onChange={(e) => {
              const next = e.target.value as EncodingProfile["codec"];
              setCodec(next);
              // Re-anchor CRF to the new codec's own "medium" tier for a
              // brand-new profile only — an existing profile's CRF is the
              // maintainer's own deliberate value and switching its codec
              // must not silently overwrite it.
              if (!editing) setCrf(next === "h264" ? 24 : 28);
            }}
          >
            <option value="">H.265 / HEVC (default)</option>
            <option value="h265">H.265 / HEVC</option>
            <option value="h264">H.264 / AVC (compatibility)</option>
          </select>
        </label>
        <label>
          CRF
          <input
            type="number"
            min={0}
            max={51}
            value={crf}
            onChange={(e) => setCrf(Number(e.target.value))}
          />
        </label>
        <label>
          Audio bitrate
          <select
            value={audioBitrate}
            onChange={(e) => setAudioBitrate(e.target.value as EncodingProfile["audio_bitrate"])}
          >
            <option value="">192k (default)</option>
            <option value="128k">128k</option>
            <option value="160k">160k</option>
            <option value="192k">192k</option>
            <option value="256k">256k</option>
          </select>
        </label>
        <button onClick={save} disabled={busy || !name.trim()}>
          {busy ? "Saving…" : editing ? "Save changes" : "Create profile"}
        </button>
        {editing && (
          <button onClick={resetForm} disabled={busy}>
            Cancel
          </button>
        )}
      </div>
      {profiles.length === 0 ? (
        <p className="hint">No profiles yet.</p>
      ) : (
        <table className="files users">
          <thead>
            <tr>
              <th>Name</th>
              <th>Codec</th>
              <th>CRF</th>
              <th>Audio</th>
              <th>Default</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {profiles.map((p) => (
              <tr key={p.id}>
                <td>{p.name}</td>
                <td>{codecLabel(p.codec)}</td>
                <td>{p.crf}</td>
                <td>{audioBitrateLabel(p.audio_bitrate)}</td>
                <td>
                  <label className="ack">
                    <input
                      type="radio"
                      name="default-encoding-profile"
                      checked={settings?.default_encoding_profile === p.id}
                      onChange={() => setDefault(p.id)}
                    />
                  </label>
                </td>
                <td>
                  <button onClick={() => edit(p)}>Edit</button>{" "}
                  <button onClick={() => remove(p)}>Delete</button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

// diskLowHeadroom flags a volume as running low: under 5% free, or under
// 1 GiB, whichever is more forgiving on a huge volume and more useful on a
// small one — 5% of a 20 TB NAS is a terabyte, which is not actually a
// problem yet.
function diskLowHeadroom(freeBytes: number, totalBytes: number): boolean {
  if (totalBytes <= 0) return false;
  const oneGiB = 1024 * 1024 * 1024;
  return freeBytes < oneGiB || freeBytes / totalBytes < 0.05;
}

// SystemPanel is the server-wide counterpart to StoragePanel below: the
// database, thumbnail cache, and disk free space, none of which belong to
// any one library. Plain hint text rather than a table, since these are
// singleton values, not per-library rows.
function SystemPanel({
  database,
  thumbCache,
  disk,
}: {
  database: ServerInfo["database"];
  thumbCache: ServerInfo["thumb_cache"];
  disk: ServerInfo["disk"];
}) {
  return (
    <div className="setting-block">
      <h3>Database &amp; cache</h3>
      <p className="hint">
        <code>{database.path}</code> — {formatSize(database.bytes)}
      </p>
      <p className="hint">
        Thumbnail cache: {formatSize(thumbCache.bytes)} ·{" "}
        {thumbCache.files.toLocaleString()} file(s)
        {thumbCache.measured_at ? (
          <> — measured {new Date(thumbCache.measured_at * 1000).toLocaleDateString()}</>
        ) : (
          " — not measured yet, runs weekly"
        )}
      </p>
      {disk.map((d) => (
        <p
          key={d.path}
          className={diskLowHeadroom(d.free_bytes, d.total_bytes) ? "lib-offline" : "hint"}
        >
          {d.label}: {formatSize(d.free_bytes)} free of {formatSize(d.total_bytes)}{" "}
          <span className="path-dim">({d.path})</span>
        </p>
      ))}
    </div>
  );
}

// HoverCachePanel is the video hover-preview slideshow's frame cache: how
// much of the byte ceiling is in use right now (hoverCache, a server-info
// measurement) alongside the ceiling itself (fetched and edited here via
// Settings — a preference) and the global "Clear hover preview cache"
// action. Kept separate from SystemPanel above since this one is editable
// and that one is read-only.
function HoverCachePanel({ hoverCache }: { hoverCache: ServerInfo["hover_cache"] }) {
  const [settings, setSettings] = useState<Settings>();
  const [draftMB, setDraftMB] = useState("");
  const [busy, setBusy] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => {
        if (!live) return;
        setSettings(s);
        setDraftMB(String(Math.round((s.hover_cache_max_bytes ?? 0) / (1024 * 1024))));
      })
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const parsedMB = Number(draftMB);
  const valid = Number.isInteger(parsedMB) && parsedMB > 0;
  const dirty = !!settings && valid && parsedMB * 1024 * 1024 !== settings.hover_cache_max_bytes;

  const save = async () => {
    if (!valid) return;
    setBusy(true);
    setMsg("");
    setError("");
    try {
      const s = await api.updateSettings({ hover_cache_max_bytes: parsedMB * 1024 * 1024 });
      setSettings(s);
      setMsg("Saved.");
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  const clear = async () => {
    setClearing(true);
    setMsg("");
    setError("");
    try {
      const r = await api.clearHoverCacheGlobal();
      setMsg(`Cleared — ${r.deleted} file(s), ${formatSize(r.bytes)} freed.`);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setClearing(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Hover preview cache</h3>
      <p className="hint">
        The video hover-preview slideshow's frame cache — separate from the
        thumbnail cache above, with its own byte ceiling and a shorter cold
        age, since a hover frame costs about 9&nbsp;KB and a tenth of a
        second to rebuild. Enforced continuously, not only by the weekly
        job: the directory stops growing the moment it crosses the ceiling.
      </p>
      <p className="hint">
        In use: {formatSize(hoverCache.bytes)} ·{" "}
        {hoverCache.files.toLocaleString()} file(s)
        {hoverCache.measured_at ? (
          <> — measured {new Date(hoverCache.measured_at * 1000).toLocaleDateString()}</>
        ) : (
          " — not measured yet"
        )}
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      {!settings ? (
        <p className="hint">Loading…</p>
      ) : (
        <>
          <div className="column-add">
            <label htmlFor="hover-cache-max-bytes">Ceiling</label>
            <input
              id="hover-cache-max-bytes"
              type="number"
              min={1}
              step={1}
              value={draftMB}
              disabled={busy}
              onChange={(e) => setDraftMB(e.target.value)}
              style={{ width: "8em" }}
            />
            <span className="hint">MB</span>
            {!valid && <span className="hint">Must be a whole number greater than 0.</span>}
          </div>
          <div className="column-add">
            <button
              className="primary"
              type="button"
              onClick={save}
              disabled={busy || !dirty || !valid}
            >
              {busy ? "Saving…" : "Save"}
            </button>{" "}
            <button type="button" className="linklike" onClick={clear} disabled={clearing}>
              {clearing ? "Clearing…" : "Clear hover preview cache"}
            </button>
          </div>
        </>
      )}
    </div>
  );
}

// JobHistorySetting is finished-job history's retention: whether the Job
// Queue keeps finished jobs at all, and for how many days. One server-wide
// value, set only here — the Job Queue page and the Apple client just show
// it. Turning it off, or shortening the window, trims the table at once.
// The policies, weakest first, as the server defines them (internal/passwords).
const PASSWORD_POLICIES: { value: PasswordPolicy; label: string; min: number }[] = [
  { value: "home", label: "Home: 8 characters, for a server on your own network", min: 8 },
  { value: "standard", label: "Standard: 12 characters, for a shared household or a VPN", min: 12 },
  { value: "exposed", label: "Exposed: 14 characters, for a server reachable from the Internet", min: 14 },
];
const policyRank = (p?: string) => PASSWORD_POLICIES.findIndex((x) => x.value === p);

// PasswordPolicySetting picks the password policy (TC-0183). The server's
// --password-policy flag is a floor: options below it are disabled, and the
// policy in force is the stricter of the two. The network hint is advice
// only; it never blocks anything.
function PasswordPolicySetting() {
  const [settings, setSettings] = useState<Settings>();
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setSettings(s))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const choose = async (value: PasswordPolicy) => {
    if (!settings) return;
    // Choosing the floor itself stores nothing: follow the flag, so raising
    // the flag later is not undercut by a stale stored copy of the old one.
    const patch = value === settings.password_policy_floor ? "" : value;
    setBusy(true);
    setMsg("");
    setError("");
    try {
      setSettings(await api.updateSettings({ password_policy: patch }));
      setMsg("Saved. Applies to passwords set from now on; nobody is signed out.");
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  const floor = policyRank(settings?.password_policy_floor);
  return (
    <div className="setting-block">
      <h3>Password policy</h3>
      <p className="hint">
        The rules for every new password: a minimum length, and never a commonly
        used password or the account's own username. Existing passwords keep
        working until they are changed. Stricter policies also make each
        password slower to crack if the database is ever copied.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      {!settings ? (
        <p className="hint">Loading…</p>
      ) : (
        <>
          <select
            value={settings.password_policy}
            disabled={busy}
            onChange={(e) => choose(e.target.value as PasswordPolicy)}
          >
            {PASSWORD_POLICIES.map((p, i) => (
              <option key={p.value} value={p.value} disabled={i < floor}>
                {p.label}
              </option>
            ))}
          </select>
          {floor > 0 && (
            <p className="hint">
              This server was started with --password-policy=
              {settings.password_policy_floor}, so weaker policies are unavailable.
            </p>
          )}
          {settings.network_reachable && settings.password_policy === "home" && (
            <p className="hint">
              This server is reachable from the network, not only from this
              machine. Consider Standard, or Exposed if it can be reached from the
              Internet.
            </p>
          )}
        </>
      )}
    </div>
  );
}

function JobHistorySetting() {
  const [settings, setSettings] = useState<Settings>();
  const [draftDays, setDraftDays] = useState("");
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => {
        if (!live) return;
        setSettings(s);
        setDraftDays(String(s.job_history_days));
      })
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const parsed = Number(draftDays);
  const valid = Number.isInteger(parsed) && parsed >= 1 && parsed <= 365;
  const dirty = !!settings && valid && parsed !== settings.job_history_days;

  const apply = async (patch: { job_history_enabled?: boolean; job_history_days?: number }) => {
    if (!settings) return;
    const shrinking =
      patch.job_history_enabled === false ||
      (patch.job_history_days !== undefined && patch.job_history_days < settings.job_history_days);
    if (
      shrinking &&
      !confirm(
        patch.job_history_enabled === false
          ? "Turn job history off? Every finished job kept so far is deleted now."
          : `Keep ${patch.job_history_days} days? Finished jobs older than that are deleted now.`,
      )
    ) {
      return;
    }
    setBusy(true);
    setMsg("");
    setError("");
    try {
      const s = await api.updateSettings(patch);
      setSettings(s);
      setDraftDays(String(s.job_history_days));
      setMsg("Saved.");
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Job history</h3>
      <p className="hint">
        How long the Job Queue keeps finished jobs — their outcome, who started
        them and what they reported, not their full log. Kept in the database,
        so it survives a restart; trimmed daily by the maintenance scheduler.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      {!settings ? (
        <p className="hint">Loading…</p>
      ) : (
        <>
          <label className="ack">
            <input
              type="checkbox"
              checked={settings.job_history_enabled}
              disabled={busy}
              onChange={(e) => apply({ job_history_enabled: e.target.checked })}
            />{" "}
            Keep finished jobs
          </label>
          {settings.job_history_enabled && (
            <div className="column-add">
              <label htmlFor="job-history-days">Keep for</label>
              <input
                id="job-history-days"
                type="number"
                min={1}
                max={365}
                step={1}
                value={draftDays}
                disabled={busy}
                onChange={(e) => setDraftDays(e.target.value)}
                style={{ width: "6em" }}
              />
              <span className="hint">days</span>
              <button
                className="primary"
                type="button"
                onClick={() => apply({ job_history_days: parsed })}
                disabled={busy || !dirty}
              >
                {busy ? "Saving…" : "Save"}
              </button>
              {!valid && <span className="hint">A whole number from 1 to 365.</span>}
            </div>
          )}
        </>
      )}
    </div>
  );
}

// StoragePanel is the operator-facing storage overview — trash, staging and
// temp bytes across every library, admin-only. Trash itself is now managed
// from the Libraries page's global Trash section (one recycle bin across
// every library the caller can write to, not one per library); this table
// stays as the broader per-library breakdown, including staging/temp, which
// that section does not cover.
function StoragePanel({ storage }: { storage: StorageStatus[] }) {
  const withTrash = storage.filter((s) => s.trash_bytes > 0);
  const total = withTrash.reduce((n, s) => n + s.trash_bytes, 0);

  return (
    <div className="setting-block">
      <h3>Storage</h3>
      <p className="hint">
        {total > 0
          ? `${formatSize(total)} is sitting in trash across ${withTrash.length} librar${withTrash.length === 1 ? "y" : "ies"}. `
          : "No library has anything in its trash. "}
        <a href="#/settings/libraries">Manage it from the Libraries page.</a>
      </p>
      <table className="files libraries">
        <thead>
          <tr>
            <th>Library</th>
            <th>Files</th>
            <th>Size</th>
            <th>Trash</th>
            <th>Trash measured</th>
            <th>Staging</th>
            <th>Temp</th>
            <th>Housekeeping measured</th>
          </tr>
        </thead>
        <tbody>
          {storage.map((s) => (
            <tr key={s.library}>
              <td>
                <a href={`#/libraries/${s.library}`}>{s.library}</a>
              </td>
              <td>{s.files.toLocaleString()}</td>
              <td>{formatSize(s.bytes)}</td>
              <td className={s.trash_bytes > 0 ? undefined : "path-dim"}>
                {s.trash_bytes > 0
                  ? `${formatSize(s.trash_bytes)} · ${s.trash_files.toLocaleString()} file(s)`
                  : "empty"}
              </td>
              {/* A trash figure is only as fresh as the last scan, delete or
                  listing that took it, and a library whose drive has been unplugged for a week
                  would otherwise show a confidently stale number. */}
              <td className="path-dim">
                {s.trash_measured
                  ? new Date(s.trash_measured * 1000).toLocaleDateString()
                  : "never scanned"}
              </td>
              {/* Staging (in-progress uploads) and temp (resting remux
                  work files) are the bytes upload_sweep/temp_sweep exist to
                  clean up — surfaced so a stuck upload or a crashed remux
                  shows up here instead of only as a silently growing dot
                  directory. Both are measured together by temp_sweep, so
                  one "measured" column covers both. */}
              <td className={s.staging_bytes > 0 ? undefined : "path-dim"}>
                {s.staging_bytes > 0
                  ? `${formatSize(s.staging_bytes)} · ${s.staging_files.toLocaleString()} file(s)`
                  : "empty"}
              </td>
              <td className={s.temp_bytes > 0 ? undefined : "path-dim"}>
                {s.temp_bytes > 0
                  ? `${formatSize(s.temp_bytes)} · ${s.temp_files.toLocaleString()} file(s)`
                  : "empty"}
              </td>
              <td className="path-dim">
                {s.temp_measured
                  ? new Date(s.temp_measured * 1000).toLocaleDateString()
                  : "never swept"}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// LogPanel says where the log is and shows its tail.
//
// Where the log lives differs enormously between a container and a desktop
// app, and that difference is exactly what makes a less experienced admin give
// up looking. One consistent answer in the app is the point.
function LogPanel({ log }: { log: ServerInfo["log"] }) {
  const [tail, setTail] = useState<string>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const load = async () => {
    setBusy(true);
    setError("");
    try {
      setTail(await api.serverLog(200));
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Logs</h3>
      {log.file ? (
        <p className="hint">
          <code>{log.file}</code>
          {log.bytes ? ` — ${formatSize(log.bytes)}` : ""} · level{" "}
          <code>{log.level}</code>. Also written to standard error, so{" "}
          <code>docker logs</code> and journald work as usual.
        </p>
      ) : (
        <p className="hint">
          This server logs to standard error only — use <code>docker logs</code>,
          journald, or set <code>--log-file</code>.
        </p>
      )}
      {error && <div className="error">{error}</div>}
      {log.file && (
        <button onClick={load} disabled={busy}>
          {busy ? "Loading…" : tail ? "Refresh" : "Show last 200 lines"}
        </button>
      )}
      {tail !== undefined && <pre className="log-tail">{tail || "(empty)"}</pre>}
    </div>
  );
}

// AlwaysCopySetting is the escalation for storage that drops writes.
//
// There is deliberately no switch for the protection itself. A tag edit that
// would resize the file is always written to a copy and renamed into place,
// because deciding which edits those are costs 27 microseconds regardless of
// file size — there is no performance argument on the other side of that, and
// the thing it prevents is a destroyed video. What this setting adds is the
// copy for edits that fit the space beside the existing tags and therefore
// cannot move any media, where the exposure is a damaged tag region rather
// than damaged video, and the cost is a full file copy on every edit.
//
// It lives on the Libraries page because it is about the files in those
// libraries, and a settings section with a single control does not earn a nav
// entry of its own. Non-admins see the state and cannot change it, matching how
// the library table degrades.
function AlwaysCopySetting({ canManage }: { canManage: boolean }) {
  const [on, setOn] = useState<boolean>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setOn(s.always_copy_tag_writes))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const toggle = async (next: boolean) => {
    setBusy(true);
    setError("");
    // Optimistic, then corrected from the response: the switch should follow
    // the pointer, and the server answers with what it actually stored.
    setOn(next);
    try {
      const s = await api.updateSettings({ always_copy_tag_writes: next });
      setOn(s.always_copy_tag_writes);
    } catch (e) {
      setOn(!next);
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Media writes</h3>
      <p className="hint">
        Fallback for storage that loses writes. Roughly 6&times; slower tag
        updates; edits that would resize a file are copied either way.
      </p>
      {error && <div className="error">{error}</div>}
      <label className="ack">
        <input
          type="checkbox"
          checked={on ?? false}
          disabled={on === undefined || busy || !canManage}
          onChange={(e) => toggle(e.target.checked)}
        />{" "}
        Copy on every tag write
      </label>
    </div>
  );
}

// HomeScreenSetting picks what the All-libraries home shows before a search,
// the way a browser lets you pick its start page. Server-wide, like the
// other settings on this page; a non-admin sees the choice but cannot change
// it.
function HomeScreenSetting({ canManage }: { canManage: boolean }) {
  const [value, setValue] = useState<HomeScreen>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setValue(s.home_screen))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const change = async (next: HomeScreen) => {
    const prev = value;
    setBusy(true);
    setError("");
    setValue(next);
    try {
      const s = await api.updateSettings({ home_screen: next });
      setValue(s.home_screen);
      window.dispatchEvent(new CustomEvent(HOME_SCREEN_EVENT, { detail: s.home_screen }));
    } catch (e) {
      setValue(prev);
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Home screen</h3>
      <p className="hint">
        What <b>All libraries</b> shows before you search or pick a library.
      </p>
      {error && <div className="error">{error}</div>}
      <select
        value={value ?? "newest"}
        disabled={value === undefined || busy || !canManage}
        onChange={(e) => change(e.target.value as HomeScreen)}
      >
        <option value="newest">Newest media (default)</option>
        <option value="blank">Blank: a search prompt</option>
      </select>
    </div>
  );
}

// BackfillDateSetting is the global default for whether a scan writes a
// date tag derived from mtime into a file that has none. Off by default —
// unlike AlwaysCopySetting this isn't a troubleshooting escalation, it's a
// new automatic mutation of files scanning never used to touch, so it
// stays an explicit opt-in. A library can override this individually from
// its own page (the Date backfill row in LibraryDetail's settings).
function BackfillDateSetting({ canManage }: { canManage: boolean }) {
  const [on, setOn] = useState<boolean>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    api
      .settings()
      .then((s) => live && setOn(s.backfill_date_from_mtime))
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, []);

  const toggle = async (next: boolean) => {
    setBusy(true);
    setError("");
    setOn(next);
    try {
      const s = await api.updateSettings({ backfill_date_from_mtime: next });
      setOn(s.backfill_date_from_mtime);
    } catch (e) {
      setOn(!next);
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>Date backfill</h3>
      <p className="hint">
        When a scanned file has no date tag at all, write one derived from
        its own file-modification time. A library can override this
        individually from its own page.
      </p>
      {error && <div className="error">{error}</div>}
      <label className="ack">
        <input
          type="checkbox"
          checked={on ?? false}
          disabled={on === undefined || busy || !canManage}
          onChange={(e) => toggle(e.target.checked)}
        />{" "}
        Set date from file time when missing
      </label>
    </div>
  );
}

// useScanAllStatus owns the scan-all run (scanalljob.go): starting it,
// polling while it runs, and reporting the outcome exactly once — the same
// contract, and the same awaitingOutcome reasoning, as useScanStatus. It
// fetches on mount, so a run started in another tab (or before this page
// was opened) shows its progress here too.
function useScanAllStatus(onFinished: (s: ScanAllStatus) => void) {
  const [status, setStatus] = useState<ScanAllStatus>();
  const finished = useRef(onFinished);
  finished.current = onFinished;
  const awaitingOutcome = useRef(false);

  const refresh = useCallback(async () => {
    try {
      const s = await api.scanAllStatus();
      if (s.state === "running") {
        awaitingOutcome.current = true;
      } else if (awaitingOutcome.current) {
        awaitingOutcome.current = false;
        finished.current(s);
      }
      setStatus(s);
    } catch {
      // Transient, as in useScanStatus: keep the last state, retry next tick.
    }
  }, []);

  const start = useCallback(
    async (mode: ScanMode, libraries: string[]) => {
      awaitingOutcome.current = true;
      setStatus(await api.scanAll(mode, libraries));
      refresh();
    },
    [refresh]
  );

  useEffect(() => {
    refresh();
  }, [refresh]);

  const running = status?.state === "running";
  useEffect(() => {
    if (!running) return;
    const t = setInterval(refresh, 1500);
    return () => clearInterval(t);
  }, [running, refresh]);

  return { status, start, refresh };
}

// ScanAllDialog picks the tier and the libraries for a scan-all. Every
// online library starts checked — scanning all of them is the point of the
// button; the list is there to leave one out. An offline library is shown
// but cannot be checked: the run would only skip it.
function ScanAllDialog({
  libs,
  onClose,
  onStart,
}: {
  libs: Library[];
  onClose: () => void;
  onStart: (mode: ScanMode, ids: string[]) => void;
}) {
  const [mode, setMode] = useState<ScanMode>("pending");
  const online = libs.filter((l) => l.mounted);
  const [picked, setPicked] = useState<Set<string>>(
    () => new Set(online.map((l) => l.id))
  );
  const tier = SCAN_TIERS.find((t) => t.mode === mode)!;
  // Listing order, not click order: the run scans in the order it is given.
  const chosen = online.filter((l) => picked.has(l.id));
  const files = chosen.reduce((n, l) => n + l.file_count, 0);
  const allPicked = chosen.length === online.length;

  const toggle = (id: string) =>
    setPicked((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  return (
    <Modal title="Scan all libraries" onClose={onClose}>
      <p className="hint">
        Libraries are scanned one at a time, so only one is ever being read.
      </p>
      <fieldset className="scan-all-tiers">
        <legend>Scan type</legend>
        {SCAN_TIERS.map((t) => (
          <label className="ack" key={t.mode}>
            <input
              type="radio"
              name="scan-all-mode"
              checked={mode === t.mode}
              onChange={() => setMode(t.mode)}
            />{" "}
            <strong>{t.label.replace("…", "")}</strong>
            <span className="hint"> — {t.description}</span>
          </label>
        ))}
      </fieldset>
      <fieldset className="scan-all-libs">
        <legend>
          Libraries{" "}
          {online.length > 1 && (
            <button
              type="button"
              onClick={() =>
                setPicked(new Set(allPicked ? [] : online.map((l) => l.id)))
              }
            >
              {allPicked ? "Select none" : "Select all"}
            </button>
          )}
        </legend>
        {libs.map((l) => (
          <label className="ack" key={l.id}>
            <input
              type="checkbox"
              disabled={!l.mounted}
              checked={l.mounted && picked.has(l.id)}
              onChange={() => toggle(l.id)}
            />{" "}
            {l.name}
            <span className="hint">
              {" "}
              — {l.mounted ? `${l.file_count.toLocaleString()} files` : "offline"}
            </span>
          </label>
        ))}
      </fieldset>
      {tier.confirm && chosen.length > 0 && (
        <p>
          {tier.confirm(
            chosen.length === 1 ? chosen[0].name : `${chosen.length} libraries`,
            files.toLocaleString()
          )}
        </p>
      )}
      <p className="hint">
        {chosen.length} {chosen.length === 1 ? "library" : "libraries"} ·{" "}
        {files.toLocaleString()} files. It runs in the background — you can
        leave this page.
      </p>
      <div className="modal-footer">
        <button onClick={onClose}>Cancel</button>
        <button
          className="primary"
          disabled={chosen.length === 0}
          onClick={() =>
            onStart(
              mode,
              chosen.map((l) => l.id)
            )
          }
        >
          Start
        </button>
      </div>
    </Modal>
  );
}

// scanAllProgress is the running run's one-line status: which library of
// how many, and that library's own progress.
function scanAllProgress(s: ScanAllStatus, nameOf: (id: string) => string): string {
  const n = s.libraries?.length ?? 0;
  const at = Math.min(s.outcomes.length + 1, n);
  const head = `Scanning ${at} of ${n}`;
  if (!s.current) return `${head}…`;
  if (s.phase === "waiting") {
    return `${head} — ${nameOf(s.current)}: waiting for another scan to finish`;
  }
  const pct =
    s.scan && s.scan.total > 0
      ? ` ${Math.floor((s.scan.done / s.scan.total) * 100)}%`
      : "…";
  return `${head} — ${nameOf(s.current)}${pct}`;
}

// ScanAllSummary renders a finished run: a headline count, then one line
// per library, each failure count linking to that library's diagnostics
// the way the single-scan summary does.
function ScanAllSummary({
  s,
  nameOf,
}: {
  s: ScanAllStatus;
  nameOf: (id: string) => string;
}) {
  const count = (state: string) => s.outcomes.filter((o) => o.state === state).length;
  const done = count("completed");
  const failed = count("failed");
  const skipped = count("skipped");
  const head =
    `Scanned ${done} of ${s.libraries?.length ?? s.outcomes.length} libraries` +
    (failed ? `, ${failed} failed` : "") +
    (skipped ? `, ${skipped} skipped` : "") +
    (s.cancelled ? " (stopped)" : "") +
    ".";
  return (
    <div className="hint scan-all-summary">
      {head}
      <ul>
        {s.outcomes.map((o) => (
          <li key={o.library}>
            {nameOf(o.library)}:{" "}
            {o.state === "completed" && o.result
              ? summarizeResult(o.result)
              : o.state === "failed"
                ? `Scan failed: ${o.error}`
                : `skipped — ${o.reason}`}
            {o.result?.meta_failed ? (
              <>
                {" "}
                <a href={`#/libraries/${o.library}`}>See what failed</a>
              </>
            ) : null}
          </li>
        ))}
      </ul>
    </div>
  );
}

function LibrariesPage({
  libs,
  session,
  canManage,
  onChanged,
}: {
  libs: Library[];
  session: SessionInfo;
  canManage: boolean;
  onChanged: () => void;
}) {
  const [draft, setDraft] = useState<Draft>();
  const [error, setError] = useState("");
  // The scan summary carries the library it came from so a failure count
  // can link to that library's diagnostics — a bare "16 failed" is the
  // thing the user sees and the thing they cannot act on.
  const [scanMsg, setScanMsg] = useState<{
    text: string;
    libID?: string;
    failed?: number;
  }>({ text: "" });
  // The scan-all run (scanalljob.go). Its summary is kept apart from
  // scanMsg so a single scan's line and a run's per-library list never
  // overwrite each other half-way.
  const [scanAllOpen, setScanAllOpen] = useState(false);
  const [scanAllDone, setScanAllDone] = useState<ScanAllStatus>();
  const scanAll = useScanAllStatus((s) => {
    setScanAllDone(s);
    onChanged();
  });
  const scanAllRunning = scanAll.status?.state === "running";
  // A scan the run started still reports finishing through its row (which
  // polls like any other), but the run's summary covers it, so the row's
  // own one-line message is dropped. "Started by the run" is judged by time
  // — a scan of one of its libraries that began inside the run's window —
  // rather than by tracking ids, which a scan finishing between two polls
  // would leave behind to swallow a later manual scan's message.
  const lastRun = useRef<ScanAllStatus>();
  if (scanAll.status?.started_at) lastRun.current = scanAll.status;
  const startedByRun = (s: ScanStatus) => {
    const run = lastRun.current;
    if (!run?.started_at || !run.libraries?.includes(s.library)) return false;
    if (s.started_at < run.started_at) return false;
    return run.state === "running" || s.started_at <= (run.finished_at ?? 0);
  };
  const nameOf = useCallback(
    (id: string) => libs.find((l) => l.id === id)?.name ?? id,
    [libs]
  );
  // Memoized so GlobalTrashSection's load() (keyed on this array) doesn't
  // re-fire on every render — libs/session only change when a fetch
  // actually completes, not every time this component re-renders.
  const trashEligible = useMemo(
    () =>
      libs.filter(
        (l) =>
          l.mounted &&
          l.writable &&
          (session.admin || session.roles?.[l.id] === "admin")
      ),
    [libs, session]
  );
  // Damage findings are DB rows, so an offline or read-only library still
  // has them; only library admin matters (the server checks it again).
  const administersAny =
    session.admin || libs.some((l) => session.roles?.[l.id] === "admin");

  return (
    <div className="admin">
      <h2>Libraries</h2>
      <p className="hint">
        {canManage
          ? "Libraries and their paths are stored in the database. Add, edit, or remove them here; a rescan populates the index."
          : "This lists the libraries you have access to."}
      </p>
      {error && <div className="error">{error}</div>}
      {scanMsg.text && (
        <div className="hint">
          {scanMsg.text}
          {scanMsg.failed ? (
            <>
              {" "}
              <a href={`#/libraries/${scanMsg.libID}`}>See what failed</a>
            </>
          ) : null}
        </div>
      )}
      {canManage && libs.length > 0 && (
        <div className="scan-all-bar">
          <button disabled={scanAllRunning} onClick={() => setScanAllOpen(true)}>
            Scan all…
          </button>
          {scanAllRunning && scanAll.status && (
            <>
              <span className="hint">{scanAllProgress(scanAll.status, nameOf)}</span>
              {scanAll.status.cancelled ? (
                <span className="hint">Stopping after this library…</span>
              ) : (
                <button
                  onClick={async () => {
                    try {
                      await api.cancelJob(SCAN_ALL_JOB_ID);
                    } catch (e) {
                      setError(String((e as Error).message ?? e));
                    }
                    scanAll.refresh();
                  }}
                >
                  Stop after this library
                </button>
              )}
            </>
          )}
        </div>
      )}
      {!scanAllRunning && scanAllDone && <ScanAllSummary s={scanAllDone} nameOf={nameOf} />}
      {scanAllOpen && (
        <ScanAllDialog
          libs={libs}
          onClose={() => setScanAllOpen(false)}
          onStart={async (mode, ids) => {
            setScanAllOpen(false);
            setError("");
            setScanAllDone(undefined);
            try {
              await scanAll.start(mode, ids);
            } catch (e) {
              setError(String((e as Error).message ?? e));
            }
          }}
        />
      )}
      {libs.length === 0 ? (
        <div className="empty">No libraries.</div>
      ) : (
        <table className="files libraries">
          <thead>
            <tr>
              <th>Name</th>
              <th>Type</th>
              <th>Status</th>
              <th>Files</th>
              <th>Size</th>
              <th>Last scan</th>
              <th />
              {canManage && <th />}
            </tr>
          </thead>
          <tbody>
            {libs.map((l) => (
              <tr key={l.id}>
                <td>
                  <a href={`#/libraries/${l.id}`}>{l.name}</a>
                </td>
                <td>{l.type}</td>
                <td className={l.mounted ? undefined : "lib-offline"}>
                  {libStatus(l)}
                </td>
                <td>{l.file_count.toLocaleString()}</td>
                <td>{formatSize(l.total_size)}</td>
                <td>
                  {l.last_scan
                    ? new Date(l.last_scan * 1000).toLocaleString()
                    : "—"}
                </td>
                {/* The name opens the library's settings; Open browses it, as
                    on the Collections list. Its own column, centred, so it
                    sits apart from Scan. */}
                <td className="lib-open">
                  <a href={paramsToHash({ library: l.id })} title={`Browse ${l.name}`}>
                    Open
                  </a>
                </td>
                {canManage && (
                  <td className="row-actions">
                    <LibraryActions
                      lib={l}
                      menu={false}
                      onError={setError}
                      // Changes when the run reports this library's scan as
                      // live, so the row fetches once, sees it running, and
                      // polls its own progress from there.
                      refreshKey={
                        scanAll.status?.current === l.id && scanAll.status.scan
                          ? `${scanAll.status.started_at}:scanning`
                          : undefined
                      }
                      onFinished={(s) => {
                        if (startedByRun(s)) {
                          onChanged();
                          return;
                        }
                        setScanMsg({
                          text: `${l.name}: ${summarize(s)}`,
                          libID: l.id,
                          failed: s.result?.meta_failed ?? 0,
                        });
                        onChanged();
                      }}
                    />
                  </td>
                )}
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {/* Directly under the table it adds to, not below Trash, where it read
          as a trash action (TC-0231). */}
      {canManage &&
        (draft ? (
          <LibraryForm
            draft={draft}
            onDone={(saved) => {
              setDraft(undefined);
              if (saved) onChanged();
            }}
          />
        ) : (
          <button className="primary" onClick={() => setDraft(newDraft())}>
            Add library
          </button>
        ))}
      <GlobalTrashSection libs={trashEligible} onChanged={onChanged} />
      <DamagedFilesSection show={administersAny} reloadKey={libs} />
      <HomeScreenSetting canManage={canManage} />
      <AlwaysCopySetting canManage={canManage} />
      <BackfillDateSetting canManage={canManage} />
    </div>
  );
}

// StructureField is the library form's Structure control: a picker of
// ready-made layouts for the library type, the pattern itself (always
// editable, so any preset is a starting point), and a live example of where
// a few sample files would land. The example is drawn by the server's own
// placement code (api.structurePreview), so it cannot disagree with what
// Organize and uploads will actually do, and it replaces most of the
// explaining a template grammar would otherwise need.
function StructureField({
  id,
  type,
  value,
  inboxPath,
  onChange,
}: {
  id: string;
  type: string;
  value: string;
  inboxPath: string;
  onChange: (structure: string) => void;
}) {
  const presets = STRUCTURE_PRESETS[type] ?? [];
  const input = useRef<HTMLInputElement>(null);
  // The picker follows the pattern: a pattern that matches a preset shows
  // it, anything else reads Custom. Choosing Custom while the pattern still
  // matches a preset must stick, though, so that choice is remembered until
  // a preset is picked again.
  const [custom, setCustom] = useState(false);
  // A type change swaps in that type's default, which is not a custom pattern.
  useEffect(() => setCustom(false), [type]);
  const match = presets.findIndex((p) => p.template === value);
  const choice = custom ? "custom" : value === "" ? "none" : match >= 0 ? String(match) : "custom";
  const preview = useStructurePreview(value, type, inboxPath);

  const pick = (v: string) => {
    if (v === "custom") {
      setCustom(true);
      input.current?.focus();
      return;
    }
    setCustom(false);
    onChange(v === "none" ? "" : presets[Number(v)].template);
  };

  return (
    <div className="structure-field">
      <select id={id} value={choice} onChange={(e) => pick(e.target.value)}>
        {presets.map((p, i) => (
          <option key={p.template} value={String(i)}>
            {p.label}
            {p.template === DEFAULT_STRUCTURE[type] ? " (default)" : ""}
          </option>
        ))}
        <option value="none">None: never organize</option>
        <option value="custom">Custom pattern</option>
      </select>
      <input
        ref={input}
        aria-label="Structure pattern"
        value={value}
        autoCapitalize="none"
        spellCheck={false}
        placeholder="empty: files are never organized"
        onChange={(e) => onChange(e.target.value)}
      />
      {preview.error ? (
        <div className="error">{preview.error}</div>
      ) : (
        preview.examples && (
          <ul className="structure-preview">
            {preview.examples.map((ex, i) => (
              <li key={ex.label}>
                <span className="structure-preview-label">{ex.label}</span>
                <span>
                  <code>{ex.path}</code>
                  {/* The last line is the untagged file, which is meant to
                      land in the inbox; a tagged sample landing there needs
                      saying. */}
                  {ex.via_inbox && value !== "" && i < preview.examples!.length - 1 && (
                    <span className="hint"> (lacks a tag this pattern needs)</span>
                  )}
                </span>
              </li>
            ))}
          </ul>
        )
      )}
      {value === "" && (
        <p className="hint">Organize is unavailable and every upload goes to the inbox.</p>
      )}
    </div>
  );
}

// useStructurePreview asks the server where a structure would place its
// sample files, a quarter-second after the pattern stops changing. Each new
// pattern aborts the request before it, so an older answer never lands on a
// newer pattern.
function useStructurePreview(template: string, type: string, inboxPath: string) {
  const [state, setState] = useState<{ examples?: StructureExample[]; error?: string }>({});
  useEffect(() => {
    const ctl = new AbortController();
    const timer = setTimeout(() => {
      api
        .structurePreview(template, type, inboxPath, ctl.signal)
        .then((r) => setState({ examples: r.examples }))
        .catch((e) => {
          if (!ctl.signal.aborted) setState({ error: String((e as Error).message ?? e) });
        });
    }, 250);
    return () => {
      clearTimeout(timer);
      ctl.abort();
    };
  }, [template, type, inboxPath]);
  return state;
}

// CoreValues are the settings the Add library form and a library's own page
// share, edited by the same rows (LibraryCoreRows) so the two cannot drift.
interface CoreValues {
  path: string;
  name: string;
  id: string;
  type: string;
  structure: string;
  upload_placement: string;
  inbox_path: string;
  convert_quality: string;
}

// LibraryCoreRows renders the shared settings as FormRows. `existing` is a
// library that already exists: its ID is shown as text (it cannot change)
// and the Type tip warns about what changing it does. `afterType` slots a
// create-only row (hover preview) in after Type; `changed` marks rows that
// differ from what is saved.
function LibraryCoreRows({
  fid,
  v,
  existing,
  set,
  onName,
  onId,
  onType,
  onStructure,
  onPathBlur,
  onBrowse,
  afterType,
  changed = () => false,
}: {
  fid: string;
  v: CoreValues;
  existing: boolean;
  set: (patch: Partial<CoreValues>) => void;
  onName: (name: string) => void;
  onId?: (id: string) => void;
  onType: (type: string) => void;
  onStructure: (structure: string) => void;
  onPathBlur?: (path: string) => void;
  onBrowse: () => void;
  afterType?: React.ReactNode;
  changed?: (k: keyof CoreValues) => boolean;
}) {
  return (
    <>
      {/* Path comes first: the folder usually names the library, so on a
          new library choosing it fills Name (and so ID) below. */}
      <FormRow label="Path" htmlFor={`${fid}-path`} changed={changed("path")}>
        <div className="path-field">
          <input
            id={`${fid}-path`}
            value={v.path}
            autoFocus={!existing}
            autoCapitalize="none"
            placeholder="/absolute/path/to/media"
            onChange={(e) => set({ path: e.target.value })}
            onBlur={(e) => onPathBlur?.(e.target.value)}
          />
          <button type="button" onClick={onBrowse}>
            Browse…
          </button>
        </div>
      </FormRow>
      <FormRow label="Name" htmlFor={`${fid}-name`} changed={changed("name")}>
        <input id={`${fid}-name`} value={v.name} onChange={(e) => onName(e.target.value)} />
      </FormRow>
      {existing ? (
        <FormRow
          label="ID"
          info="The library's permanent key, used in links and on the command line. It cannot be changed."
        >
          <code>{v.id}</code>
        </FormRow>
      ) : (
        <FormRow
          label="ID"
          htmlFor={`${fid}-id`}
          info="The library's permanent key, used in links and on the command line. Filled in from the name; it cannot be changed once the library exists."
        >
          <input
            id={`${fid}-id`}
            value={v.id}
            autoCapitalize="none"
            placeholder="auto-generated from name"
            onChange={(e) => onId?.(e.target.value)}
          />
        </FormRow>
      )}
      <FormRow
        label="Type"
        htmlFor={`${fid}-type`}
        changed={changed("type")}
        info={
          existing
            ? "Which files the library indexes. Changing it takes effect at the next scan; narrowing it (mixed to video, say) removes the records of files the new type no longer accepts."
            : "Which files the library indexes. Mixed takes photos, videos and audio; pick one kind to index only that."
        }
      >
        <select id={`${fid}-type`} value={v.type} onChange={(e) => onType(e.target.value)}>
          {TYPES.map((t) => (
            <option key={t} value={t}>
              {t}
            </option>
          ))}
        </select>
      </FormRow>
      {afterType}
      <FormRow
        label="Structure"
        htmlFor={`${fid}-structure`}
        top
        changed={changed("structure")}
        info={
          <>
            Where <b>Organize</b> puts files and where uploads land, built from each file's tags.
            Pick a layout or edit the pattern: folders separated by <code>/</code>, from
            {" {token}"}s: title, artist, album, album_artist, track, genre, rating, comment,
            catalog_number, date, year, month, filename. The extension is added for you. Quoted
            text inside the braces appears only when the token has a value, as in{" "}
            <code>{'{track" - "}'}</code> or <code>{'{month"/"}'}</code>.
          </>
        }
      >
        <StructureField
          id={`${fid}-structure`}
          type={v.type}
          value={v.structure}
          inboxPath={v.inbox_path}
          onChange={onStructure}
        />
      </FormRow>
      <FormRow label="Uploads land in" htmlFor={`${fid}-placement`} changed={changed("upload_placement")}>
        <select
          id={`${fid}-placement`}
          value={v.upload_placement}
          onChange={(e) => set({ upload_placement: e.target.value })}
        >
          <option value="">The structure above, inbox as fallback (default)</option>
          <option value="inbox">The inbox, always</option>
        </select>
      </FormRow>
      <FormRow
        label="Inbox folder"
        htmlFor={`${fid}-inbox`}
        changed={changed("inbox_path")}
        info="A normal folder inside the library for files the structure cannot place: an undated photo has no year to file under. Browse it, tag what is there, then run Organize to file it. Organize sends untagged files here too."
      >
        <input
          id={`${fid}-inbox`}
          value={v.inbox_path}
          autoCapitalize="none"
          placeholder="Inbox"
          onChange={(e) => set({ inbox_path: e.target.value })}
        />
      </FormRow>
      {typeCanConvert(v.type) && (
        <FormRow
          label="Conversion audio quality"
          htmlFor={`${fid}-quality`}
          changed={changed("convert_quality")}
          info={
            <>
              Rarely matters. The bitrate <code>tidecomb convert</code> uses when it must re-encode
              audio: a track MP4 cannot hold beside a converted video (mostly the ADPCM audio of
              older MJPEG cameras), or a legacy audio file converted to .m4a. Scans and most videos
              never use it.
            </>
          }
        >
          <select
            id={`${fid}-quality`}
            value={v.convert_quality}
            onChange={(e) => set({ convert_quality: e.target.value })}
          >
            <option value="">Medium (default) — AAC 192k</option>
            <option value="low">Low — AAC 128k</option>
            <option value="medium">Medium — AAC 192k</option>
            <option value="high">High — AAC 256k</option>
          </select>
        </FormRow>
      )}
    </>
  );
}

// LibraryForm is the Add library form. An existing library is edited on its
// own page (LibraryDetail), which shares the rows above.
function LibraryForm({
  draft,
  onDone,
}: {
  draft: Draft;
  onDone: (saved: boolean) => void;
}) {
  const [d, setD] = useState(draft);
  // Once the user edits the id or structure by hand, stop auto-deriving
  // them from the name / type.
  const [idEdited, setIdEdited] = useState(false);
  const [structureEdited, setStructureEdited] = useState(false);
  const [error, setError] = useState("");
  const [browsing, setBrowsing] = useState(false);
  const fid = useId(); // prefix for the field ids the row labels point at

  const onName = (name: string) =>
    setD((p) => ({ ...p, name, id: idEdited ? p.id : slugifyID(name) }));

  // A new library's name usually is its folder's name, so choosing a path
  // suggests one. The suggestion only replaces an empty name or an earlier
  // suggestion, so picking a second folder updates it but a name the user
  // typed is never overwritten.
  const lastAutoName = useRef("");
  const suggestName = (folder: string) => {
    if (!folder) return;
    if (d.name !== "" && d.name !== lastAutoName.current) return;
    lastAutoName.current = folder;
    onName(folder);
  };

  const onType = (type: string) =>
    setD((p) => ({
      ...p,
      type,
      structure: structureEdited ? p.structure : DEFAULT_STRUCTURE[type] ?? "",
    }));

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!d.id || !ID_RE.test(d.id) || d.id.length > ID_MAX) {
      setError(
        "id must be lowercase letters, digits, '-' or '_', start with a " +
          `letter or digit, and be at most ${ID_MAX} characters`
      );
      return;
    }
    if (!d.path.trim()) {
      setError("path is required");
      return;
    }
    setError("");
    try {
      await api.createLibrary({
        id: d.id,
        name: d.name,
        path: d.path,
        type: d.type,
        structure: d.structure,
        upload_placement: d.upload_placement ?? "",
        inbox_path: d.inbox_path ?? "",
        // Only meaningful where conversion applies; the server rejects it
        // set anywhere else.
        convert_quality: typeCanConvert(d.type) ? (d.convert_quality ?? "") : "",
        // Only meaningful for a type that can hold video; the value can
        // linger in the draft after switching type away and back.
        hover_preview: typeHasVideo(d.type) ? (d.hover_preview ?? true) : false,
        // Left out, not false, for a type without video: the server keeps
        // its default, so the setting is on if the type changes later.
        chapter_thumbnails: typeHasVideo(d.type) ? d.chapter_thumbnails : undefined,
      });
      // A new library is empty until scanned, so start the quick scan
      // the row's Scan button runs. The row then finds it running and
      // shows its progress and summary as if Scan had been clicked. A
      // refusal (an offline path, say) leaves the library created and
      // the Scan button there to retry, so it is not an error here.
      await api.scanLibrary(d.id, "pending").catch(() => undefined);
      onDone(true);
    } catch (err) {
      setError(String((err as Error).message ?? err));
    }
  };

  return (
    <>
      <form className="user-form library-form" onSubmit={submit}>
        <h3>New library</h3>
        <div className="form-rows">
          <LibraryCoreRows
            fid={fid}
            existing={false}
            v={{
              path: d.path,
              name: d.name,
              id: d.id,
              type: d.type,
              structure: d.structure,
              upload_placement: d.upload_placement ?? "",
              inbox_path: d.inbox_path ?? "",
              convert_quality: d.convert_quality ?? "",
            }}
            set={(patch) => setD((p) => ({ ...p, ...patch }))}
            onName={onName}
            onId={(id) => {
              setIdEdited(true);
              setD((p) => ({ ...p, id }));
            }}
            onType={onType}
            onStructure={(structure) => {
              // Back on the type's default counts as untouched, so a later
              // type change still swaps in that type's default.
              setStructureEdited(structure !== DEFAULT_STRUCTURE[d.type]);
              setD((p) => ({ ...p, structure }));
            }}
            onPathBlur={(path) => suggestName(folderNameOf(path))}
            onBrowse={() => setBrowsing(true)}
            afterType={
              typeHasVideo(d.type) && (
                <>
                  <FormRow
                    label="Hover preview"
                    htmlFor={`${fid}-hover`}
                    info="Hovering a video tile (long-press on iPad and iPhone) plays a short slideshow of frames from across the video in place of its poster. Its frame count, size and speed can be changed later on the library's page."
                  >
                    <input
                      id={`${fid}-hover`}
                      type="checkbox"
                      checked={d.hover_preview ?? true}
                      onChange={(e) => setD((p) => ({ ...p, hover_preview: e.target.checked }))}
                    />
                  </FormRow>
                  <FormRow
                    label="Chapter thumbnails"
                    htmlFor={`${fid}-chthumbs`}
                    info="Show a picture beside each chapter in a video's Chapters tab. How far into the chapter it is taken can be changed later on the library's page."
                  >
                    <input
                      id={`${fid}-chthumbs`}
                      type="checkbox"
                      checked={d.chapter_thumbnails ?? true}
                      onChange={(e) => setD((p) => ({ ...p, chapter_thumbnails: e.target.checked }))}
                    />
                  </FormRow>
                </>
              )
            }
          />
        </div>
        {error && <div className="error">{error}</div>}
        <div className="actions">
          <button className="primary" type="submit">
            Create
          </button>
          <button type="button" onClick={() => onDone(false)}>
            Cancel
          </button>
        </div>
      </form>
      {/* Outside the form: a button in the dialog must never submit it. */}
      {browsing && (
        <FolderPickerModal
          initialPath={d.path.trim()}
          onClose={() => setBrowsing(false)}
          onSelect={(path, name) => {
            setD((p) => ({ ...p, path }));
            suggestName(name);
            setBrowsing(false);
          }}
        />
      )}
    </>
  );
}

function libStatus(l: Library): string {
  if (!l.mounted) return "offline";
  return l.writable ? "read-write" : "read-only";
}

// LibraryDetail is the per-library page (#/libraries/{id}): live facts at
// the top (status, counts, scans) with the Scan button, then every setting
// of the library in one form, then the activity and diagnostics reports, and
// Remove last in a danger zone.
//
// The settings do not save as they change. The form holds a draft, marks the
// rows that differ from what is saved, and a bar pinned to the bottom of the
// window offers Save and Discard while anything differs; navigating away
// with changes asks first (leaveguard.ts). One Save sends one PATCH with only
// the changed fields.
export function LibraryDetail({
  lib,
  canManage,
  onChanged,
  onBack,
}: {
  lib?: Library;
  canManage: boolean;
  onChanged: () => void;
  onBack: () => void;
}) {
  const [scanMsg, setScanMsg] = useState("");
  const [error, setError] = useState("");
  // Bumped when a scan finishes, so the diagnostics list below reloads:
  // the scan that just ran is the one whose problems the user wants.
  const [scanNonce, setScanNonce] = useState(0);
  // A quick live size/count for this library alone, so a user who deletes
  // 200 GB and sees no free space is told where it went right here — trash
  // management itself lives on the Libraries page (GlobalTrashSection),
  // linked from the Trash row below.
  const [trash, setTrash] = useState<TrashListing | null>(null);

  const libID = lib?.id;
  const reachable = !!lib?.mounted;
  const loadTrash = useCallback(async () => {
    if (!libID || !reachable) {
      setTrash(null);
      return;
    }
    try {
      setTrash(await api.libraryTrash(libID));
    } catch {
      // A 403 (a viewer who typed the URL) or an offline library is not an
      // error to report here — it means there is no trash to show, so the
      // row simply does not appear.
      setTrash(null);
    }
  }, [libID, reachable]);
  useEffect(() => {
    loadTrash();
  }, [loadTrash, scanNonce]);

  if (!lib) {
    return (
      <div className="admin">
        <h2>Library not found</h2>
        <p className="hint">
          <a href="#/settings/libraries">← Back to Libraries</a>
        </p>
      </div>
    );
  }

  return (
    <div className="admin library-detail">
      <p className="hint">
        <a href="#/settings/libraries">← Libraries</a>
      </p>
      <h2>{lib.name}</h2>
      {!lib.mounted && (
        <div className="warning">
          This library is <b>offline</b> — its path is not mounted. It will not
          be scanned and its files cannot be played or edited, but its indexed
          records are preserved and remain searchable read-only. Reconnect the
          source to restore full access.
        </div>
      )}
      {error && <div className="error">{error}</div>}

      <dl className="lib-props">
        <dt>Status</dt>
        <dd className={lib.mounted ? undefined : "lib-offline"}>{libStatus(lib)}</dd>
        {/* An admin edits these in the form below; anyone else sees them here. */}
        {!canManage && (
          <>
            <dt>Type</dt>
            <dd>{lib.type}</dd>
            <dt>Path</dt>
            <dd className="path-dim">{lib.path}</dd>
          </>
        )}
        <dt>Files</dt>
        <dd>{lib.file_count.toLocaleString()}</dd>
        <dt>Size</dt>
        <dd>{formatSize(lib.total_size)}</dd>
        {trash && (
          <>
            <dt>Trash</dt>
            <dd>
              {trash.count === 0
                ? "empty"
                : `${formatSize(trash.bytes)} (${trash.count.toLocaleString()} ${
                    trash.count === 1 ? "file" : "files"
                  })`}{" "}
              <a href="#/settings/libraries">Manage trash →</a>
            </dd>
          </>
        )}
        <dt>Last scan</dt>
        <dd>
          {lib.last_scan ? new Date(lib.last_scan * 1000).toLocaleString() : "—"}
        </dd>
        <dt>Next scan</dt>
        <dd>
          {lib.next_scan
            ? new Date(lib.next_scan * 1000).toLocaleString()
            : (lib.scan_schedule || DEFAULT_FREQ) === "off"
              ? "Not scheduled"
              : "At the next opportunity"}
        </dd>
      </dl>

      {canManage && (
        <div className="actions">
          <LibraryActions
            lib={lib}
            onError={setError}
            onFinished={(s) => {
              setScanMsg(summarize(s));
              setScanNonce((n) => n + 1);
              onChanged();
            }}
          />
        </div>
      )}
      {scanMsg && <div className="hint">{scanMsg}</div>}

      {canManage ? (
        <LibrarySettings
          key={lib.id}
          lib={lib}
          onSaved={(rescan) => {
            if (rescan) {
              setScanMsg(
                "Saved. The path or type changed, so scan the library to bring its index up to date."
              );
            }
            onChanged();
          }}
          reports={
            <>
              <ActivitySection lib={lib} canManage={canManage} />
              {lib.writable && (
                <DiagnosticsSection lib={lib} reloadKey={scanNonce} />
              )}
              <DangerZone lib={lib} onRemoved={() => {
                onChanged();
                onBack();
              }} />
            </>
          }
        />
      ) : (
        <>
          {/* Not gated on canManage (the endpoint needs read access, not
              admin — these are the owner's own numbers) nor on lib.writable
              (a read-only library still serves bytes). */}
          <ActivitySection lib={lib} canManage={canManage} />
          {lib.writable && <DiagnosticsSection lib={lib} reloadKey={scanNonce} />}
        </>
      )}
    </div>
  );
}

// Schedule frequencies, and the defaults an unset value resolves to. These
// mirror config.ScanSchedules/LogSchedules and the Default* constants in
// internal/config — the server validates, so a mismatch here is a broken
// form rather than a broken database.
const SCAN_FREQS = ["off", "daily", "weekly"] as const;
const LOG_FREQS = ["off", "daily", "weekly", "monthly"] as const;
const DEFAULT_FREQ = "weekly";
const DEFAULT_LOG_MAX_AGE = 90;
const DEFAULT_LOG_MAX_ENTRIES = 1000;

const freqLabel = (f: string) => (f === "off" ? "Never" : prettyLabel(f));

// LibDraft is every setting on the library page, in the form the controls
// edit: the effective value (a default resolved, so an unset field and its
// default read the same) and number fields as the text typed. draftOf builds
// it from a saved library; patchOf turns the changed fields back into the
// wire's values, where a value equal to its built-in default is stored empty
// or 0 so the library keeps tracking that default if it ever changes.
interface LibDraft extends CoreValues {
  default_view: string;
  default_sort: string;
  default_sort_dir: string;
  folder_browsing: string;
  columns: string[];
  scan_schedule: string;
  backfill_date: string;
  diagnostics: string;
  log_schedule: string;
  log_max_age: string;
  log_max_entries: string;
  usage_stats: string;
  thumb_time: string;
  embed_default_thumbnail: boolean;
  hover_preview: boolean;
  hover_preview_frames: string;
  hover_preview_width: number;
  hover_preview_interval_ms: string;
  chapter_thumbnails: boolean;
  chapter_thumbnail_offset: string;
}

function draftOf(lib: Library): LibDraft {
  const views = viewsForType(lib.type);
  const sortable = sortableColumns(lib.type);
  return {
    path: lib.path,
    name: lib.name,
    id: lib.id,
    type: lib.type,
    structure: lib.structure,
    upload_placement: lib.upload_placement ?? "",
    inbox_path: lib.inbox_path ?? "",
    convert_quality: lib.convert_quality ?? "",
    default_view:
      lib.default_view && views.includes(lib.default_view as ViewKind)
        ? lib.default_view
        : defaultViewForType(lib.type),
    // A stored sort that no longer applies to the type reads as
    // the default order; saving anything then clears it.
    default_sort: lib.default_sort && sortable.includes(lib.default_sort) ? lib.default_sort : "",
    default_sort_dir: lib.default_sort_dir === "desc" ? "desc" : "asc",
    folder_browsing: lib.folder_browsing === "off" ? "off" : "",
    columns: resolveColumns(lib.type, lib.columns),
    scan_schedule: lib.scan_schedule || DEFAULT_FREQ,
    backfill_date:
      lib.backfill_date === "always" || lib.backfill_date === "never" ? lib.backfill_date : "",
    diagnostics: lib.diagnostics || "errors",
    log_schedule: lib.log_schedule || DEFAULT_FREQ,
    log_max_age: String(lib.log_max_age || DEFAULT_LOG_MAX_AGE),
    log_max_entries: String(lib.log_max_entries || DEFAULT_LOG_MAX_ENTRIES),
    usage_stats: lib.usage_stats || "",
    thumb_time: formatThumbOffset(lib.thumb_time),
    embed_default_thumbnail: !!lib.embed_default_thumbnail,
    hover_preview: lib.hover_preview !== false,
    hover_preview_frames: String(hoverPreviewFrameCount(lib.hover_preview_frames)),
    hover_preview_width: hoverPreviewWidth(lib.hover_preview_width),
    hover_preview_interval_ms: String(hoverPreviewIntervalMs(lib.hover_preview_interval_ms)),
    // For a type without video the server reports false whatever is stored,
    // so that false says nothing: show the default if the type is changed.
    chapter_thumbnails: !typeHasVideo(lib.type) || lib.chapter_thumbnails !== false,
    chapter_thumbnail_offset: String(chapterThumbOffset(lib)),
  };
}

const sameValue = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

// isWholeAtLeast reports whether text is a whole number >= min (and <= max).
function isWholeIn(text: string, min: number, max = Infinity): boolean {
  const n = Number(text);
  return text.trim() !== "" && Number.isInteger(n) && n >= min && n <= max;
}

// draftProblems lists what keeps the draft from being saved, in words.
function draftProblems(d: LibDraft): string[] {
  const out: string[] = [];
  if (!d.path.trim()) out.push("Path is required.");
  if (d.columns.length === 0) out.push("Keep at least one table column.");
  if (!isWholeIn(d.log_max_age, 0) || !isWholeIn(d.log_max_entries, 0)) {
    out.push("Diagnostics retention must be whole numbers, 0 or more.");
  }
  if (typeHasVideo(d.type)) {
    if (parseThumbOffset(d.thumb_time) === null) out.push("Thumbnail time must be a number, 0 or more.");
    if (!isWholeIn(d.hover_preview_frames, MIN_HOVER_PREVIEW_FRAMES, MAX_HOVER_PREVIEW_FRAMES)) {
      out.push(`Hover preview frames must be ${MIN_HOVER_PREVIEW_FRAMES}–${MAX_HOVER_PREVIEW_FRAMES}.`);
    }
    if (
      !isWholeIn(d.hover_preview_interval_ms, MIN_HOVER_PREVIEW_INTERVAL_MS, MAX_HOVER_PREVIEW_INTERVAL_MS)
    ) {
      out.push(
        `Hover preview interval must be ${MIN_HOVER_PREVIEW_INTERVAL_MS}–${MAX_HOVER_PREVIEW_INTERVAL_MS} ms.`
      );
    }
    if (!isWholeIn(d.chapter_thumbnail_offset, 0, MAX_CHAPTER_THUMB_OFFSET)) {
      out.push(`Chapter thumbnail offset must be a whole number, 0–${MAX_CHAPTER_THUMB_OFFSET}.`);
    }
  }
  return out;
}

// patchOf renders the changed fields as a PATCH body.
function patchOf(base: LibDraft, d: LibDraft, keys: (keyof LibDraft)[]): Partial<LibraryInput> {
  const p: Partial<LibraryInput> = {};
  const orDefault = (v: number, def: number) => (v === def ? 0 : v);
  for (const k of keys) {
    switch (k) {
      case "path":
      case "name":
      case "type":
      case "structure":
      case "upload_placement":
      case "inbox_path":
      case "folder_browsing":
      case "backfill_date":
      case "usage_stats":
        p[k] = d[k];
        break;
      case "convert_quality":
        p.convert_quality = typeCanConvert(d.type) ? d.convert_quality : "";
        break;
      case "default_view":
        p.default_view = d.default_view === defaultViewForType(d.type) ? "" : d.default_view;
        break;
      case "default_sort":
      case "default_sort_dir":
        p.default_sort = d.default_sort;
        p.default_sort_dir = d.default_sort === "" ? "" : d.default_sort_dir;
        break;
      case "columns":
        p.columns = sameValue(d.columns, defaultColumns(d.type)) ? [] : d.columns;
        break;
      case "scan_schedule":
        p.scan_schedule = d.scan_schedule === DEFAULT_FREQ ? "" : d.scan_schedule;
        break;
      case "log_schedule":
        p.log_schedule = d.log_schedule === DEFAULT_FREQ ? "" : d.log_schedule;
        break;
      case "log_max_age":
        p.log_max_age = orDefault(Number(d.log_max_age), DEFAULT_LOG_MAX_AGE);
        break;
      case "log_max_entries":
        p.log_max_entries = orDefault(Number(d.log_max_entries), DEFAULT_LOG_MAX_ENTRIES);
        break;
      case "diagnostics":
        p.diagnostics = d.diagnostics === "errors" ? "" : d.diagnostics;
        break;
      case "thumb_time":
        p.thumb_time = parseThumbOffset(d.thumb_time) ?? 0;
        break;
      case "embed_default_thumbnail":
      case "hover_preview":
        p[k] = d[k];
        break;
      case "hover_preview_frames":
        p.hover_preview_frames = orDefault(Number(d.hover_preview_frames), DEFAULT_HOVER_PREVIEW_FRAMES);
        break;
      case "hover_preview_width":
        p.hover_preview_width = d.hover_preview_width;
        break;
      case "hover_preview_interval_ms":
        p.hover_preview_interval_ms = orDefault(
          Number(d.hover_preview_interval_ms),
          DEFAULT_HOVER_PREVIEW_INTERVAL_MS
        );
        break;
      // Not sent for a type without video, where the controls are hidden: an
      // edit made before the type was changed must not replace the stored
      // choice. The offset is sent as it is, since 0 is a real value here
      // and not "the default".
      case "chapter_thumbnails":
        if (typeHasVideo(d.type)) p.chapter_thumbnails = d.chapter_thumbnails;
        break;
      case "chapter_thumbnail_offset":
        if (typeHasVideo(d.type)) p.chapter_thumbnail_offset = Number(d.chapter_thumbnail_offset);
        break;
      case "id":
        break; // never changes
    }
  }
  // A quality left set on a type that no longer converts would be refused.
  if (p.type !== undefined && !typeCanConvert(d.type) && base.convert_quality) {
    p.convert_quality = "";
  }
  return p;
}

// useLibraryDraft holds the page's edits as an overlay on the saved library:
// only fields the user touched, so a background refresh (a scan finishing)
// updates every other field without disturbing an edit in progress.
function useLibraryDraft(lib: Library, onSaved: (rescan: boolean) => void) {
  const base = useMemo(() => draftOf(lib), [lib]);
  const [edits, setEdits] = useState<Partial<LibDraft>>({});
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  // Set by a successful save and cleared, with the edits, once the
  // refreshed library arrives: clearing at once would flash the old values
  // back until it does.
  const [saved, setSaved] = useState(false);
  useEffect(() => {
    if (!saved) return;
    setEdits({});
    setSaved(false);
    // Runs on a new lib only: `saved` is read, not watched, or the clear
    // would fire the moment Save resolves, before the refresh lands.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [lib]);

  const draft: LibDraft = { ...base, ...edits };
  const isChanged = (k: keyof LibDraft) =>
    k in edits &&
    (k === "default_sort_dir"
      ? draft.default_sort !== "" && draft.default_sort_dir !== base.default_sort_dir
      : !sameValue(draft[k], base[k]));
  const changed = saved ? [] : (Object.keys(edits) as (keyof LibDraft)[]).filter(isChanged);
  const problems = draftProblems(draft);

  const set = (patch: Partial<LibDraft>) => setEdits((e) => ({ ...e, ...patch }));

  // A type change carries the settings that depend on the type with it: a
  // structure still at the old type's default moves to the new one's, as on
  // Add library; the default view and the columns follow the new type when
  // they were at the old one's defaults; and a sort column the new columns
  // no longer show falls back to the library order.
  const setType = (type: string) =>
    setEdits((e) => {
      const cur = { ...base, ...e };
      const next: Partial<LibDraft> = { type };
      if (cur.structure === DEFAULT_STRUCTURE[cur.type]) next.structure = DEFAULT_STRUCTURE[type] ?? "";
      if (
        cur.default_view === defaultViewForType(cur.type) ||
        !viewsForType(type).includes(cur.default_view as ViewKind)
      ) {
        next.default_view = defaultViewForType(type);
      }
      const available = availableColumns(type);
      const kept = cur.columns.filter((c) => available.includes(c));
      next.columns =
        sameValue(cur.columns, defaultColumns(cur.type)) || kept.length === 0
          ? defaultColumns(type)
          : kept;
      if (cur.default_sort && !sortableColumns(type).includes(cur.default_sort)) {
        next.default_sort = "";
      }
      return { ...e, ...next };
    });

  const setColumns = (columns: string[]) => setEdits((e) => ({ ...e, columns }));

  const save = async () => {
    if (changed.length === 0 || problems.length > 0) return;
    setSaving(true);
    setError("");
    try {
      await api.updateLibrary(lib.id, patchOf(base, draft, changed));
      setSaved(true);
      onSaved(changed.includes("type") || changed.includes("path"));
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  const discard = () => {
    setEdits({});
    setError("");
  };

  return { base, draft, set, setType, setColumns, isChanged, changed, problems, save, discard, saving, error };
}

// LibrarySettings is the page's settings form, grouped under headings, with
// the reports (`reports`) after it and the save bar last, so the bar stays
// pinned to the bottom of the window over the whole page.
function LibrarySettings({
  lib,
  onSaved,
  reports,
}: {
  lib: Library;
  onSaved: (rescan: boolean) => void;
  reports: React.ReactNode;
}) {
  const ctl = useLibraryDraft(lib, onSaved);
  const { draft: d, set, isChanged: ch } = ctl;
  const [browsing, setBrowsing] = useState(false);
  const fid = useId();
  const dirty = ctl.changed.length > 0;
  useLeaveGuard(dirty, `Discard your unsaved changes to ${lib.name}?`);

  const sortOptions = sortableColumns(d.type);
  const typeDefault = defaultSortForType(d.type);
  const views = viewsForType(d.type);
  const frames = Number(d.hover_preview_frames);
  const interval = Number(d.hover_preview_interval_ms);
  const loopValid =
    isWholeIn(d.hover_preview_frames, MIN_HOVER_PREVIEW_FRAMES, MAX_HOVER_PREVIEW_FRAMES) &&
    isWholeIn(d.hover_preview_interval_ms, MIN_HOVER_PREVIEW_INTERVAL_MS, MAX_HOVER_PREVIEW_INTERVAL_MS);

  return (
    <>
      <form
        className="user-form library-form settings-form"
        onSubmit={(e) => {
          e.preventDefault();
          ctl.save();
        }}
      >
        <h3>General</h3>
        <div className="form-rows">
          <LibraryCoreRows
            fid={fid}
            existing
            v={d}
            set={set}
            onName={(name) => set({ name })}
            onType={ctl.setType}
            onStructure={(structure) => set({ structure })}
            onBrowse={() => setBrowsing(true)}
            changed={ch}
          />
        </div>

        <h3>Browsing</h3>
        <div className="form-rows">
          <FormRow
            label="Default view"
            htmlFor={`${fid}-view`}
            changed={ch("default_view")}
            info="The layout this library opens in. Viewers can switch views themselves; their choice is remembered on their device and overrides this."
          >
            <select
              id={`${fid}-view`}
              value={d.default_view}
              onChange={(e) => set({ default_view: e.target.value })}
            >
              {views.map((v) => (
                <option key={v} value={v}>
                  {v === "grid" ? "Grid" : v === "table" ? "Table" : "List"}
                </option>
              ))}
            </select>
          </FormRow>
          <FormRow
            label="Default sort"
            htmlFor={`${fid}-sort`}
            changed={ch("default_sort") || ch("default_sort_dir")}
            info="What this library opens sorted by, newest first unless you choose otherwise: the default is the Date column for video, photo and mixed libraries and Modified for audio. Date sorts by the date tag, or by the file's modified time when it has none. Pick Path to list alphabetically. Viewers can re-sort by clicking a column header; their choice holds until they reset. A text search is always ranked by how well it matches, not by this. The column does not have to be one of the table columns below."
          >
            <div className="inline-controls">
              <select
                id={`${fid}-sort`}
                value={d.default_sort}
                onChange={(e) =>
                  // Choosing a column from the default starts in the default's
                  // direction (newest first), not ascending.
                  set({
                    default_sort: e.target.value,
                    ...(d.default_sort === "" && e.target.value !== ""
                      ? { default_sort_dir: typeDefault.desc ? "desc" : "asc" }
                      : {}),
                  })
                }
              >
                <option value="">
                  {`Default (${COLUMN_DEFS[typeDefault.key]?.label ?? typeDefault.key}, ${
                    typeDefault.desc ? "newest first" : "oldest first"
                  })`}
                </option>
                {sortOptions.map((k) => (
                  <option key={k} value={k}>
                    {COLUMN_DEFS[k]?.label ?? k}
                  </option>
                ))}
              </select>
              <select
                aria-label="Sort direction"
                value={d.default_sort === "" ? (typeDefault.desc ? "desc" : "asc") : d.default_sort_dir}
                disabled={d.default_sort === ""}
                onChange={(e) => set({ default_sort_dir: e.target.value })}
              >
                <option value="asc">Ascending</option>
                <option value="desc">Descending</option>
              </select>
            </div>
          </FormRow>
          <FormRow
            label="Folder browsing"
            htmlFor={`${fid}-folders`}
            changed={ch("folder_browsing")}
            info="Hide the folder tree when it adds nothing: a large music library laid out one folder per artist, say, where artist, album and genre filters already find everything. Moving, uploading and Organize still use the real folders."
          >
            <select
              id={`${fid}-folders`}
              value={d.folder_browsing}
              onChange={(e) => set({ folder_browsing: e.target.value })}
            >
              <option value="">Browse folders (default)</option>
              <option value="off">Hide folders</option>
            </select>
          </FormRow>
          <FormRow
            label="Table columns"
            top
            changed={ch("columns")}
            info="Which columns the table view shows, and their order. Shared by everyone who views the library."
          >
            <ColumnsEditor type={d.type} value={d.columns} onChange={ctl.setColumns} />
          </FormRow>
        </div>

        <h3>Scanning and maintenance</h3>
        <div className="form-rows">
          <FormRow
            label="Scan"
            htmlFor={`${fid}-scan`}
            changed={ch("scan_schedule")}
            info="How often the server scans this library on its own, around 3am local time. A scan indexes new and changed files; it never converts, retags or deletes. An offline library is skipped until next time."
          >
            <select
              id={`${fid}-scan`}
              value={d.scan_schedule}
              onChange={(e) => set({ scan_schedule: e.target.value })}
            >
              {SCAN_FREQS.map((f) => (
                <option key={f} value={f}>
                  {freqLabel(f)}
                </option>
              ))}
            </select>
          </FormRow>
          <FormRow
            label="Date backfill"
            htmlFor={`${fid}-backfill`}
            changed={ch("backfill_date")}
            info={
              'When a scanned file has no date tag, write one from its file-modification time. "Use global default" follows the setting on the Libraries page, except for audio, which stays unbackfilled unless this says Always: a date guessed from file time is usually wrong for an old recording.'
            }
          >
            <select
              id={`${fid}-backfill`}
              value={d.backfill_date}
              onChange={(e) => set({ backfill_date: e.target.value })}
            >
              <option value="">Use global default</option>
              <option value="always">Always</option>
              <option value="never">Never</option>
            </select>
          </FormRow>
          <FormRow
            label="Diagnostics"
            htmlFor={`${fid}-diag`}
            changed={ch("diagnostics")}
            info="Record what a scan could not read, and why (shown under Diagnostics below). A record holds a file path, a tool's error message and a time. Turning it off keeps no history: the next scan discards what is recorded."
          >
            <select
              id={`${fid}-diag`}
              value={d.diagnostics}
              onChange={(e) => set({ diagnostics: e.target.value })}
            >
              <option value="errors">Record problems</option>
              <option value="off">Off</option>
            </select>
          </FormRow>
          <FormRow
            label="Diagnostics cleanup"
            htmlFor={`${fid}-logfreq`}
            changed={ch("log_schedule") || ch("log_max_age") || ch("log_max_entries")}
            info="How often old diagnostics are trimmed, and what is kept: entries younger than the days given, up to the number of entries given. Findings about a file's condition (damage, a date that could not be set) are not trimmed: they stay until the file is found clean."
          >
            <div className="inline-controls">
              <select
                id={`${fid}-logfreq`}
                value={d.log_schedule}
                onChange={(e) => set({ log_schedule: e.target.value })}
              >
                {LOG_FREQS.map((f) => (
                  <option key={f} value={f}>
                    {freqLabel(f)}
                  </option>
                ))}
              </select>
              <span className="hint">keep</span>
              <input
                aria-label="Days to keep diagnostics"
                className="num"
                type="number"
                min={0}
                step={1}
                value={d.log_max_age}
                onChange={(e) => set({ log_max_age: e.target.value })}
              />
              <span className="hint">days, at most</span>
              <input
                aria-label="Most diagnostics entries to keep"
                className="num"
                type="number"
                min={0}
                step={1}
                value={d.log_max_entries}
                onChange={(e) => set({ log_max_entries: e.target.value })}
              />
              <span className="hint">entries</span>
            </div>
          </FormRow>
          <FormRow
            label="Activity totals"
            htmlFor={`${fid}-usage`}
            changed={ch("usage_stats")}
            info="Daily totals (bytes served, edits, failures) so this library's activity can be graphed below. They stay on this server. Turning this off deletes the totals already kept."
          >
            <select
              id={`${fid}-usage`}
              value={d.usage_stats}
              onChange={(e) => set({ usage_stats: e.target.value })}
            >
              <option value="">Keep</option>
              <option value="off">Do not keep</option>
            </select>
          </FormRow>
        </div>

        {typeHasVideo(d.type) && (
          <>
            <h3>Video</h3>
            <div className="form-rows">
              <FormRow
                label="Thumbnail time"
                htmlFor={`${fid}-thumb`}
                changed={ch("thumb_time")}
                info="How many seconds into a video its thumbnail is taken from, so a fade-in or title card does not become the poster. Used only for a video with no thumbnail of its own; an embedded one is always preferred."
              >
                <div className="inline-controls">
                  <input
                    id={`${fid}-thumb`}
                    className="num"
                    type="number"
                    min={0}
                    step={0.1}
                    placeholder={`${DEFAULT_THUMB_TIME}`}
                    value={d.thumb_time}
                    onChange={(e) => set({ thumb_time: e.target.value })}
                  />
                  <span className="hint">seconds</span>
                </div>
              </FormRow>
              <FormRow
                label="Embed thumbnail"
                htmlFor={`${fid}-embed`}
                changed={ch("embed_default_thumbnail")}
                info="Write that frame into each video that has no thumbnail, during its next scan, so it never needs generating again. Off by default: a scan never rewrites a media file unless this is on."
              >
                <input
                  id={`${fid}-embed`}
                  type="checkbox"
                  checked={d.embed_default_thumbnail}
                  onChange={(e) => set({ embed_default_thumbnail: e.target.checked })}
                />
              </FormRow>
              <FormRow
                label="Hover preview"
                htmlFor={`${fid}-hover`}
                changed={ch("hover_preview")}
                info="Hovering a video tile in the grid (long-press on iPad and iPhone) plays a short slideshow of frames from across the video, returning to the poster when the pointer leaves."
              >
                <input
                  id={`${fid}-hover`}
                  type="checkbox"
                  checked={d.hover_preview}
                  onChange={(e) => set({ hover_preview: e.target.checked })}
                />
              </FormRow>
              <FormRow
                label="Preview frames"
                htmlFor={`${fid}-frames`}
                top
                changed={
                  ch("hover_preview_frames") || ch("hover_preview_width") || ch("hover_preview_interval_ms")
                }
                info="How many frames the slideshow shows, how wide each is, and how long each stays up."
              >
                <div className="stack">
                  <div className="inline-controls">
                    <input
                      id={`${fid}-frames`}
                      className="num"
                      type="number"
                      min={MIN_HOVER_PREVIEW_FRAMES}
                      max={MAX_HOVER_PREVIEW_FRAMES}
                      step={1}
                      disabled={!d.hover_preview}
                      value={d.hover_preview_frames}
                      onChange={(e) => set({ hover_preview_frames: e.target.value })}
                    />
                    <span className="hint">frames,</span>
                    <select
                      aria-label="Frame width"
                      disabled={!d.hover_preview}
                      value={d.hover_preview_width}
                      onChange={(e) => set({ hover_preview_width: Number(e.target.value) })}
                    >
                      {HOVER_PREVIEW_WIDTHS.map((w) => (
                        <option key={w} value={w}>
                          {w}px
                        </option>
                      ))}
                    </select>
                    <span className="hint">wide,</span>
                    <input
                      aria-label="Interval in milliseconds"
                      className="num"
                      type="number"
                      min={MIN_HOVER_PREVIEW_INTERVAL_MS}
                      max={MAX_HOVER_PREVIEW_INTERVAL_MS}
                      step={100}
                      disabled={!d.hover_preview}
                      value={d.hover_preview_interval_ms}
                      onChange={(e) => set({ hover_preview_interval_ms: e.target.value })}
                    />
                    <span className="hint">ms each</span>
                  </div>
                  {d.hover_preview && loopValid && (
                    <span className="hint">
                      {hoverPreviewLoopSeconds(frames, interval).toFixed(1)} s per loop
                    </span>
                  )}
                  <ClearHoverCache lib={lib} />
                </div>
              </FormRow>
              <h4>Chapters</h4>
              <FormRow
                label="Chapter thumbnails"
                htmlFor={`${fid}-chthumbs`}
                changed={ch("chapter_thumbnails")}
                info="Show a picture beside each chapter in a video's Chapters tab. The pictures are made from the video when the tab is opened; the file is not changed."
              >
                <input
                  id={`${fid}-chthumbs`}
                  type="checkbox"
                  checked={d.chapter_thumbnails}
                  onChange={(e) => set({ chapter_thumbnails: e.target.checked })}
                />
              </FormRow>
              <FormRow
                label="Offset"
                htmlFor={`${fid}-choffset`}
                changed={ch("chapter_thumbnail_offset")}
                info="How far into the chapter its picture is taken, to get past a black frame or a fade. 0 is the chapter's first frame. It stays inside the chapter, and does not change where playback jumps to."
              >
                <div className="inline-controls">
                  <input
                    id={`${fid}-choffset`}
                    className="num"
                    type="number"
                    min={0}
                    max={MAX_CHAPTER_THUMB_OFFSET}
                    step={1}
                    placeholder={`${DEFAULT_CHAPTER_THUMB_OFFSET}`}
                    disabled={!d.chapter_thumbnails}
                    value={d.chapter_thumbnail_offset}
                    onChange={(e) => set({ chapter_thumbnail_offset: e.target.value })}
                  />
                  <span className="hint">seconds after the chapter starts</span>
                </div>
              </FormRow>
            </div>
          </>
        )}
      </form>
      {browsing && (
        <FolderPickerModal
          initialPath={d.path.trim()}
          onClose={() => setBrowsing(false)}
          onSelect={(path) => {
            set({ path });
            setBrowsing(false);
          }}
        />
      )}
      {reports}
      <SaveBar
        count={ctl.changed.length}
        problems={ctl.problems}
        error={ctl.error}
        saving={ctl.saving}
        onSave={ctl.save}
        onDiscard={ctl.discard}
      />
    </>
  );
}

// ClearHoverCache removes only this library's cached hover-preview frames.
// An immediate action, not a setting: a cleared frame simply re-renders on
// the next hover, so it needs neither Save nor a confirmation.
function ClearHoverCache({ lib }: { lib: Library }) {
  const [clearing, setClearing] = useState(false);
  const [msg, setMsg] = useState("");
  const clear = async () => {
    setClearing(true);
    setMsg("");
    try {
      const r = await api.clearHoverCacheLibrary(lib.id);
      setMsg(`Cleared ${r.deleted} file(s), ${formatSize(r.bytes)} freed.`);
    } catch (e) {
      setMsg(String((e as Error).message ?? e));
    } finally {
      setClearing(false);
    }
  };
  return (
    <span>
      <button type="button" className="linklike" onClick={clear} disabled={clearing}>
        {clearing ? "Clearing…" : "Clear hover preview cache"}
      </button>
      {msg && <span className="hint"> {msg}</span>}
    </span>
  );
}

// DangerZone holds the one action on the page that cannot be undone from
// the page: removing the library. Its files on disk are untouched, but its
// index, and its files' places in collections, are gone.
function DangerZone({ lib, onRemoved }: { lib: Library; onRemoved: () => void }) {
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const remove = async () => {
    setBusy(true);
    setError("");
    try {
      await api.deleteLibrary(lib.id);
      setConfirming(false);
      onRemoved();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="danger-zone">
      <h3>Danger zone</h3>
      <div className="danger-zone-row">
        <div>
          <b>Remove this library</b>
          <p className="hint">
            Drops its index and its files' places in collections. The files on disk are not
            touched, and adding the folder again rescans them.
          </p>
        </div>
        <button type="button" className="danger" onClick={() => setConfirming(true)}>
          Remove library
        </button>
      </div>
      {error && <div className="error">{error}</div>}
      {confirming && (
        <Modal title={`Remove ${lib.name}?`} onClose={() => setConfirming(false)}>
          <div className="modal-body">
            <p>
              Its {lib.file_count.toLocaleString()} indexed {lib.file_count === 1 ? "file is" : "files are"}{" "}
              dropped from the database, along with their places in collections. The files on disk
              are not touched.
            </p>
            <div className="modal-footer">
              <button type="button" onClick={() => setConfirming(false)}>
                Cancel
              </button>
              <button type="button" className="danger" onClick={remove} disabled={busy}>
                {busy ? "Removing…" : "Remove library"}
              </button>
            </div>
          </div>
        </Modal>
      )}
    </div>
  );
}

// EVENT_PAGE is how many diagnostics rows load at a time. The list is a
// diagnostic tool, not a feed — a first page that fits on screen with a
// "Load more" beats a long scroll nobody reads.
const EVENT_PAGE = 50;

// EVENT_LABELS names each event for a reader. The vocabulary is a contract
// (see internal/telemetry), so an unknown name here means the server is ahead
// of this build — show the raw name rather than a plausible-looking lie, which
// is what the old catch-all "Scan finished" did to every event added after it.
const EVENT_LABELS: Record<string, string> = {
  extract_failed: "Could not read metadata",
  upload_failed: "Upload was refused or could not be indexed",
  media_incomplete: "File was cut short — use Repair file",
  trailing_data: "Stray data after the media — use Repair file",
  backfill_failed: "Date could not be set",
  edit_list_replays: "Edit list replays media — use Repair file",
  repair_failed: "Repair did not complete",
  scan_done: "Scan finished",
  scan_error: "Scan failed",
  write_failed: "Edit could not be saved",
  write_torn: "Write did not complete — file damaged",
  convert_failed: "Conversion failed",
  delete_failed: "Delete did not finish",
  move_failed: "Move did not finish",
  job_failed: "Maintenance job failed",
};

// eventTitle renders one row's headline. A file-scoped event reads best as the
// path — it is what the user recognises and what they will click — while the
// library- and server-level ones carry their whole story in the label and
// `detail` beneath it.
function eventTitle(e: LibraryEvent): string {
  if (e.path) return e.path;
  return EVENT_LABELS[e.event] ?? e.event;
}

// eventKindLabel is the short badge beside a row, so a list mixing scan
// failures with a damaged file does not read as one undifferentiated pile.
function eventKindLabel(e: LibraryEvent): string {
  return EVENT_LABELS[e.event] ?? e.event;
}

// DiagnosticsSection shows what the last scan could not do. Whether it is
// recorded at all is a setting in the page's form above (Diagnostics).
//
// This is deliberately tucked away on the library page rather than given
// space in the app shell: when scans are clean there is nothing to show,
// and the entry point is the failure count in the scan summary, which is
// where the user actually notices something is wrong.
//
// The list needs admin rights on *this* library (the server gates it on
// canWrite, which the API reports as `writable`).
function DiagnosticsSection({ lib, reloadKey }: { lib: Library; reloadKey: number }) {
  const recording = lib.diagnostics !== "off";
  const [error, setError] = useState("");

  const [events, setEvents] = useState<LibraryEvent[]>([]);
  const [counts, setCounts] = useState<Record<string, number>>({});
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(false);
  const [open, setOpen] = useState(false);

  const load = useCallback(
    async (before?: number) => {
      setLoading(true);
      try {
        const r = await api.libraryEvents(lib.id, {
          limit: EVENT_PAGE,
          before,
        });
        setEvents((prev) => (before ? [...prev, ...r.events] : r.events));
        setCounts(r.counts);
        setHasMore(r.has_more);
      } catch (e) {
        setError(String((e as Error).message ?? e));
      } finally {
        setLoading(false);
      }
    },
    [lib.id]
  );

  // Load the counts on mount so the summary line is accurate before the
  // list is ever expanded, and again after each scan.
  useEffect(() => {
    if (recording) load();
  }, [recording, load, reloadKey]);

  const clear = async () => {
    setError("");
    try {
      await api.clearLibraryEvents(lib.id);
      setEvents([]);
      setCounts({});
      setHasMore(false);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  const problems = (counts.error ?? 0) + (counts.warn ?? 0);

  return (
    <div className="columns-config">
      <h3>Diagnostics</h3>
      <p className="hint">What the last scan could not read, and why.</p>
      {error && <div className="error">{error}</div>}

      {!recording && (
        <p className="hint">Recording is off (the Diagnostics setting above).</p>
      )}
      {recording && (
        <>
          <p className="hint">
            {problems === 0
              ? "No problems recorded."
              : `${problems} ${problems === 1 ? "entry" : "entries"} recorded.`}
            {problems > 0 && (
              <>
                {" "}
                <button
                  type="button"
                  className="linklike"
                  onClick={() => setOpen((v) => !v)}
                >
                  {open ? "Hide" : "Show"}
                </button>{" "}
                <button type="button" className="linklike" onClick={clear}>
                  Clear
                </button>
              </>
            )}
          </p>
          {open && (
            <table className="events">
              <tbody>
                {events.map((e) => (
                  <tr key={e.id} className={`event-${e.level}`}>
                    <td className="event-when">
                      {new Date(e.ts * 1000).toLocaleString()}
                    </td>
                    <td>
                      <div className="event-title">
                        {e.file_id ? (
                          <a href={`#/file/${e.file_id}`}>{eventTitle(e)}</a>
                        ) : (
                          eventTitle(e)
                        )}
                      </div>
                      {e.path && (
                        <div className="event-kind">{eventKindLabel(e)}</div>
                      )}
                      {e.detail && (
                        <div className="event-detail">{e.detail}</div>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          {open && hasMore && (
            <button
              type="button"
              onClick={() => load(events[events.length - 1]?.id)}
              disabled={loading}
            >
              {loading ? "Loading…" : "Load more"}
            </button>
          )}
        </>
      )}
    </div>
  );
}

// DamagedFilesSection is the Libraries page's overview of damaged files
// across every library the caller administers (TC-0231): the findings Repair
// file fixes, which otherwise sit in each library's Diagnostics list among
// scan history and unreadable-metadata rows, where nobody looks for them.
//
// Unlike the trash, the count costs one query, not a walk per library, so it
// is fetched on mount (and whenever the page's libraries reload, which every
// scan and edit causes) and the headline is always live. The server groups
// rows into files, orders errors first and gates each library; this only
// filters and renders. There is deliberately no Clear here: clearing a
// condition only hides damage that is still there. The remedy is on each
// file's own page.
function DamagedFilesSection({ show, reloadKey }: { show: boolean; reloadKey: unknown }) {
  const [data, setData] = useState<DamagedFiles>();
  const [error, setError] = useState("");
  const [open, setOpen] = useState(false);
  const [libFilter, setLibFilter] = useState(""); // "" = all libraries

  useEffect(() => {
    if (!show) return;
    let live = true;
    api
      .damagedFiles()
      .then((r) => {
        if (!live) return;
        setData(r);
        setError("");
      })
      .catch((e) => live && setError(String((e as Error).message ?? e)));
    return () => {
      live = false;
    };
  }, [show, reloadKey]);

  if (!show) return null;

  // The filter offers the libraries that have findings, in the order they
  // first appear; it is only worth a control when there are two or more.
  const libsWithFindings: { id: string; name: string }[] = [];
  for (const f of data?.items ?? []) {
    if (!libsWithFindings.some((l) => l.id === f.library)) {
      libsWithFindings.push({ id: f.library, name: f.library_name });
    }
  }
  const filter = libsWithFindings.some((l) => l.id === libFilter) ? libFilter : "";
  const items = (data?.items ?? []).filter((f) => !filter || f.library === filter);
  const total = data?.files ?? 0;

  return (
    <div className="columns-config">
      <h3>Damaged files</h3>
      <p className="hint">
        Files a scan found damaged, in every library you manage. Open one to use Repair file.
      </p>
      {error && <div className="error">{error}</div>}

      {libsWithFindings.length > 1 && (
        <label className="trash-lib-filter">
          Library:{" "}
          <select value={filter} onChange={(e) => setLibFilter(e.target.value)}>
            <option value="">All libraries</option>
            {libsWithFindings.map((l) => (
              <option key={l.id} value={l.id}>
                {l.name}
              </option>
            ))}
          </select>
        </label>
      )}

      {data && (
        <p className="hint">
          {total === 0
            ? "No damaged files found."
            : filter
              ? `${items.length.toLocaleString()} damaged ${items.length === 1 ? "file" : "files"} in ${
                  libsWithFindings.find((l) => l.id === filter)?.name ?? filter
                } (${total.toLocaleString()} in all libraries).`
              : `${total.toLocaleString()} damaged ${total === 1 ? "file" : "files"}.`}
          {total > 0 && (
            <>
              {" "}
              <button type="button" className="linklike" onClick={() => setOpen((v) => !v)}>
                {open ? "Hide" : "Show"}
              </button>
            </>
          )}
        </p>
      )}

      {open && items.length > 0 && (
        <table className="events">
          <tbody>
            {items.map((f) => (
              <tr
                key={`${f.library}\u0000${f.file_id}`}
                className={
                  f.findings.some((x) => x.level === "error") ? "event-error" : "event-warn"
                }
              >
                <td className="event-when">
                  {f.library_name}
                  {f.offline && " (offline)"}
                </td>
                <td>
                  <div className="event-title">
                    <a href={`#/file/${f.file_id}`}>{f.path}</a>
                  </div>
                  {f.findings.map((x) => (
                    <div key={x.event}>
                      <div className="event-kind">{EVENT_LABELS[x.event] ?? x.event}</div>
                      {x.detail && <div className="event-detail">{x.detail}</div>}
                    </div>
                  ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {open && data?.truncated && (
        <p className="hint">
          Showing the first {data.items.length.toLocaleString()} of {total.toLocaleString()}.
        </p>
      )}
      {data && data.not_recorded.length > 0 && (
        <p className="hint">
          Not recorded for {data.not_recorded.map((l) => l.library_name).join(", ")}: Diagnostics
          is off there, so damage in {data.not_recorded.length === 1 ? "that library" : "those libraries"}{" "}
          is not found.
        </p>
      )}
    </div>
  );
}

// TRASH_PAGE caps how many entries each library's listing fetches. The
// totals come back regardless, so a bigger trash still reports its size
// honestly — the cap only bounds the table, which is a cull tool rather
// than a browser.
const TRASH_PAGE = 500;

// entryKey identifies one trash entry across libraries — a bare path is
// only unique within its own library's trash.
function entryKey(library: string, path: string): string {
  return `${library}\u0000${path}`;
}

// MergedTrashEntry is one library's TrashEntry tagged with which library it
// came from, once several libraries' listings are merged into one view.
interface MergedTrashEntry extends TrashEntry {
  library: string;
  libraryName: string;
}

// GlobalTrashSection is trash across every library the caller can manage —
// one recycle bin, not one per library, on the Libraries page rather than a
// route of its own (same reasoning as before: when nothing has been deleted
// there is nothing to show, and the number a user actually wants — how much
// space this is costing — belongs beside the rest of this page's numbers).
//
// The at-a-glance total comes from each library's cached trash_bytes/
// trash_files (measured by a scan and by every delete or trash change the
// server makes) — never a live walk on page load,
// which would mean one filesystem walk per library on every visit to this
// page. Only opening the list does that: once, in parallel, one call per
// library via the existing per-library trash endpoint. A library that fails
// (offline, a role revoked mid-session) is dropped from the merge rather
// than failing the whole section.
//
// Everything here is permanent. A trashed file has no index row, so there is
// nothing to purge and nothing to restore; the trash *is* the undo, and this
// is the far side of it. Both actions say so before they run.
function GlobalTrashSection({
  libs,
  onChanged,
}: {
  libs: Library[];
  onChanged: () => void;
}) {
  const [libFilter, setLibFilter] = useState(""); // "" = all libraries
  const [open, setOpen] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [entries, setEntries] = useState<MergedTrashEntry[]>([]);
  const [perLibTotals, setPerLibTotals] = useState<
    Record<string, { bytes: number; count: number; truncated: boolean }>
  >({});
  const [unavailable, setUnavailable] = useState<string[]>([]);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [confirming, setConfirming] = useState<"selected" | "empty" | null>(null);
  const [acknowledged, setAcknowledged] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const load = useCallback(async () => {
    setLoading(true);
    setError("");
    const results = await Promise.all(
      libs.map(async (l) => {
        try {
          return { lib: l, r: await api.libraryTrash(l.id, TRASH_PAGE) };
        } catch {
          return { lib: l, r: null as TrashListing | null };
        }
      })
    );
    const nextEntries: MergedTrashEntry[] = [];
    const nextTotals: Record<string, { bytes: number; count: number; truncated: boolean }> = {};
    const failed: string[] = [];
    for (const { lib, r } of results) {
      if (!r) {
        failed.push(lib.name);
        continue;
      }
      nextTotals[lib.id] = { bytes: r.bytes, count: r.count, truncated: r.truncated };
      for (const e of r.entries) {
        nextEntries.push({ ...e, library: lib.id, libraryName: lib.name });
      }
    }
    setEntries(nextEntries);
    setPerLibTotals(nextTotals);
    setUnavailable(failed);
    setLoaded(true);
    setSelected(new Set());
    setLoading(false);
  }, [libs]);

  useEffect(() => {
    if (open) load();
  }, [open, load]);

  if (libs.length === 0) return null;

  const targetLibs = libFilter ? libs.filter((l) => l.id === libFilter) : libs;
  // Before a load, totals come from the cached (last-scanned) figures on
  // each library; afterward, the live per-library totals just fetched are
  // more accurate — including for a library whose fetch failed, which
  // contributes 0 rather than a stale cached number.
  const shownBytes = targetLibs.reduce(
    (n, l) => n + (loaded ? perLibTotals[l.id]?.bytes ?? 0 : l.trash_bytes),
    0
  );
  const shownCount = targetLibs.reduce(
    (n, l) => n + (loaded ? perLibTotals[l.id]?.count ?? 0 : l.trash_files),
    0
  );
  const anyTruncated = targetLibs.some((l) => perLibTotals[l.id]?.truncated);
  const visibleEntries = libFilter ? entries.filter((e) => e.library === libFilter) : entries;

  const toggleRow = (k: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      next.has(k) ? next.delete(k) : next.add(k);
      return next;
    });
  const allSelected =
    visibleEntries.length > 0 &&
    visibleEntries.every((e) => selected.has(entryKey(e.library, e.path)));
  const toggleAll = () =>
    setSelected((prev) => {
      const next = new Set(prev);
      for (const e of visibleEntries) {
        const k = entryKey(e.library, e.path);
        allSelected ? next.delete(k) : next.add(k);
      }
      return next;
    });

  const closeConfirm = () => {
    setConfirming(null);
    setAcknowledged(false);
  };

  const deleteSelected = async () => {
    setBusy(true);
    setError("");
    try {
      const byLib = new Map<string, string[]>();
      for (const k of selected) {
        const i = k.indexOf("\u0000");
        const libID = k.slice(0, i);
        const path = k.slice(i + 1);
        byLib.set(libID, [...(byLib.get(libID) ?? []), path]);
      }
      const results = await Promise.all(
        [...byLib.entries()].map(([libID, paths]) => api.deleteTrashEntries(libID, paths))
      );
      const deleted = results.reduce((n, r) => n + r.deleted, 0);
      const requested = results.reduce((n, r) => n + r.requested, 0);
      const bytes = results.reduce((n, r) => n + r.bytes, 0);
      const failed = results.flatMap((r) => r.failed);
      setMsg(`Deleted ${deleted} of ${requested} — ${formatSize(bytes)} freed.`);
      if (failed.length > 0) {
        setError(failed.map((f) => `${f.path}: ${f.reason}`).join("; "));
      }
      closeConfirm();
      await load();
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  // putBack restores the given rows: one from its own button, or the
  // selection. No confirmation, since nothing is destroyed. Rows not being
  // put back stay ticked.
  const putBack = async (keys: string[]) => {
    setBusy(true);
    setError("");
    setMsg("");
    try {
      const byLib = new Map<string, string[]>();
      for (const k of keys) {
        const i = k.indexOf("\u0000");
        const libID = k.slice(0, i);
        byLib.set(libID, [...(byLib.get(libID) ?? []), k.slice(i + 1)]);
      }
      const restored: { path: string; restored_path: string; warning?: string }[] = [];
      const problems: string[] = [];
      // Settled, not all: one library being scanned must not hide what
      // another one put back.
      const results = await Promise.allSettled(
        [...byLib.entries()].map(([libID, paths]) => api.restoreTrashEntries(libID, paths))
      );
      for (const r of results) {
        if (r.status === "rejected") {
          problems.push(String(r.reason?.message ?? r.reason));
          continue;
        }
        restored.push(...r.value.restored);
        problems.push(...r.value.failed.map((f) => `${f.path}: ${f.reason}`));
      }
      problems.push(
        ...restored.filter((r) => r.warning).map((r) => `${r.restored_path}: ${r.warning}`)
      );
      const renamed = restored.filter((r) => r.restored_path !== r.path);
      setMsg(
        `Put back ${restored.length} of ${keys.length}.` +
          (renamed.length > 0
            ? ` Renamed because the name was taken: ${renamed.map((r) => r.restored_path).join(", ")}.`
            : "")
      );
      setError(problems.join("; "));
      const stillSelected = new Set(selected);
      for (const k of keys) stillSelected.delete(k);
      await load();
      setSelected(stillSelected);
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  const empty = async () => {
    setBusy(true);
    setError("");
    try {
      const results = await Promise.all(targetLibs.map((l) => api.emptyTrash(l.id)));
      const deleted = results.reduce((n, r) => n + r.deleted, 0);
      const bytes = results.reduce((n, r) => n + r.bytes, 0);
      setMsg(`Trash emptied — ${deleted} file(s), ${formatSize(bytes)} freed.`);
      const targetIDs = new Set(targetLibs.map((l) => l.id));
      setEntries((prev) => prev.filter((e) => !targetIDs.has(e.library)));
      setSelected((prev) => {
        const next = new Set(prev);
        for (const k of prev) if (targetIDs.has(k.slice(0, k.indexOf("\u0000")))) next.delete(k);
        return next;
      });
      closeConfirm();
      onChanged();
      if (open) await load();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Trash</h3>
      <p className="hint">
        Deleted files are moved to <code>.tc-trash/</code> inside the library
        they came from, so they still take up disk space until they are
        removed from here. <b>Put back</b> returns a file to where it was,
        adding a number to its name if that is taken; it does not rejoin its
        collections. Deleting from the trash is permanent.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}

      <label className="trash-lib-filter">
        Library:{" "}
        <select value={libFilter} onChange={(e) => setLibFilter(e.target.value)}>
          <option value="">All libraries</option>
          {libs.map((l) => (
            <option key={l.id} value={l.id}>
              {l.name}
            </option>
          ))}
        </select>
      </label>

      <p className="hint">
        {/* Before a load the figure is the cached one, which anything that
            retires files outside the delete/trash endpoints (convert, cut,
            repair) leaves stale until the next scan or listing. So a cached
            zero is never the last word: it still offers a live look. */}
        {shownCount === 0
          ? loaded
            ? "The trash is empty."
            : "The trash was empty when last measured."
          : `${shownCount.toLocaleString()} ${
              shownCount === 1 ? "file" : "files"
            }, ${formatSize(shownBytes)}.`}
        {(shownCount > 0 || !loaded) && (
          <>
            {" "}
            <button
              type="button"
              className="linklike"
              onClick={() => setOpen((v) => !v)}
            >
              {open ? "Hide" : shownCount > 0 ? "Show" : "Check now"}
            </button>
          </>
        )}
        {shownCount > 0 && (
          <>
            {" "}
            <button
              type="button"
              className="linklike"
              onClick={() => setConfirming("empty")}
            >
              Empty trash
            </button>
          </>
        )}
      </p>

      {open && (shownCount > 0 || !loaded) && (
        <>
          {unavailable.length > 0 && (
            <p className="hint">
              {unavailable.length === 1 ? "1 library" : `${unavailable.length} libraries`}{" "}
              unavailable right now: {unavailable.join(", ")}.
            </p>
          )}
          <table className="events trash-list">
            <thead>
              <tr>
                <th className="sel">
                  <HeaderCheck
                    checked={allSelected}
                    indeterminate={selected.size > 0}
                    onChange={toggleAll}
                  />
                </th>
                <th>Library</th>
                <th>Path</th>
                <th>Size</th>
                <th>Modified</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {visibleEntries.map((e) => {
                const k = entryKey(e.library, e.path);
                return (
                  <tr key={k} className={selected.has(k) ? "selected" : undefined}>
                    <td className="sel">
                      <input
                        type="checkbox"
                        checked={selected.has(k)}
                        onChange={() => toggleRow(k)}
                      />
                    </td>
                    <td className="path-dim">
                      <a href={`#/libraries/${e.library}`}>{e.libraryName}</a>
                    </td>
                    <td className="path-dim">{e.path}</td>
                    <td className="event-when">{formatSize(e.size)}</td>
                    <td className="event-when">
                      {new Date(e.mtime * 1000).toLocaleString()}
                    </td>
                    <td>
                      <button type="button" disabled={busy} onClick={() => putBack([k])}>
                        Put back
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
          {loading && <p className="hint">Loading…</p>}
          {anyTruncated && !loading && (
            <p className="hint">
              Showing the {visibleEntries.length.toLocaleString()} most recent
              per library shown. Empty a library's trash to clear the rest.
            </p>
          )}
          <div className="actions">
            <button
              type="button"
              disabled={selected.size === 0 || busy}
              onClick={() => putBack([...selected])}
            >
              Put back {selected.size} selected
            </button>
            <button
              type="button"
              className="danger"
              disabled={selected.size === 0 || busy}
              onClick={() => setConfirming("selected")}
            >
              Delete {selected.size} selected
            </button>
          </div>
        </>
      )}

      {confirming === "selected" && (
        <Modal title="Delete from trash" onClose={closeConfirm}>
          <div className="bulk-note danger">
            <b>{selected.size}</b> file(s) will be deleted from their
            libraries' <code>.tc-trash/</code> permanently. This is not the
            same as deleting from the library — these files have already
            been deleted once, and there is nothing left to recover them
            from.
          </div>
          <div className="modal-footer">
            <button onClick={closeConfirm} disabled={busy}>
              Cancel
            </button>
            <button className="danger" onClick={deleteSelected} disabled={busy}>
              {busy ? "Deleting…" : `Delete ${selected.size}`}
            </button>
          </div>
        </Modal>
      )}

      {confirming === "empty" && (
        <Modal title="Empty trash" onClose={closeConfirm}>
          <div className="bulk-note danger">
            Everything in{" "}
            {libFilter ? "this library's trash" : `${targetLibs.length} libraries' trash`} —{" "}
            <b>{shownCount.toLocaleString()}</b> file(s), {formatSize(shownBytes)} — will be
            deleted permanently, freeing that space on each library's volume. This cannot be
            undone.
          </div>
          <label className="ack">
            <input
              type="checkbox"
              checked={acknowledged}
              onChange={(e) => setAcknowledged(e.target.checked)}
            />{" "}
            I understand that {shownCount.toLocaleString()} file(s) will be destroyed,
            including any not listed above.
          </label>
          <div className="modal-footer">
            <button onClick={closeConfirm} disabled={busy}>
              Cancel
            </button>
            <button
              className="danger"
              onClick={empty}
              disabled={busy || !acknowledged}
            >
              {busy ? "Emptying…" : "Empty trash"}
            </button>
          </div>
        </Modal>
      )}
    </div>
  );
}

function AccountSection({
  session,
  onSession,
}: {
  session: SessionInfo;
  onSession: (s: SessionInfo) => void;
}) {
  return (
    <div className="admin">
      <h2>Account</h2>
      <AccountLanguage session={session} onSession={onSession} />
      <p className="hint">Change the password for your account.</p>
      <ChangePasswordForm />
      <DeviceTokensPanel />
    </div>
  );
}

// AccountLanguage is the signed-in user's own interface language
// (users.language, TC-0220): Auto, or one language that overrides both the
// browser's and the server's.
function AccountLanguage({
  session,
  onSession,
}: {
  session: SessionInfo;
  onSession: (s: SessionInfo) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const change = async (language: string) => {
    setBusy(true);
    setError("");
    try {
      onSession(await api.updateMe({ language }));
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="setting-block">
      <h3>
        <GlobeIcon />
        Language
      </h3>
      <p className="hint">
        The language of the interface for your account. Auto follows your
        browser's language when the interface is available in it, otherwise
        the server's language. Only English is translated so far.
      </p>
      {error && <div className="error">{error}</div>}
      <UserLanguageSelect
        value={session.language ?? ""}
        disabled={busy || session.language === undefined}
        onChange={change}
      />
    </div>
  );
}

// DeviceTokensPanel mints and revokes API tokens (device tokens in the API),
// collapsed to one line until opened, since nothing but a script uses one
// yet; it starts open when the caller already has some. It is on the Account page rather than an admin
// page because a token belongs to the person, not the server: it carries
// their access to one library and nobody else's.
function DeviceTokensPanel() {
  const [tokens, setTokens] = useState<DeviceToken[]>([]);
  const [libs, setLibs] = useState<Library[]>([]);
  const [name, setName] = useState("");
  const [library, setLibrary] = useState("");
  const [minted, setMinted] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [open, setOpen] = useState(false);

  const reload = () =>
    api
      .deviceTokens()
      .then((r) => setTokens(r.tokens ?? []))
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    api
      .deviceTokens()
      .then((r) => {
        setTokens(r.tokens ?? []);
        if ((r.tokens ?? []).length > 0) setOpen(true);
      })
      .catch((e) => setError(String(e.message ?? e)));
    api
      .libraries()
      .then((l) => {
        setLibs(l);
        setLibrary((cur) => cur || l[0]?.id || "");
      })
      .catch(() => {});
  }, []);

  const create = async () => {
    setBusy(true);
    setError("");
    try {
      const res = await api.createDeviceToken({ name, library });
      // Shown once, and only here: the server keeps a bcrypt hash and
      // cannot produce it again.
      setMinted(res.token);
      setName("");
      await reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (t: DeviceToken) => {
    if (!confirm(`Revoke "${t.name || t.id}"? It stops working immediately.`)) return;
    try {
      await api.deleteDeviceToken(t.id);
      await reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  const when = (unix?: number) => (unix ? new Date(unix * 1000).toLocaleDateString() : "never");

  return (
    <details className="api-tokens" open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary>
        <b>API tokens</b> <span className="badge experimental">Experimental</span>{" "}
        <span className="hint">
          {tokens.length > 0
            ? `${tokens.length} ${tokens.length === 1 ? "token" : "tokens"}`
            : "Upload-only keys for scripts, one library each."}
        </span>
      </summary>
      <p className="hint">
        {API_TOKENS_HINT} Your password and browser session are unaffected by revoking one.
      </p>
      {error && <div className="error">{error}</div>}
      {minted && (
        <div className="bulk-note warn">
          Copy this now — it is shown once and cannot be recovered:
          <br />
          <code className="path-dim">{minted}</code>
          <br />
          <button onClick={() => setMinted("")}>Done</button>
        </div>
      )}
      <div className="edit-form">
        <label>
          Name
          <input
            value={name}
            placeholder="e.g. Phone, or backup script"
            onChange={(e) => setName(e.target.value)}
          />
        </label>
        <label>
          Uploads into
          <select value={library} onChange={(e) => setLibrary(e.target.value)}>
            {libs.map((l) => (
              <option key={l.id} value={l.id}>
                {l.name || l.id}
              </option>
            ))}
          </select>
        </label>
        <button onClick={create} disabled={busy || !library}>
          {busy ? "Creating…" : "Create API token"}
        </button>
      </div>
      {tokens.length === 0 ? (
        <p className="hint">No API tokens yet.</p>
      ) : (
        <table className="files users">
          <thead>
            <tr>
              <th>Name</th>
              <th>Library</th>
              <th>Created</th>
              <th>Last used</th>
              <th>Expires</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {tokens.map((t) => (
              <tr key={t.id}>
                <td>{t.name || <span className="path-dim">{t.id}</span>}</td>
                <td>{t.library}</td>
                <td>{when(t.created_at)}</td>
                <td>{when(t.last_used)}</td>
                <td>{when(t.expires_at)}</td>
                <td>
                  <button onClick={() => revoke(t)}>Revoke</button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </details>
  );
}
