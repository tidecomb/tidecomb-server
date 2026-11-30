// Settings screen: a left navigation of large buttons (Libraries, Users,
// Account) plus the selected section's content. Both the nav and the
// content are access-aware — Users is global-admin only, Libraries is
// visible to any signed-in user (the API already filters libraries to
// what the caller may see, and add/edit/delete are admin-only), and
// Account (change password) is only for a real, non-impersonating account.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ActivitySection } from "./activity";
import { FolderPickerModal } from "./folderpicker";
import {
  api,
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
  TranscodeMode,
  TrashEntry,
  TrashListing,
} from "./api";
import { AdminPage, ChangePasswordForm } from "./admin";
import { CollectionsPage } from "./collections";
import { JobQueuePage } from "./jobs";
import { SetupPage } from "./setup";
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
  HeaderCheck,
  kindsForType,
  MenuButton,
  MenuItem,
  Modal,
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
  section?: string;
}) {
  const allowed = sectionsFor(session);
  // Resolve the effective section: the requested one if permitted, else
  // the first available (users for admins, libraries otherwise).
  const active: Section =
    allowed.find((s) => s === section) ?? allowed[0] ?? "libraries";

  return (
    <div className="settings">
      <nav className="settings-nav">
        {allowed.map((s) => (
          <a
            key={s}
            href={`#/settings/${s}`}
            className={s === active ? "active" : ""}
          >
            {LABELS[s]}
          </a>
        ))}
        <SourceLink />
      </nav>
      <div className="settings-content">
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
          <CollectionsPage onChanged={onCollectionsChanged} />
        )}
        {active === "jobs" && <JobQueuePage />}
        {active === "server" && <ServerPage />}
        {active === "setup" && <SetupPage />}
        {active === "account" && <AccountSection />}
      </div>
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

const TYPES = ["video", "photo", "audio", "mixed"] as const;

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

interface Draft extends LibraryInput {
  editing: boolean; // true = existing library (id immutable)
}

function newDraft(): Draft {
  return {
    editing: false,
    id: "",
    name: "",
    path: "",
    type: "video",
    structure: DEFAULT_STRUCTURE.video,
    // On by default, per the decision: this is a feature a user knows
    // whether they want, offered at creation rather than left to be
    // discovered in a settings page. Ignored (and not sent) for a type
    // that can't hold video — see the submit handler below.
    hover_preview: true,
  };
}

function draftFrom(l: Library): Draft {
  return {
    editing: true,
    id: l.id,
    name: l.name,
    path: l.path,
    type: l.type,
    structure: l.structure,
    upload_placement: l.upload_placement,
    inbox_path: l.inbox_path,
    convert_quality: l.convert_quality,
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
// extra renders page-specific menu items below the scan tiers. The list row
// omits the menu entirely (menu={false}) — every item it could offer (the
// deeper scan tiers, Edit, Remove) already lives on the library's detail
// page, so a second copy on the row was just a click that led back to itself.
function LibraryActions({
  lib,
  onFinished,
  onError,
  extra,
  menu = true,
  refreshKey,
}: {
  lib: Library;
  onFinished: (s: ScanStatus) => void;
  onError: (msg: string) => void;
  extra?: (close: () => void) => React.ReactNode;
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
              {extra && (
                <>
                  <div className="menu-sep" />
                  {extra(close)}
                </>
              )}
            </>
          )}
        </MenuButton>
      )}
      {confirming?.confirm && (
        <Modal title={confirming.label.replace("…", "")} onClose={() => setConfirming(undefined)}>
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
        environment variables, not from here — Name and Discovery below are
        the settings you can change.
      </p>

      <ServerNameSetting />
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

// BackfillDateSetting is the global default for whether a scan writes a
// date tag derived from mtime into a file that has none. Off by default —
// unlike AlwaysCopySetting this isn't a troubleshooting escalation, it's a
// new automatic mutation of files scanning never used to touch, so it
// stays an explicit opt-in. A library can override this individually from
// its own detail page (see BackfillDateConfig in LibraryDetail).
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
      <GlobalTrashSection libs={trashEligible} onChanged={onChanged} />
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
      <AlwaysCopySetting canManage={canManage} />
      <BackfillDateSetting canManage={canManage} />
    </div>
  );
}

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
  const [idEdited, setIdEdited] = useState(draft.editing);
  const [structureEdited, setStructureEdited] = useState(
    draft.editing && draft.structure !== DEFAULT_STRUCTURE[draft.type]
  );
  const [error, setError] = useState("");
  const [browsing, setBrowsing] = useState(false);

  const onName = (name: string) =>
    setD((p) => ({ ...p, name, id: idEdited ? p.id : slugifyID(name) }));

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
      // convert_quality is only meaningful where conversion applies; never
      // send it set otherwise (the server would reject it).
      const convertQuality = typeCanConvert(d.type) ? (d.convert_quality ?? "") : "";
      // hover_preview is only ever meaningful for a video-capable type; a
      // photo/audio library sends false regardless of the checkbox's last
      // state (it isn't shown for those types, but the value can linger in
      // the draft after switching type away and back).
      const hoverPreview = typeHasVideo(d.type) ? (d.hover_preview ?? true) : false;
      if (d.editing) {
        await api.updateLibrary(d.id, {
          name: d.name,
          path: d.path,
          type: d.type,
          structure: d.structure,
          upload_placement: d.upload_placement ?? "",
          inbox_path: d.inbox_path ?? "",
          convert_quality: convertQuality,
        });
      } else {
        await api.createLibrary({
          id: d.id,
          name: d.name,
          path: d.path,
          type: d.type,
          structure: d.structure,
          upload_placement: d.upload_placement ?? "",
          inbox_path: d.inbox_path ?? "",
          convert_quality: convertQuality,
          hover_preview: hoverPreview,
        });
      }
      onDone(true);
    } catch (err) {
      setError(String((err as Error).message ?? err));
    }
  };

  return (
    <>
    <form className="user-form" onSubmit={submit}>
      <h3>{d.editing ? `Edit ${d.name || d.id}` : "New library"}</h3>
      <div className="fields">
        <label>
          Name
          <input
            value={d.name}
            autoFocus
            onChange={(e) => onName(e.target.value)}
          />
        </label>
        <label>
          ID
          <input
            value={d.id}
            disabled={d.editing}
            autoCapitalize="none"
            placeholder="auto-generated from name"
            onChange={(e) => {
              setIdEdited(true);
              setD({ ...d, id: e.target.value });
            }}
          />
        </label>
        <label>
          Type
          <select value={d.type} onChange={(e) => onType(e.target.value)}>
            {TYPES.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </label>
        {d.editing && (
          <p className="hint">
            Changing the type changes which files are indexed — rescan after saving.
            Narrowing (e.g. mixed → video) purges the records of files the new type
            no longer accepts.
          </p>
        )}
        {!d.editing && typeHasVideo(d.type) && (
          <>
            <label>
              <input
                type="checkbox"
                checked={d.hover_preview ?? true}
                onChange={(e) => setD({ ...d, hover_preview: e.target.checked })}
              />{" "}
              Hover preview
            </label>
            <p className="hint">
              Hovering a video tile (long-press on iPad/iPhone) plays a short
              slideshow of frames sampled across the clip in place of the poster.
              On by default; the full set of frame-count, width and interval
              settings is editable later from this library's page.
            </p>
          </>
        )}
        <div className="path-field">
          <label>
            Path
            <input
              value={d.path}
              autoCapitalize="none"
              placeholder="/absolute/path/to/media"
              onChange={(e) => setD({ ...d, path: e.target.value })}
            />
          </label>
          <button type="button" onClick={() => setBrowsing(true)}>
            Browse…
          </button>
        </div>
        <label>
          Structure
          <input
            value={d.structure}
            autoCapitalize="none"
            placeholder="optional destination template"
            onChange={(e) => {
              setStructureEdited(true);
              setD({ ...d, structure: e.target.value });
            }}
          />
        </label>
        <p className="hint">
          Destination template of {"{token}"} segments (e.g. artist, album, title, track, year,
          month, filename). A token can carry quoted affixes that appear only when it has a value —
          {' {track" - "}'} drops the number and its separator for an untracked file, and
          {' {year}/{month"/"}{filename}'} drops the month directory for a file tagged with only a
          year.
        </p>
        <label>
          Uploads land in
          <select
            value={d.upload_placement ?? ""}
            onChange={(e) => setD({ ...d, upload_placement: e.target.value })}
          >
            <option value="">The structure above, inbox as fallback (default)</option>
            <option value="inbox">The inbox, always</option>
          </select>
        </label>
        <label>
          Inbox folder
          <input
            value={d.inbox_path ?? ""}
            autoCapitalize="none"
            placeholder="Inbox"
            onChange={(e) => setD({ ...d, inbox_path: e.target.value })}
          />
        </label>
        <p className="hint">
          Where an uploaded file goes when its metadata cannot fill the structure above — an
          undated photo has no year to file under, and scattering those into{" "}
          <code>Unknown Year</code> folders hides them. The inbox is a normal folder inside the
          library: browse it, tag what is in it, then run Organize to file it. Organize sends
          untagged files here too.
        </p>
        {typeCanConvert(d.type) && (
          <>
            <label>
              Conversion audio quality
              <select
                value={d.convert_quality ?? ""}
                onChange={(e) => setD({ ...d, convert_quality: e.target.value })}
              >
                <option value="">Medium (default) — AAC 192k</option>
                <option value="low">Low — AAC 128k</option>
                <option value="medium">Medium — AAC 192k</option>
                <option value="high">High — AAC 256k</option>
              </select>
            </label>
            <p className="hint">
              Bitrate used by <code>tidecomb convert</code> when it has to re-encode audio: a
              track MP4 cannot store beside a converted video (mainly the ADPCM audio
              cameras pair with MJPEG), or a legacy audio file being converted to .m4a.
              Audio that can be copied is never touched and the picture is never
              re-encoded, so this has no effect on scans or on most video files.
            </p>
          </>
        )}
      </div>
      {error && <div className="error">{error}</div>}
      <div className="actions">
        <button className="primary" type="submit">
          {d.editing ? "Save" : "Create"}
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
        onSelect={(path) => {
          setD((p) => ({ ...p, path }));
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

// LibraryDetail is the per-library drill-in page (#/libraries/{id}): full
// properties, live status/stats with an offline warning, admin actions
// (scan/edit/remove), and the list-column configuration.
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
  const [editing, setEditing] = useState(false);
  const [scanMsg, setScanMsg] = useState("");
  const [error, setError] = useState("");
  // Bumped when a scan finishes, so the diagnostics list below reloads:
  // the scan that just ran is the one whose problems the user wants.
  const [scanNonce, setScanNonce] = useState(0);
  // A quick live size/count for this library alone, so a user who deletes
  // 200 GB and sees no free space is told where it went right here — trash
  // management itself now lives on the Libraries page (GlobalTrashSection),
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
      // row and the section below simply do not appear.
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

  const remove = async () => {
    if (
      !window.confirm(
        `Remove library "${lib.name}"? Its indexed files are dropped from the ` +
          `database (the files on disk are untouched).`
      )
    )
      return;
    try {
      await api.deleteLibrary(lib.id);
      onChanged();
      onBack();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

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
      {scanMsg && <div className="hint">{scanMsg}</div>}

      <dl className="lib-props">
        <dt>Status</dt>
        <dd className={lib.mounted ? undefined : "lib-offline"}>{libStatus(lib)}</dd>
        <dt>Type</dt>
        <dd>{lib.type}</dd>
        <dt>Path</dt>
        <dd className="path-dim">{lib.path}</dd>
        <dt>Structure</dt>
        <dd className="path-dim">{lib.structure || "—"}</dd>
        <dt>Uploads land in</dt>
        <dd className="path-dim">
          {lib.upload_placement === "inbox"
            ? `${lib.inbox_path || "Inbox"}/ (always)`
            : `the structure above, or ${lib.inbox_path || "Inbox"}/ when it cannot be filled`}
        </dd>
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
            extra={(close) => (
              <>
                <MenuItem
                  label={editing ? "Cancel edit" : "Edit config"}
                  onClick={() => {
                    close();
                    setEditing((v) => !v);
                  }}
                />
                <MenuItem
                  label="Remove"
                  danger
                  onClick={() => {
                    close();
                    remove();
                  }}
                />
              </>
            )}
          />
        </div>
      )}

      {canManage && editing && (
        <LibraryForm
          draft={draftFrom(lib)}
          onDone={(saved) => {
            setEditing(false);
            if (saved) onChanged();
          }}
        />
      )}

      {canManage && viewsForType(lib.type).length > 1 && (
        <DefaultViewConfig lib={lib} onChanged={onChanged} />
      )}

      {canManage && <FolderBrowsingConfig lib={lib} onChanged={onChanged} />}
      {canManage && <BackfillDateConfig lib={lib} onChanged={onChanged} />}

      {canManage && <ColumnsConfig lib={lib} onChanged={onChanged} />}

      {canManage && <DefaultSortConfig lib={lib} onChanged={onChanged} />}

      {canManage && <ScheduleConfig lib={lib} onChanged={onChanged} />}

      {canManage && (lib.type === "video" || lib.type === "mixed") && (
        <ThumbTimeConfig lib={lib} onChanged={onChanged} />
      )}

      {canManage && (lib.type === "video" || lib.type === "mixed") && (
        <HoverPreviewConfig lib={lib} onChanged={onChanged} />
      )}

      {/* Deliberately gated on neither canManage (the endpoint needs read
          access, not admin — these are the owner's own numbers) nor
          lib.writable (a read-only library still serves bytes; that gate
          belongs to Diagnostics). It sits after Schedule so the prose about
          switching totals back on points at a control just above. */}
      <ActivitySection lib={lib} canManage={canManage} />

      {lib.writable && (
        <DiagnosticsSection
          lib={lib}
          canManage={canManage}
          onChanged={onChanged}
          reloadKey={scanNonce}
        />
      )}
    </div>
  );
}

// DefaultViewConfig sets the layout a library opens in (list/table/grid).
// Every type now offers all three (see viewsForType), so the "more than
// one view" gate above is always true — kept anyway as the general rule
// rather than special-cased away. Stored empty when it matches the
// built-in default so the per-type default keeps tracking.
function DefaultViewConfig({
  lib,
  onChanged,
}: {
  lib: Library;
  onChanged: () => void;
}) {
  const views = viewsForType(lib.type);
  const builtIn = defaultViewForType(lib.type);
  const current =
    lib.default_view && views.includes(lib.default_view as ViewKind)
      ? lib.default_view
      : builtIn;
  const [value, setValue] = useState<string>(current);
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, {
        default_view: value === builtIn ? "" : value,
      });
      setMsg("Default view saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Default view</h3>
      <p className="hint">
        The layout this library opens in. Viewers can switch views themselves;
        their choice is remembered on their device and overrides this default.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <div className="column-add">
        <select value={value} onChange={(e) => setValue(e.target.value)}>
          {views.map((v) => (
            <option key={v} value={v}>
              {v === "grid" ? "Grid" : v === "table" ? "Table" : "List"}
            </option>
          ))}
        </select>
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || value === current}
        >
          {saving ? "Saving…" : "Save"}
        </button>
      </div>
    </div>
  );
}

// FolderBrowsingConfig hides a library's directory tree from browsing
// clients — the dashboard sidebar's tree, and the Apple client's folder
// rows — without touching how the library is organized on disk: move,
// upload placement and organize all still resolve real directories.
// Modeled on DefaultViewConfig.
function FolderBrowsingConfig({
  lib,
  onChanged,
}: {
  lib: Library;
  onChanged: () => void;
}) {
  const current = lib.folder_browsing === "off" ? "off" : "";
  const [value, setValue] = useState<string>(current);
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, { folder_browsing: value });
      setMsg("Folder browsing saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Folder browsing</h3>
      <p className="hint">
        Useful once a library has hundreds or thousands of folders in its
        root — a large music library laid out one folder per artist, for
        example — where path, artist, album and genre filtering already find
        anything the folder tree would, and the tree itself is just scrolling
        to get past.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <div className="column-add">
        <select value={value} onChange={(e) => setValue(e.target.value)}>
          <option value="">Browse folders (default)</option>
          <option value="off">Hide folders</option>
        </select>
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || value === current}
        >
          {saving ? "Saving…" : "Save"}
        </button>
      </div>
    </div>
  );
}

// BackfillDateConfig overrides the server-wide date-backfill default for
// one library. "always"/"never" apply library-wide; the default ("") falls
// through to the global setting for photo/video files, but an audio-kind
// file stays unbackfilled either way unless this is explicitly "always" —
// see internal/dateset.ShouldBackfill for why that isn't just this
// library's Type, and matters for a mixed library holding audio too.
function BackfillDateConfig({
  lib,
  onChanged,
}: {
  lib: Library;
  onChanged: () => void;
}) {
  const current =
    lib.backfill_date === "always" || lib.backfill_date === "never"
      ? lib.backfill_date
      : "";
  const [value, setValue] = useState<string>(current);
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, { backfill_date: value });
      setMsg("Date backfill saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Date backfill</h3>
      <p className="hint">
        Overrides the server-wide setting for this library. An audio file
        stays unbackfilled even when this is "Use global default" and the
        global setting is on — its date tag is conventionally year-only, and
        a specific date guessed from file-modification time is more likely
        wrong than useful for an old recording. Choose "Always" to opt this
        library's audio in anyway.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <div className="column-add">
        <select value={value} onChange={(e) => setValue(e.target.value)}>
          <option value="">Use global default</option>
          <option value="always">Always</option>
          <option value="never">Never</option>
        </select>
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || value === current}
        >
          {saving ? "Saving…" : "Save"}
        </button>
      </div>
    </div>
  );
}

// DefaultSortConfig sets the column (and direction) a library opens sorted
// by when a viewer has not clicked a column header. The field choices are
// limited to the library's displayed, sortable columns; picking "Default"
// stores empty and the browse falls back to the server's library/path
// order. Modeled on DefaultViewConfig.
function DefaultSortConfig({
  lib,
  onChanged,
}: {
  lib: Library;
  onChanged: () => void;
}) {
  const options = sortableColumns(lib.type, lib.columns);
  // A stored default_sort that is no longer a displayed sortable column
  // (e.g. its column was removed) reads as "Default" here rather than an
  // invalid selection; saving then clears it.
  const stored = lib.default_sort && options.includes(lib.default_sort)
    ? lib.default_sort
    : "";
  const [field, setField] = useState<string>(stored);
  const [dir, setDir] = useState<string>(
    lib.default_sort_dir === "desc" ? "desc" : "asc"
  );
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const storedDir = lib.default_sort_dir === "desc" ? "desc" : "asc";
  const dirty = field !== stored || (field !== "" && dir !== storedDir);

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, {
        default_sort: field,
        default_sort_dir: field === "" ? "" : dir,
      });
      setMsg("Default sort saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Default sort</h3>
      <p className="hint">
        The column this library opens sorted by. Viewers can re-sort by
        clicking a column header; their choice overrides this until they
        reset. Only displayed, sortable columns can be chosen — add a column
        in List columns first to sort by it.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <div className="column-add">
        <select value={field} onChange={(e) => setField(e.target.value)}>
          <option value="">Default (library order)</option>
          {options.map((k) => (
            <option key={k} value={k}>
              {COLUMN_DEFS[k]?.label ?? k}
            </option>
          ))}
        </select>
        <select
          value={dir}
          disabled={field === ""}
          onChange={(e) => setDir(e.target.value)}
        >
          <option value="asc">Ascending</option>
          <option value="desc">Descending</option>
        </select>
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || !dirty}
        >
          {saving ? "Saving…" : "Save"}
        </button>
      </div>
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

// ScheduleConfig edits how often the server maintains this library on its
// own: an index scan, and the trimming of the scan diagnostics below.
//
// Empty/zero is stored for anything left at its built-in default, matching
// default_view and diagnostics — so a library that was never configured
// keeps tracking the default if it ever changes, rather than being pinned
// to whatever it happened to be on the day someone opened this form.
function ScheduleConfig({
  lib,
  onChanged,
}: {
  lib: Library;
  onChanged: () => void;
}) {
  const currentScan = lib.scan_schedule || DEFAULT_FREQ;
  const currentLog = lib.log_schedule || DEFAULT_FREQ;
  const currentAge = lib.log_max_age || DEFAULT_LOG_MAX_AGE;
  const currentEntries = lib.log_max_entries || DEFAULT_LOG_MAX_ENTRIES;

  const currentUsage = lib.usage_stats || "";

  const [scan, setScan] = useState(currentScan);
  const [log, setLog] = useState(currentLog);
  const [usage, setUsage] = useState(currentUsage);
  const [age, setAge] = useState(String(currentAge));
  const [entries, setEntries] = useState(String(currentEntries));
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const ageNum = Number(age);
  const entriesNum = Number(entries);
  const valid =
    Number.isInteger(ageNum) &&
    ageNum >= 0 &&
    Number.isInteger(entriesNum) &&
    entriesNum >= 0;
  const dirty =
    scan !== currentScan ||
    log !== currentLog ||
    ageNum !== currentAge ||
    entriesNum !== currentEntries ||
    usage !== currentUsage;

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, {
        scan_schedule: scan === DEFAULT_FREQ ? "" : scan,
        log_schedule: log === DEFAULT_FREQ ? "" : log,
        log_max_age: ageNum === DEFAULT_LOG_MAX_AGE ? 0 : ageNum,
        log_max_entries:
          entriesNum === DEFAULT_LOG_MAX_ENTRIES ? 0 : entriesNum,
        usage_stats: usage,
      });
      setMsg("Schedule saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Schedule</h3>
      <p className="hint">
        Maintenance the server runs on its own, around 3am local time. Jobs run
        one at a time, and a library that is offline when its turn comes is
        skipped and picked up next time rather than being scanned late.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}

      <div className="column-add">
        <label htmlFor={`scan-freq-${lib.id}`}>Scan</label>
        <select
          id={`scan-freq-${lib.id}`}
          value={scan}
          onChange={(e) => setScan(e.target.value)}
        >
          {SCAN_FREQS.map((f) => (
            <option key={f} value={f}>
              {freqLabel(f)}
            </option>
          ))}
        </select>
        <span className="hint">
          Indexes new and changed files. Never converts, retags or deletes.
        </span>
      </div>

      <div className="column-add">
        <label htmlFor={`log-freq-${lib.id}`}>Log cleanup</label>
        <select
          id={`log-freq-${lib.id}`}
          value={log}
          onChange={(e) => setLog(e.target.value)}
        >
          {LOG_FREQS.map((f) => (
            <option key={f} value={f}>
              {freqLabel(f)}
            </option>
          ))}
        </select>
        <span className="hint">Trims the scan diagnostics below.</span>
      </div>

      <div className="column-add">
        <label htmlFor={`usage-${lib.id}`}>Activity totals</label>
        <select
          id={`usage-${lib.id}`}
          value={usage}
          onChange={(e) => setUsage(e.target.value)}
        >
          <option value="">Keep</option>
          <option value="off">Do not keep</option>
        </select>
        {/* Says what it is FOR, not just what it does: a switch labelled only
            "usage statistics" invites people to turn it off to be safe,
            without knowing they are switching off a feature they might want. */}
        <span className="hint">
          Daily totals — bytes served, edits, failures — so this library&rsquo;s
          activity can be graphed. They stay on this server. Turning this off
          deletes the totals already kept.
        </span>
      </div>

      <div className="column-add">
        <label htmlFor={`log-age-${lib.id}`}>Keep for</label>
        <input
          id={`log-age-${lib.id}`}
          type="number"
          min={0}
          step={1}
          value={age}
          onChange={(e) => setAge(e.target.value)}
          style={{ width: "6em" }}
        />
        <span className="hint">days</span>
        <label htmlFor={`log-entries-${lib.id}`}>and at most</label>
        <input
          id={`log-entries-${lib.id}`}
          type="number"
          min={0}
          step={1}
          value={entries}
          onChange={(e) => setEntries(e.target.value)}
          style={{ width: "7em" }}
        />
        <span className="hint">entries</span>
      </div>

      <div className="column-add">
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || !dirty || !valid}
        >
          {saving ? "Saving…" : "Save"}
        </button>
        {!valid && (
          <span className="hint">
            Retention values must be whole numbers, 0 or more.
          </span>
        )}
      </div>
    </div>
  );
}

// ThumbTimeConfig edits the library's default video-thumbnail seek offset
// — how far into a video its poster frame is grabbed from, skipping past
// fade-ins and title cards. Video/mixed libraries only; a photo- or
// audio-only library has no thumbnail to seek into.
function ThumbTimeConfig({ lib, onChanged }: { lib: Library; onChanged: () => void }) {
  const current = lib.thumb_time || DEFAULT_THUMB_TIME;
  const [text, setText] = useState(formatThumbOffset(lib.thumb_time));
  const [embed, setEmbed] = useState(!!lib.embed_default_thumbnail);
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const parsed = parseThumbOffset(text);
  const valid = parsed !== null;
  const dirty =
    (valid && parsed !== current) || embed !== !!lib.embed_default_thumbnail;

  const save = async () => {
    if (parsed === null) return;
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, {
        thumb_time: parsed,
        embed_default_thumbnail: embed,
      });
      setMsg("Thumbnail settings saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Thumbnails</h3>
      <p className="hint">
        How many seconds into a video its thumbnail is grabbed from, so a
        fade-in or title card doesn&rsquo;t end up as the poster — used only
        for a video that has no embedded thumbnail of its own; one already
        embedded (by a camera, an editing app, or the setting below) is
        always preferred.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <div className="column-add">
        <label htmlFor={`thumb-time-${lib.id}`}>Seek to</label>
        <input
          id={`thumb-time-${lib.id}`}
          type="number"
          min={0}
          step={0.1}
          placeholder={`default (${DEFAULT_THUMB_TIME}s)`}
          value={text}
          onChange={(e) => setText(e.target.value)}
          style={{ width: "8em" }}
        />
        <span className="hint">seconds</span>
        {!valid && <span className="hint">Must be a number, 0 or more.</span>}
      </div>
      <div className="column-add">
        <label htmlFor={`embed-thumb-${lib.id}`}>
          <input
            id={`embed-thumb-${lib.id}`}
            type="checkbox"
            checked={embed}
            onChange={(e) => setEmbed(e.target.checked)}
          />{" "}
          Embed this default as the file&rsquo;s own thumbnail when a video
          has none
        </label>
        <span className="hint">
          Written into the video during its next scan, so it never needs
          regenerating again. Off by default — a scan never rewrites a
          media file without this being turned on.
        </span>
      </div>
      <div className="column-add">
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || !dirty || !valid}
        >
          {saving ? "Saving…" : "Save"}
        </button>
      </div>
    </div>
  );
}

// HoverPreviewConfig edits the library's hover-preview slideshow settings:
// on/off, frame count, frame width and per-frame interval, in one card —
// the same "full set together" shape as ThumbTimeConfig above. Video/mixed
// libraries only; a photo- or audio-only library has no video to preview.
function HoverPreviewConfig({ lib, onChanged }: { lib: Library; onChanged: () => void }) {
  const [enabled, setEnabled] = useState(lib.hover_preview !== false);
  const [framesText, setFramesText] = useState(String(hoverPreviewFrameCount(lib.hover_preview_frames)));
  const [width, setWidth] = useState(hoverPreviewWidth(lib.hover_preview_width));
  const [intervalText, setIntervalText] = useState(
    String(hoverPreviewIntervalMs(lib.hover_preview_interval_ms))
  );
  const [saving, setSaving] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const frames = Number(framesText);
  const interval = Number(intervalText);
  const framesValid =
    Number.isInteger(frames) && frames >= MIN_HOVER_PREVIEW_FRAMES && frames <= MAX_HOVER_PREVIEW_FRAMES;
  const intervalValid =
    Number.isInteger(interval) &&
    interval >= MIN_HOVER_PREVIEW_INTERVAL_MS &&
    interval <= MAX_HOVER_PREVIEW_INTERVAL_MS;
  const valid = framesValid && intervalValid;

  const dirty =
    enabled !== (lib.hover_preview !== false) ||
    (framesValid && frames !== hoverPreviewFrameCount(lib.hover_preview_frames)) ||
    width !== hoverPreviewWidth(lib.hover_preview_width) ||
    (intervalValid && interval !== hoverPreviewIntervalMs(lib.hover_preview_interval_ms));

  const save = async () => {
    if (!valid) return;
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, {
        hover_preview: enabled,
        hover_preview_frames: frames === DEFAULT_HOVER_PREVIEW_FRAMES ? 0 : frames,
        hover_preview_width: width,
        hover_preview_interval_ms: interval === DEFAULT_HOVER_PREVIEW_INTERVAL_MS ? 0 : interval,
      });
      setMsg("Hover preview settings saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  // clearCache removes only this library's cached hover-preview frames,
  // leaving every other library's alone — the settings card's own scope,
  // distinct from Settings > Server's global clear. Not destructive in any
  // lasting sense: a cleared frame simply re-renders on the next hover.
  const clearCache = async () => {
    setClearing(true);
    setMsg("");
    setError("");
    try {
      const r = await api.clearHoverCacheLibrary(lib.id);
      setMsg(`Cleared — ${r.deleted} file(s), ${formatSize(r.bytes)} freed.`);
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setClearing(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>Hover preview</h3>
      <p className="hint">
        Hovering a video tile in the grid (long-press on iPad/iPhone) plays a
        short slideshow of frames sampled across the clip, reverting to the
        poster frame the moment the pointer leaves.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <div className="column-add">
        <label htmlFor={`hover-enabled-${lib.id}`}>
          <input
            id={`hover-enabled-${lib.id}`}
            type="checkbox"
            checked={enabled}
            onChange={(e) => setEnabled(e.target.checked)}
          />{" "}
          Play a hover preview
        </label>
      </div>
      <div className="column-add">
        <label htmlFor={`hover-frames-${lib.id}`}>Frames</label>
        <input
          id={`hover-frames-${lib.id}`}
          type="number"
          min={MIN_HOVER_PREVIEW_FRAMES}
          max={MAX_HOVER_PREVIEW_FRAMES}
          step={1}
          value={framesText}
          onChange={(e) => setFramesText(e.target.value)}
          style={{ width: "6em" }}
        />
        {!framesValid && (
          <span className="hint">
            {MIN_HOVER_PREVIEW_FRAMES}-{MAX_HOVER_PREVIEW_FRAMES}
          </span>
        )}
      </div>
      <div className="column-add">
        <label htmlFor={`hover-width-${lib.id}`}>Frame width</label>
        <select
          id={`hover-width-${lib.id}`}
          value={width}
          onChange={(e) => setWidth(Number(e.target.value))}
        >
          {HOVER_PREVIEW_WIDTHS.map((w) => (
            <option key={w} value={w}>
              {w}px
            </option>
          ))}
        </select>
      </div>
      <div className="column-add">
        <label htmlFor={`hover-interval-${lib.id}`}>Interval</label>
        <input
          id={`hover-interval-${lib.id}`}
          type="number"
          min={MIN_HOVER_PREVIEW_INTERVAL_MS}
          max={MAX_HOVER_PREVIEW_INTERVAL_MS}
          step={100}
          value={intervalText}
          onChange={(e) => setIntervalText(e.target.value)}
          style={{ width: "7em" }}
        />
        <span className="hint">ms</span>
        {!intervalValid && (
          <span className="hint">
            {MIN_HOVER_PREVIEW_INTERVAL_MS}-{MAX_HOVER_PREVIEW_INTERVAL_MS}
          </span>
        )}
      </div>
      <p className="hint">
        {valid
          ? `${frames} frame${frames === 1 ? "" : "s"} × ${(interval / 1000).toFixed(1)} s = ` +
            `${hoverPreviewLoopSeconds(frames, interval).toFixed(1)} s per loop`
          : "Enter a valid frame count and interval to see the loop time."}
      </p>
      <div className="column-add">
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || !dirty || !valid}
        >
          {saving ? "Saving…" : "Save"}
        </button>{" "}
        <button type="button" className="linklike" onClick={clearCache} disabled={clearing}>
          {clearing ? "Clearing…" : "Clear hover preview cache"}
        </button>
      </div>
    </div>
  );
}

// ColumnsConfig edits a library's ordered list-view column selection.
// Saving an unchanged default stores an empty selection (the server then
// falls back to the per-type default).
function ColumnsConfig({
  lib,
  onChanged,
}: {
  lib: Library;
  onChanged: () => void;
}) {
  const [selected, setSelected] = useState<string[]>(() =>
    resolveColumns(lib.type, lib.columns)
  );
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");

  const all = availableColumns(lib.type);
  const unselected = all.filter((k) => !selected.includes(k));
  const def = defaultColumns(lib.type);
  const isDefault =
    selected.length === def.length && selected.every((k, i) => k === def[i]);

  const move = (i: number, dir: -1 | 1) => {
    const j = i + dir;
    if (j < 0 || j >= selected.length) return;
    const next = [...selected];
    [next[i], next[j]] = [next[j], next[i]];
    setSelected(next);
  };

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      const patch: Partial<LibraryInput> = {
        columns: isDefault ? [] : selected,
      };
      // Removing the column the library sorts by would leave default_sort
      // pointing at a hidden column, which the server rejects. Clear it in
      // the same request so the removal succeeds and the library falls back
      // to its default order.
      const shown = resolveColumns(lib.type, isDefault ? [] : selected);
      if (lib.default_sort && !shown.includes(lib.default_sort)) {
        patch.default_sort = "";
        patch.default_sort_dir = "";
      }
      await api.updateLibrary(lib.id, patch);
      setMsg("Columns saved.");
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="columns-config">
      <h3>List columns</h3>
      <p className="hint">
        Choose which columns appear in this library's list view, and their
        order. This is shared by everyone who views the library.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}
      <ol className="column-list">
        {selected.map((k, i) => (
          <li key={k}>
            <span className="col-label">{COLUMN_DEFS[k]?.label ?? k}</span>
            <span className="col-actions">
              <button
                type="button"
                disabled={i === 0}
                onClick={() => move(i, -1)}
                aria-label="Move up"
              >
                ↑
              </button>
              <button
                type="button"
                disabled={i === selected.length - 1}
                onClick={() => move(i, 1)}
                aria-label="Move down"
              >
                ↓
              </button>
              <button
                type="button"
                onClick={() => setSelected((s) => s.filter((x) => x !== k))}
                aria-label="Remove"
              >
                ✕
              </button>
            </span>
          </li>
        ))}
      </ol>
      <div className="column-add">
        <select
          value=""
          disabled={unselected.length === 0}
          onChange={(e) => {
            if (e.target.value) setSelected((s) => [...s, e.target.value]);
          }}
        >
          <option value="">Add column…</option>
          {unselected.map((k) => (
            <option key={k} value={k}>
              {COLUMN_DEFS[k]?.label ?? k}
            </option>
          ))}
        </select>
        <button type="button" onClick={() => setSelected(def)}>
          Reset to default
        </button>
      </div>
      <div className="actions">
        <button
          className="primary"
          type="button"
          onClick={save}
          disabled={saving || selected.length === 0}
        >
          {saving ? "Saving…" : "Save columns"}
        </button>
      </div>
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

// DiagnosticsSection shows what the last scan could not do, and lets an
// admin turn recording off.
//
// This is deliberately tucked away on the library page rather than given
// space in the app shell: when scans are clean there is nothing to show,
// and the entry point is the failure count in the scan summary, which is
// where the user actually notices something is wrong.
//
// Two different permissions are at work. The list needs admin rights on
// *this* library (the server gates it on canWrite, which the API reports as
// `writable`), while changing the setting is a library-config edit and so
// global-admin only — the same rule as every other block on this page.
function DiagnosticsSection({
  lib,
  canManage,
  onChanged,
  reloadKey,
}: {
  lib: Library;
  canManage: boolean;
  onChanged: () => void;
  reloadKey: number;
}) {
  const recording = lib.diagnostics !== "off";
  const [value, setValue] = useState<string>(lib.diagnostics || "errors");
  const [saving, setSaving] = useState(false);
  const [msg, setMsg] = useState("");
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

  const save = async () => {
    setSaving(true);
    setMsg("");
    setError("");
    try {
      await api.updateLibrary(lib.id, {
        diagnostics: value === "errors" ? "" : value,
      });
      setMsg(
        value === "off"
          ? "Recording turned off. The history will be discarded on the next scan."
          : "Diagnostics saved."
      );
      onChanged();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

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
      <p className="hint">
        What the last scan could not read, and why. Recording keeps a file
        path, a tool's error message, and a timestamp — nothing about this
        library that is not already indexed. Turning it off keeps no history
        at all: the next scan discards what is already recorded.
      </p>
      {error && <div className="error">{error}</div>}
      {msg && <div className="hint">{msg}</div>}

      {canManage && (
        <div className="column-add">
          <select value={value} onChange={(e) => setValue(e.target.value)}>
            <option value="errors">Record problems</option>
            <option value="off">Off</option>
          </select>
          <button
            className="primary"
            type="button"
            onClick={save}
            disabled={saving || value === (lib.diagnostics || "errors")}
          >
            {saving ? "Saving…" : "Save"}
          </button>
        </div>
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
        removed from here. There is no restore: deleting from the trash is
        permanent.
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
                <th>Deleted</th>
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
            deleted permanently, freeing that space on each library's volume. There is no
            restore.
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

function AccountSection() {
  return (
    <div className="admin">
      <h2>Account</h2>
      <p className="hint">Change the password for your account.</p>
      <ChangePasswordForm />
      <DeviceTokensPanel />
    </div>
  );
}

// DeviceTokensPanel mints and revokes the credentials a phone uses to
// upload in the background. It is on the Account page rather than an admin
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

  const reload = () =>
    api
      .deviceTokens()
      .then((r) => setTokens(r.tokens ?? []))
      .catch((e) => setError(String(e.message ?? e)));

  useEffect(() => {
    reload();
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
    if (!confirm(`Revoke "${t.name || t.id}"? That device stops uploading immediately.`)) return;
    try {
      await api.deleteDeviceToken(t.id);
      await reload();
    } catch (e) {
      setError(String((e as Error).message ?? e));
    }
  };

  const when = (unix?: number) => (unix ? new Date(unix * 1000).toLocaleDateString() : "never");

  return (
    <>
      <h3>Devices</h3>
      <p className="hint">
        A device token lets a phone or a script upload into <em>one</em> library in the
        background, and do nothing else — it cannot browse, stream, edit or delete, so a
        lost device cannot be used to read your library or destroy anything in it. Your
        password and your browser session are unaffected by revoking one.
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
          Device name
          <input
            value={name}
            placeholder="Mike's iPhone"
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
          {busy ? "Creating…" : "Create device token"}
        </button>
      </div>
      {tokens.length === 0 ? (
        <p className="hint">No devices yet.</p>
      ) : (
        <table className="files users">
          <thead>
            <tr>
              <th>Device</th>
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
    </>
  );
}
