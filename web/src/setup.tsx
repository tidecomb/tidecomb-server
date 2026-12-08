// Settings > Setup: the optional components this server can have on disk
// but does not ship with — model files too large or too licence-encumbered
// to bake into every image and every DMG.
//
// The panel is modelled on Settings > Server's "Media tools" table, which
// answers the same question for exec'd binaries: what could be here, what
// is here, and what stops working without it. The difference is that this
// one can act — install, cancel, remove — and that acting means opening an
// outbound connection, which this server does not do unless an admin turns
// it on.
import { useCallback, useEffect, useRef, useState } from "react";
import {
  api,
  ArtworkFillField,
  ArtworkLookupPatch,
  ArtworkLookupState,
  formatSize,
  Setup,
  SetupComponent,
} from "./api";
import { FILL_LABELS, FILL_ORDER } from "./artworklookup";
import { invalidateArtworkLookupState } from "./artworklookupdialog";

// POLL_MS matches useScanStatus's cadence in settings.tsx. A download runs
// for minutes and its bar only has a few hundred pixels to move across, so
// there is nothing to gain from asking faster.
const POLL_MS = 1000;

// SWITCH is the busy-key for the allow-downloads toggle, which is the one
// control on this page that is not a component action.
const SWITCH = "\u0000switch";
// LOOKUP is the busy-key for the Online integrations section's controls.
const LOOKUP = "\u0000lookup";

// statusText is the component's state in a person's words.
//
// A size mismatch gets its own wording rather than reading as "installed":
// a file of the wrong size is present but unusable, and reporting it as a
// clean install is exactly the failure the bytes/expected_bytes pair exists
// to make visible.
function statusText(c: SetupComponent): string {
  if (c.installing) return "installing";
  if (!c.found) return "not installed";
  if (c.expected_bytes && c.bytes && c.bytes !== c.expected_bytes) {
    return "wrong size";
  }
  return "installed";
}

function statusClass(c: SetupComponent): string | undefined {
  if (c.installing) return undefined;
  if (!c.found) return undefined;
  if (c.expected_bytes && c.bytes && c.bytes !== c.expected_bytes) {
    return "lib-offline";
  }
  return undefined;
}

// Progress renders a bar for any done-of-total task — a download in flight
// here, and (TC-0132,
// stage 4) the Job Queue page's own bars, so the shape is generic rather
// than tied to SetupComponent's fields; renderLabel is how each caller
// says what "done" and "total" mean in its own units.
//
// It falls back to an indeterminate label when total is 0 — unknown, not
// zero, matching remux.Spec.Duration's convention on the server — rather
// than drawing a bar against an unknown denominator: a bar that cannot
// move is worse than a sentence saying work is happening.
//
// `pct`, when given, overrides the done/total-derived percentage entirely
// — for a caller (the Job Queue's encode row/detail page) whose server
// side already folds in progress `done`/`total` can't express on their
// own: a single-file batch's `done` only advances when the file
// *finishes*, so `floor(done/total*100)` alone is pinned at 0% for that
// file's whole encode no matter how far ffmpeg has actually gotten, while
// the job's own `percent` field (job-queue tracker item stage 5's
// `filePercent`, live in-file progress) already has the real number. A
// caller with nothing finer than done/total (SetupPage's own downloads)
// simply doesn't pass `pct`, and gets the derived value exactly as
// before — this was a real bug, caught by the maintainer pasting a raw
// `GET /api/jobs` response showing `percent: 92` next to a UI stuck at 0%.
export function Progress({
  done,
  total,
  pct: pctOverride,
  renderLabel,
}: {
  done: number;
  total: number;
  pct?: number;
  renderLabel: (done: number, total: number, pct: number) => string;
}) {
  if (!total) {
    return <div className="setup-progress-label">{renderLabel(done, total, 0)}</div>;
  }
  const pct = pctOverride ?? Math.min(100, Math.floor((done / total) * 100));
  return (
    <div className="setup-progress">
      <div className="setup-progress-track">
        <div className="setup-progress-fill" style={{ width: `${pct}%` }} />
      </div>
      <div className="setup-progress-label">{renderLabel(done, total, pct)}</div>
    </div>
  );
}

export function SetupPage() {
  const [state, setState] = useState<Setup>();
  const [error, setError] = useState("");
  // busy is the component name an action is in flight for, so only that
  // row's buttons are disabled rather than the whole table. SWITCH is the
  // one non-component actor, and cannot collide with a name: the server
  // rejects a component whose name is not in its own registry.
  const [busy, setBusy] = useState("");
  const live = useRef(true);

  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
    };
  }, []);

  const refresh = useCallback(async () => {
    try {
      const s = await api.setup();
      if (live.current) {
        setState(s);
        setError("");
      }
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    }
  }, []);

  useEffect(() => {
    refresh();
  }, [refresh]);

  // Poll only while something is actually downloading. A settings page that
  // keeps a timer running forever on a server with nothing installed is
  // asking a question whose answer cannot change.
  const installing = (state?.components ?? []).some((c) => c.installing);
  useEffect(() => {
    if (!installing) return;
    const t = window.setInterval(refresh, POLL_MS);
    return () => window.clearInterval(t);
  }, [installing, refresh]);

  // act runs one component action and adopts the document it returns, so
  // the page never needs a follow-up fetch to know what it now holds.
  const act = async (name: string, fn: () => Promise<Setup>) => {
    setBusy(name);
    setError("");
    try {
      const s = await fn();
      if (live.current) setState(s);
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setBusy("");
    }
  };

  // Optimistic, then reverted on failure — the idiom AlwaysCopySetting and
  // BackfillDateSetting already use in settings.tsx. Waiting for the round
  // trip leaves the box visibly unmoved after a click, which reads as a
  // control that did not register rather than one still working.
  const toggleDownloads = async (on: boolean) => {
    setBusy(SWITCH);
    setError("");
    setState((prev) => (prev ? { ...prev, downloads_enabled: on } : prev));
    try {
      const s = await api.updateSetup({ downloads_enabled: on });
      if (live.current) setState(s);
    } catch (e) {
      if (live.current) {
        setState((prev) => (prev ? { ...prev, downloads_enabled: !on } : prev));
        setError(String((e as Error).message ?? e));
      }
    } finally {
      if (live.current) setBusy("");
    }
  };

  // The Online integrations section's one write path: PATCH /api/setup's
  // nested artwork_lookup, optimistic like the downloads switch and
  // reverted on failure. A file page open in another tab, or this one's
  // own next visit, re-reads whether to offer "Artwork Lookup…".
  const patchLookup = async (patch: ArtworkLookupPatch) => {
    const before = state?.artwork_lookup;
    if (!before) return;
    setBusy(LOOKUP);
    setError("");
    setState((prev) =>
      prev?.artwork_lookup ? { ...prev, artwork_lookup: { ...prev.artwork_lookup, ...patch } } : prev
    );
    try {
      const s = await api.updateSetup({ artwork_lookup: patch });
      if (live.current) setState(s);
      invalidateArtworkLookupState();
    } catch (e) {
      if (live.current) {
        setState((prev) => (prev ? { ...prev, artwork_lookup: before } : prev));
        setError(String((e as Error).message ?? e));
      }
    } finally {
      if (live.current) setBusy("");
    }
  };

  if (error && !state) {
    return (
      <div className="admin">
        <h2>Setup</h2>
        <div className="error">{error}</div>
      </div>
    );
  }
  if (!state) {
    return (
      <div className="admin">
        <h2>Setup</h2>
        <div className="empty">Loading…</div>
      </div>
    );
  }

  const components = state.components;

  return (
    <div className="admin">
      <h2>Setup</h2>
      <p className="hint">
        Optional components this server can use but does not ship with —
        model files that are too large or too licence-encumbered to include
        in every download. Everything here is optional: the features that
        depend on one are simply unavailable until it is installed.
      </p>

      {error && <div className="error">{error}</div>}

      <div className="setting-block">
        <h3>Downloading</h3>
        <p className="hint">
          This server makes no outbound network connection unless you turn
          one on here. With this off, nothing on this page is fetched and
          nothing is contacted — components can still be installed by hand.
          With it on, pressing Install downloads that one component from a
          fixed address published in this server's own source and checks it
          against a checksum published there too. Nothing else is sent or
          fetched, and nothing reports back.
        </p>
        <label className="ack">
          <input
            type="checkbox"
            checked={state.downloads_enabled}
            disabled={busy === SWITCH}
            onChange={(e) => toggleDownloads(e.target.checked)}
          />{" "}
          Allow this server to download optional components
        </label>
      </div>

      {state.artwork_lookup && (
        <OnlineIntegrations
          al={state.artwork_lookup}
          busy={busy === LOOKUP}
          onPatch={patchLookup}
        />
      )}

      <div className="setting-block">
        <h3>Components</h3>
        {components.length === 0 ? (
          // Deliberately explicit. A person looking at this page should
          // never have to wonder whether it is broken or genuinely empty.
          // A build registering nothing is a working build, not a failed
          // one, so absence gets a sentence rather than a blank frame.
          <p className="hint">
            No optional components are available yet. Nothing is missing —
            this server has none to offer.
          </p>
        ) : (
          <table className="files libraries">
            <thead>
              <tr>
                <th>Component</th>
                <th>Status</th>
                <th>Enables</th>
                <th>Source</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {components.map((c) => {
                const rowBusy = busy === c.name;
                const canInstall =
                  state.downloads_enabled &&
                  c.downloadable &&
                  !c.installing &&
                  !!c.path;
                return (
                  <tr key={c.name}>
                    <td>
                      <code>{c.name}</code>
                      {c.expected_bytes ? (
                        <div className="event-kind">
                          {formatSize(c.expected_bytes)}
                        </div>
                      ) : null}
                    </td>
                    <td className={statusClass(c)}>
                      {statusText(c)}
                      {c.installing && (
                        <Progress
                          done={c.downloaded_bytes ?? 0}
                          total={c.expected_bytes ?? 0}
                          renderLabel={(done, total, pct) =>
                            total
                              ? `${pct}% — ${formatSize(done)} of ${formatSize(total)}`
                              : `${formatSize(done)} downloaded…`
                          }
                        />
                      )}
                      {c.found &&
                        !c.installing &&
                        c.expected_bytes &&
                        c.bytes &&
                        c.bytes !== c.expected_bytes && (
                          <div className="event-kind">
                            {formatSize(c.bytes)} on disk, expected{" "}
                            {formatSize(c.expected_bytes)} — reinstall to
                            repair
                          </div>
                        )}
                      {c.error && !c.installing && (
                        <div className="error">{c.error}</div>
                      )}
                    </td>
                    <td className="path-dim cell-wrap">{c.enables}</td>
                    <td className="path-dim">
                      {c.source_url && (
                        <a href={c.source_url} target="_blank" rel="noreferrer">
                          source
                        </a>
                      )}
                      {c.license && (
                        <div className="event-kind">{c.license}</div>
                      )}
                    </td>
                    <td className="setup-actions">
                      {c.installing ? (
                        <button
                          disabled={rowBusy}
                          onClick={() =>
                            act(c.name, () => api.removeComponent(c.name))
                          }
                        >
                          Cancel
                        </button>
                      ) : (
                        <>
                          <button
                            disabled={rowBusy || !canInstall}
                            title={installTitle(state, c)}
                            onClick={() =>
                              act(c.name, () => api.installComponent(c.name))
                            }
                          >
                            {c.found ? "Reinstall" : "Install"}
                          </button>
                          {c.found && (
                            <button
                              disabled={rowBusy}
                              onClick={() =>
                                act(c.name, () => api.removeComponent(c.name))
                              }
                            >
                              Remove
                            </button>
                          )}
                        </>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}

        {/* The offline path is first class, not a fallback: some
            deployments are never permitted to reach the network, and a
            file placed here by hand is indistinguishable from a
            downloaded one. The page has to be able to say where "here"
            is. */}
        {state.plugin_dir ? (
          <p className="hint">
            Components live in <code>{state.plugin_dir}</code>. A file placed
            there by hand counts as installed — that is the whole install
            path on a server that may never reach the network.
          </p>
        ) : (
          <p className="hint">
            This server has no data directory configured, so there is nowhere
            to install a component. Start it with <code>--data-dir</code> to
            enable this page.
          </p>
        )}
      </div>
    </div>
  );
}

// installTitle explains a disabled Install button. A control that is greyed
// out for an unstated reason is the thing this page most needs to avoid:
// there are three separate reasons it can be unavailable and they have
// three different fixes.
function installTitle(state: Setup, c: SetupComponent): string | undefined {
  if (c.installing) return undefined;
  if (!c.path) return "This server has no data directory configured.";
  if (!c.downloadable) {
    return "No download is published for this component — place the file in the plugin directory by hand.";
  }
  if (!state.downloads_enabled) {
    return "Downloading is turned off. Turn it on above to install from here.";
  }
  return undefined;
}

// OnlineIntegrations is Settings > Setup's second network switch: online
// artwork lookup (TC-0228). Off by default. A global admin turns it on,
// chooses which fields lookups may fill (the ceiling: a dialog offers only
// these, and a user may untick, never widen), and how long lookup results
// wait for a decision. The section says exactly which hosts are contacted
// and what is sent, as the Downloading section does for its own switch.
function OnlineIntegrations({
  al,
  busy,
  onPatch,
}: {
  al: ArtworkLookupState;
  busy: boolean;
  onPatch: (p: ArtworkLookupPatch) => void;
}) {
  const [days, setDays] = useState(String(al.keep_days));
  // Follow the server's value when it changes under the field (a save
  // here, or a revert after a failed one).
  useEffect(() => setDays(String(al.keep_days)), [al.keep_days]);
  // Tools › Album art links here as #/settings/setup?section=online-integrations
  // (shown to a global admin while lookups are off): scroll to this block
  // once it has rendered.
  const block = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (/[?&]section=online-integrations\b/.test(window.location.hash)) {
      block.current?.scrollIntoView({ block: "start" });
    }
  }, []);
  const n = Number(days);
  const daysValid = Number.isInteger(n) && n >= 1 && n <= 90;
  const saveDays = () => {
    if (daysValid && n !== al.keep_days) onPatch({ keep_days: n });
  };
  const toggleFill = (f: ArtworkFillField, on: boolean) =>
    onPatch({ fill: FILL_ORDER.filter((x) => (x === f ? on : al.fill.includes(x))) });
  const fields = FILL_ORDER.filter((f) => al.fields.includes(f));

  return (
    <div className="setting-block" id="online-integrations" ref={block}>
      <h3>Online integrations</h3>
      <p className="hint">
        Online artwork lookup finds album artwork for audio files in public
        music catalogs and writes it into the file, filling a missing album
        name, genre and year as it goes. It is off unless you turn it on
        here. While off, no request is made. While on, a lookup happens only
        when someone with write access to a library asks for one (Artwork
        Lookup… in a file's Tools menu, or on a selection of audio files), and
        nothing runs on its own.
      </p>
      <label className="ack">
        <input
          type="checkbox"
          checked={al.enabled}
          disabled={busy}
          onChange={(e) => onPatch({ enabled: e.target.checked })}
        />{" "}
        Allow online artwork lookup
      </label>

      <div className="setup-sub">
        <div className="setup-sub-label">Lookups may fill</div>
        {fields.map((f) => (
          <label key={f} className="ack">
            <input
              type="checkbox"
              checked={al.fill.includes(f)}
              disabled={busy}
              onChange={(e) => toggleFill(f, e.target.checked)}
            />{" "}
            {FILL_LABELS[f]}
          </label>
        ))}
        <p className="hint">
          The picture is always written. Album name, genre and year are filled
          only where the file has none or a placeholder, unless the person
          looking one file up ticks "replace". Catalog ids go into their own
          tags (never the comment), so the next lookup of the file is exact.
          Title, artist, album artist, track number, comment, rating and
          keywords are never written.
        </p>
      </div>

      <div className="setup-sub">
        <label className="setup-days">
          Keep artwork lookup results for{" "}
          <input
            type="number"
            min={1}
            max={90}
            value={days}
            disabled={busy}
            onChange={(e) => setDays(e.target.value)}
            onBlur={saveDays}
            onKeyDown={(e) => {
              if (e.key === "Enter") saveDays();
            }}
          />{" "}
          days
        </label>
        {!daysValid && <div className="error-text">Between 1 and 90 days.</div>}
        <p className="hint">
          How long a lookup's candidates wait for a decision on{" "}
          <a href="#/tools/artwork">Tools › Album art</a> before they expire,
          and how long a file is not looked up again by a run over many files.
        </p>
      </div>

      <div className="setup-sub">
        <div className="setup-sub-label">What is sent, and to whom</div>
        <p className="hint">
          Sent: {al.sent.map(sentLabel).join(", ")} of the files looked up,
          from this server's IP address. No file name or path, no other tags,
          no server or user name. Contacted, and nothing else:
        </p>
        <ul className="setup-hosts">
          {al.hosts.map((h) => (
            <li key={h}>
              <code>{h}</code>
            </li>
          ))}
        </ul>
        <p className="hint">
          The candidates' small covers are loaded by your browser from the
          catalogs' image hosts; the server downloads the full picture only
          for the one applied. Requests stay within each catalog's published
          rate limit, and a catalog that refuses stops the lookup cleanly.
        </p>
      </div>
    </div>
  );
}

// sentLabel names a `sent` entry in a person's words.
function sentLabel(s: string): string {
  return s === "catalog_id" ? "a release's catalog id" : s;
}
