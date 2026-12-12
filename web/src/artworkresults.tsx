// Tools › Album art (#/tools/artwork, TC-0228 stage 7, Revision §5): every
// lookup's result in one persisted list, each row expiring on its own. Find
// Duplicates' layout (the dup-group cards and the always-there
// selection-bar), not a contact sheet: one wide row per lookup (an album
// group or a single), what the files have now on the left, the candidates
// as a horizontal strip of covers on the right. A row's pick is one cover or,
// while it waits for a decision, "None of these"; the one button in the bar
// applies every picked cover as one small job in the artwork slot and skips
// the rest of the picks. Rows have no Apply or Skip of their own, and a pick
// stays until its row has no use for it (keptPicks). Custom search adds
// covers to a row from text the user types. Rows belong to files, not to a user or a run: anyone who
// can write the library sees and decides them.
//
// While lookups are off the page still shows (it is how anyone discovers
// the feature) and explains it, making no request for results. The sidebar
// count re-reads on ARTWORK_RESULTS_EVENT after each decision here; nothing
// on this page polls except a running Apply chosen, until it ends.
//
// Candidate covers are the catalogs' own thumb_urls, loaded by the browser
// (as the feature page states). The files' current covers go through
// GridThumb, the gated audio caller, so a track without art asks nothing.
import { useCallback, useEffect, useRef, useState } from "react";
import {
  api,
  ArtworkLookupState,
  ArtworkResult,
  ArtworkResultsPage,
  ArtworkRun,
  formatElapsed,
  Library,
  MediaFile,
  SessionInfo,
} from "./api";
import {
  AlbumArtRoute,
  albumArtBackLabel,
  albumArtHash,
  CHANGE_LABELS,
  expiryLabel,
  FILL_LABELS,
  FILL_ORDER,
  loadReplace,
  replaceFor,
  REPLACE_FIELDS,
  replaceKey,
  ReplaceField,
  saveReplace,
  RESULT_TABS,
  ResultState,
  rowChanges,
  rowFill,
  trackChanges,
  keptPicks,
  NO_COVER,
  rowOffersSkip,
  runOutcome,
  searchNote,
  SearchTerms,
  SOURCE_LABELS,
  splitPicks,
  submitLabel,
  tabOffersClear,
} from "./artworklookup";
import { notifyArtworkResults } from "./artworklookupdialog";
import { ArtworkSearchForm } from "./artworksearch";
import { GridThumb } from "./components";
import { paramsToHash } from "./routes";

const PAGE = 50;
const POLL_MS = 1000;

const KIND_LABELS: Record<string, string> = {
  album: "Album",
  ep: "EP",
  single: "Single",
  compilation: "Compilation",
};

export function AlbumArtPage({
  route,
  feature,
  libs,
  session,
  onNavigate,
}: {
  route: AlbumArtRoute;
  // undefined while the first read is in flight; null: no such feature.
  feature: ArtworkLookupState | null | undefined;
  libs: Library[];
  session: SessionInfo;
  onNavigate: (hash: string) => void;
}) {
  return (
    <div className="duplicates album-art">
      {route.from && <a href={route.from}>← {albumArtBackLabel(route.from)}</a>}
      <h2 className="dup-title">Album art</h2>
      <div className="dup-subtitle">
        Artwork found online for audio files, waiting for a decision or kept to look over. Each result
        expires on its own.
      </div>
      {feature === undefined ? (
        <div className="empty">Loading…</div>
      ) : feature === null ? (
        <div className="empty">This server has no online artwork lookup.</div>
      ) : !feature.enabled ? (
        <AlbumArtOff state={feature} admin={!!session.admin} />
      ) : (
        <AlbumArtResults route={route} state={feature} libs={libs} session={session} onNavigate={onNavigate} />
      )}
    </div>
  );
}

// AlbumArtOff explains the feature while it is off: what it does, what it
// sends and to whom, and who can turn it on. No request is made.
function AlbumArtOff({ state, admin }: { state: ArtworkLookupState; admin: boolean }) {
  return (
    <div className="setting-block album-art-off">
      <p>
        Online artwork lookup finds album artwork for audio files in public music catalogs and writes it into
        the files, filling a missing album name, genre and year as it goes. Select tracks (the "needs
        thumbnail" filter finds the ones without art), choose <b>Artwork Lookup…</b>, and what it finds is
        applied or waits here for you to choose.
      </p>
      <p className="hint">
        It is <b>off</b>, and off by default: while off, nothing is sent anywhere.
      </p>
      {state.sent.length > 0 && (
        <>
          <div className="setup-sub-label">What a lookup sends</div>
          <ul className="hint">
            {state.sent.map((s) => (
              <li key={s}>{s}</li>
            ))}
          </ul>
        </>
      )}
      {state.hosts.length > 0 && (
        <>
          <div className="setup-sub-label">To whom</div>
          <ul className="hint">
            {state.hosts.map((h) => (
              <li key={h}>
                <code>{h}</code>
              </li>
            ))}
          </ul>
        </>
      )}
      <p>
        {admin ? (
          <>
            Turn it on in{" "}
            <a href="#/settings/setup?section=online-integrations">Settings › Setup › Online integrations</a>.
          </>
        ) : (
          "Only the server's admin can turn this on (Settings › Setup)."
        )}
      </p>
    </div>
  );
}

// currentFile is a results file as GridThumb takes it. With no `csig`, `size`
// only versions the thumbnail URL (mediaVersion); a row's own state and applied index
// change when its picture does, so they stand in for it.
function currentFile(r: ArtworkResult): MediaFile | undefined {
  const f = r.files[0];
  if (!f) return undefined;
  return {
    id: f.id,
    type: "audio",
    has_cover: f.has_cover,
    size: r.looked_up_at * 10 + (r.applied + 1),
  } as unknown as MediaFile;
}

function AlbumArtResults({
  route,
  state,
  libs,
  session,
  onNavigate,
}: {
  route: AlbumArtRoute;
  state: ArtworkLookupState;
  libs: Library[];
  session: SessionInfo;
  onNavigate: (hash: string) => void;
}) {
  const [page, setPage] = useState<ArtworkResultsPage>();
  const [counts, setCounts] = useState<Partial<Record<ResultState, number>>>({});
  const [error, setError] = useState("");
  const [msg, setMsg] = useState("");
  // row id -> chosen candidate index, or NO_COVER
  const [chosen, setChosen] = useState<Record<number, number>>({});
  const [applying, setApplying] = useState<ArtworkRun>();
  const [busy, setBusy] = useState(false);
  // "Replace existing": the present tags Apply chosen may overwrite, per
  // user, off by default. Missing and placeholder values are always filled.
  const rKey = replaceKey(session.username);
  const [replaceTicks, setReplaceTicks] = useState<ReplaceField[]>(() => loadReplace(safeStorage(), rKey));
  const replace = replaceFor(replaceTicks, state.fill);
  const toggleReplace = (f: ReplaceField, on: boolean) =>
    setReplaceTicks((prev) => {
      const next = on ? [...prev, f] : prev.filter((x) => x !== f);
      saveReplace(safeStorage(), rKey, next);
      return next;
    });
  const polling = useRef<number>();
  const live = useRef(true);
  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
      window.clearInterval(polling.current);
    };
  }, []);

  const { state: tab, library, run, rows: only } = route;
  const offset = route.page * PAGE;
  const go = (r: Partial<AlbumArtRoute>) => onNavigate(albumArtHash({ ...route, page: 0, ...r }));

  const load = useCallback(async () => {
    try {
      const [p, ...tabs] = await Promise.all([
        api.artworkResults({ state: tab, library, run, rows: only, limit: PAGE, offset }),
        ...RESULT_TABS.map((t) => api.artworkResults({ state: t.state, library, run, rows: only, limit: 1 })),
      ]);
      if (!live.current) return;
      setPage(p);
      setChosen((prev) => keptPicks(prev, p.rows));
      setCounts(Object.fromEntries(RESULT_TABS.map((t, i) => [t.state, tabs[i].total])));
      setError("");
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    }
  }, [tab, library, run, only, offset]);

  useEffect(() => {
    load();
  }, [load]);

  // A decision changes the rows and the sidebar's count.
  const afterDecision = async () => {
    await load();
    notifyArtworkResults();
  };

  // A run already in the slot (a bulk lookup, or another Apply chosen):
  // read once so Apply chosen says why it would wait, never polled.
  const [slotBusy, setSlotBusy] = useState(false);
  useEffect(() => {
    api
      .artworkLookupStatus()
      .then((r) => live.current && setSlotBusy(r.state === "running"))
      .catch(() => {});
  }, []);

  const watch = (runId?: string, note = "") => {
    polling.current = window.setInterval(async () => {
      try {
        const j = await api.artworkLookupStatus();
        if (!live.current) return;
        if (j.state !== "running" || (runId && j.run !== runId)) {
          window.clearInterval(polling.current);
          setApplying(undefined);
          if (j.run === runId && j.result) {
            const o = runOutcome(j.result, j.error ? "failed" : "completed", j.error);
            if (o.warn) setError(o.headline);
            setMsg([o.warn ? "" : o.headline, note].filter(Boolean).join(" "));
          }
          await afterDecision();
          return;
        }
        setApplying(j);
      } catch (e) {
        window.clearInterval(polling.current);
        if (live.current) {
          setApplying(undefined);
          setError(String((e as Error).message ?? e));
        }
      }
    }, POLL_MS);
  };

  // The one button: apply the picked covers, then skip the "None of these"
  // rows. A refused apply skips nothing, so every pick is still there.
  const submit = async () => {
    const picks = splitPicks(chosen);
    setError("");
    setMsg("");
    setBusy(true);
    try {
      const j = picks.apply.length
        ? await api.artworkResultsApply({
            choices: picks.apply,
            fill: FILL_ORDER.filter((f) => state.fill.includes(f)),
            replace,
          })
        : undefined;
      let note = "";
      try {
        if (picks.skip.length) note = `Skipped ${(await api.artworkResultsSkip(picks.skip)).skipped}.`;
      } catch (e) {
        if (live.current) setError(String((e as Error).message ?? e));
      }
      if (!live.current) return;
      if (j) {
        setApplying(j);
        watch(j.run, note);
      } else {
        setMsg(note);
        await afterDecision();
      }
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setBusy(false);
    }
  };

  // A custom search changes one row, replaced in place: it stays on screen
  // even when it now belongs to another tab, and nothing else moves.
  const search = async (id: number, terms: SearchTerms) => {
    const res = await api.artworkResultsSearch(id, terms);
    if (live.current) {
      setPage((p) => p && { ...p, rows: p.rows.map((x) => (x.id === id ? res.row : x)) });
      const tabs = await Promise.all(
        RESULT_TABS.map((t) => api.artworkResults({ state: t.state, library, run, rows: only, limit: 1 }))
      );
      if (live.current) setCounts(Object.fromEntries(RESULT_TABS.map((t, i) => [t.state, tabs[i].total])));
      notifyArtworkResults();
    }
    const found = res.added ? `Added ${res.added} cover${res.added === 1 ? "" : "s"} at the end.` : "No new covers found.";
    return searchNote(res.added, found, res.errors);
  };

  const act = async (f: () => Promise<string>) => {
    setBusy(true);
    setError("");
    setMsg("");
    try {
      const m = await f();
      if (live.current) setMsg(m);
      await afterDecision();
    } catch (e) {
      if (live.current) setError(String((e as Error).message ?? e));
    } finally {
      if (live.current) setBusy(false);
    }
  };
  const clearRows = (ids: number[]) =>
    act(async () => {
      const r = await api.artworkResultsClear({ ids });
      return `Cleared ${r.removed}. Those tracks can be looked up again.`;
    });
  const clearTab = () => {
    const label = RESULT_TABS.find((t) => t.state === tab)?.label ?? tab;
    if (
      !confirm(
        `Clear every "${label}" result, in every library you can change? Their tracks can then be looked up again.`
      )
    )
      return;
    act(async () => {
      const r = await api.artworkResultsClear({ state: tab });
      return `Cleared ${r.removed}.`;
    });
  };

  const writable = libs.filter((l) => session.admin || session.roles?.[l.id] === "admin");
  const libName = (id: string) => libs.find((l) => l.id === id)?.name ?? id;
  const rows = page?.rows ?? [];
  const picks = splitPicks(chosen);
  const now = Math.floor(Date.now() / 1000);
  const total = page?.total ?? 0;
  const disabled = busy || !!applying;

  return (
    <>
      <div className="selection-bar album-art-bar">
        <div className="seg-toggle" role="group" aria-label="Results">
          {RESULT_TABS.map((t) => (
            <button
              key={t.state}
              className={t.state === tab ? "active" : ""}
              aria-pressed={t.state === tab}
              onClick={() => go({ state: t.state })}
            >
              {t.label}
              {counts[t.state] ? <span className="count path-dim"> {counts[t.state]}</span> : null}
            </button>
          ))}
        </div>
        <select
          className="sel-action"
          value={library ?? ""}
          onChange={(e) => go({ library: e.target.value || undefined })}
          aria-label="Library"
        >
          <option value="">All libraries</option>
          {writable.map((l) => (
            <option key={l.id} value={l.id}>
              {l.name}
            </option>
          ))}
        </select>
        {only && (
          <span className="chip on" title="Only the results holding the tracks you selected">
            Selected tracks{" "}
            <button className="linklike" onClick={() => go({ rows: undefined })} aria-label="Show every result">
              ✕
            </button>
          </span>
        )}
        {run && (
          <span className="chip on" title="Only the results of one run">
            One run{" "}
            <button className="linklike" onClick={() => go({ run: undefined })} aria-label="Show every run">
              ✕
            </button>
          </span>
        )}
        <span className="album-art-bar-end">
          <button onClick={submit} disabled={disabled || picks.apply.length + picks.skip.length === 0}>
            {submitLabel(picks.apply.length, picks.skip.length)}
          </button>
          {tabOffersClear(tab) && (counts[tab] ?? 0) > 0 && (
            <button onClick={clearTab} disabled={disabled}>
              Clear all…
            </button>
          )}
        </span>
      </div>

      {replaceFor(REPLACE_FIELDS, state.fill).length > 0 && (
        <div className="album-art-replace">
          <span className="path-dim">Replace existing:</span>
          {replaceFor(REPLACE_FIELDS, state.fill).map((f) => (
            <label key={f} className="ack">
              <input
                type="checkbox"
                checked={replaceTicks.includes(f)}
                onChange={(e) => toggleReplace(f, e.target.checked)}
              />{" "}
              {FILL_LABELS[f]}
            </label>
          ))}
          <span className="hint">
            {replace.length
              ? "Apply overwrites these when a track already has a value."
              : "Apply fills only missing or placeholder values; tick a field to overwrite what tracks have."}
          </span>
        </div>
      )}

      {error && <div className="bulk-note warn">{error}</div>}
      {msg && <div className="bulk-note">{msg}</div>}
      {applying && (
        <div className="bulk-note">
          Applying {applying.done ?? 0} of {applying.total ?? picks.apply.length}…
        </div>
      )}
      {slotBusy && !applying && (
        <div className="bulk-note muted">
          A lookup run is in progress: Apply chosen will be refused until it finishes (see the{" "}
          <a href="#/settings/jobs">Job Queue</a>).
        </div>
      )}

      {page && rows.length === 0 && (
        <div className="empty placeholder">
          {tab === "review" ? (
            <>
              No artwork waiting for a decision. Run Artwork Lookup… on audio files (the{" "}
              <a href={paramsToHash({ missing: "cover" })}>"needs thumbnail" filter</a> finds the ones without
              art) to fill this page.
            </>
          ) : (
            "Nothing here."
          )}
        </div>
      )}
      {!page && !error && <div className="empty">Loading…</div>}

      {rows.map((r) => (
        <ResultRow
          key={r.id}
          r={r}
          chosen={chosen[r.id]}
          fill={state.fill}
          replace={replace}
          now={now}
          libName={libName(r.library)}
          disabled={disabled}
          onChoose={(i) =>
            setChosen((prev) => {
              const next = { ...prev };
              // A second click keeps the choice (Deselect undoes it). The
              // cover already applied is no change to make.
              if (i === r.applied && r.state === "applied") delete next[r.id];
              else next[r.id] = i;
              return next;
            })
          }
          onDeselect={() =>
            setChosen((prev) => {
              const next = { ...prev };
              delete next[r.id];
              return next;
            })
          }
          onSearch={(terms) => search(r.id, terms)}
          onClear={() => clearRows([r.id])}
        />
      ))}

      {total > PAGE && (
        <div className="album-art-pager">
          <button disabled={route.page === 0} onClick={() => go({ page: route.page - 1 })}>
            ← Previous
          </button>
          <span className="path-dim">
            {offset + 1}–{Math.min(offset + PAGE, total)} of {total}
          </span>
          <button disabled={offset + PAGE >= total} onClick={() => go({ page: route.page + 1 })}>
            Next →
          </button>
        </div>
      )}
    </>
  );
}

function ResultRow({
  r,
  chosen,
  fill,
  replace,
  now,
  libName,
  disabled,
  onChoose,
  onDeselect,
  onSearch,
  onClear,
}: {
  r: ArtworkResult;
  chosen?: number;
  fill: ArtworkLookupState["fill"];
  replace: ReplaceField[];
  now: number;
  libName: string;
  disabled: boolean;
  onChoose: (i: number) => void;
  onDeselect: () => void;
  onSearch: (terms: SearchTerms) => Promise<string>;
  onClear: () => void;
}) {
  // The candidate the left side previews: the user's choice, else the
  // applied one, else the best.
  const shown = chosen ?? (r.applied >= 0 ? r.applied : 0);
  const cand = chosen === NO_COVER ? undefined : r.candidates[shown];
  const [searching, setSearching] = useState(false);
  const writes = rowFill(fill, r.fill, replace);
  const changes = cand ? rowChanges(r.files, cand, writes, replace) : [];
  const [open, setOpen] = useState(false);
  const head = r.single ? `${r.artist} — ${r.title ?? ""}` : `${r.artist} — ${r.album ?? ""}`;
  const thumb = currentFile(r);
  return (
    <div className={"dup-group art-row" + (chosen !== undefined ? " chosen" : "")}>
      <div className="dup-group-head art-row-head">
        <span className="art-row-title" title={head}>
          {head}
        </span>
        <span className="dup-lib">{libName}</span>
        <button
          className="linklike"
          onClick={() => setOpen(!open)}
          aria-expanded={open}
          title="What each track would get"
        >
          {r.single ? "single" : `${r.files.length} track${r.files.length === 1 ? "" : "s"}`} {open ? "▾" : "▸"}
        </button>
        <span title={new Date(r.looked_up_at * 1000).toLocaleString()}>
          looked up {formatElapsed(r.looked_up_at)}
        </span>
        <span title={new Date(r.expires_at * 1000).toLocaleString()}>{expiryLabel(r.expires_at, now)}</span>
        <span className="art-row-actions">
          {chosen !== undefined && (
            <button className="linklike" onClick={onDeselect} disabled={disabled}>
              Deselect
            </button>
          )}
          <button
            className="linklike"
            onClick={() => setSearching(!searching)}
            aria-expanded={searching}
            title="Search a catalog with your own artist and album or song"
          >
            Custom search {searching ? "▾" : "▸"}
          </button>
          <button
            className="linklike"
            onClick={onClear}
            disabled={disabled}
            title="Forget this result; its tracks can be looked up again"
          >
            Clear
          </button>
        </span>
      </div>
      <div className="art-row-body">
        <div className="art-current">
          <a className="dup-thumb art-thumb" href={thumb ? `#/file/${thumb.id}` : undefined} title="Open file">
            {thumb ? <GridThumb file={thumb} width={160} /> : <span className="noimg">gone</span>}
          </a>
          <div className="art-current-main">
            {r.files.length === 1 ? (
              <a className="dup-file-path" href={`#/file/${r.files[0].id}`}>
                {r.files[0].artist} — {r.files[0].title}
              </a>
            ) : (
              <div className="path-dim">
                {r.files.filter((f) => f.has_cover).length} of {r.files.length} have artwork now
              </div>
            )}
            {chosen === NO_COVER && <div className="hint">Will be skipped; nothing is changed.</div>}
            {changes.length > 0 ? (
              <ul className="artwork-changes">
                {changes.map((c) => (
                  <li key={c.field} className={c.written ? "" : "unwritten"}>
                    {CHANGE_LABELS[c.field]}: {c.current || "—"} → {c.value}
                    {!c.written && <span className="muted"> (kept)</span>}
                    {c.written && c.current && replace.includes(c.field) && (
                      <span className="muted"> (replaces)</span>
                    )}
                  </li>
                ))}
              </ul>
            ) : (
              cand && <div className="path-dim">album: {r.files[0]?.album || "—"}</div>
            )}
            {r.state === "applied" && chosen !== undefined && (
              <div className="hint">
                Applying another replaces the picture
                {replace.length ? "" : "; values the tracks have are kept unless you tick Replace existing"}.
              </div>
            )}
          </div>
        </div>
        <div className="art-strip" role="list">
          {r.candidates.length === 0 ? (
            <div className="path-dim art-nothing">
              {r.error
                ? `${r.error}. Run Artwork Lookup on it again in a little while, or try Custom search.`
                : "Nothing found. Try Custom search."}
            </div>
          ) : (
            r.candidates.map((c, i) => {
              // The auto-chosen (or since chosen) candidate: the one written.
              // A review row has none, which is why it waits here.
              const applied = r.state === "applied" && r.applied === i;
              return (
                  <button
                    key={i}
                    role="listitem"
                    className={
                      "art-cand" + (chosen === i ? " chosen" : "") + (applied ? " applied" : "")
                    }
                    onClick={() => onChoose(i)}
                    disabled={disabled}
                    title={`${c.album} — ${c.artist}${c.title ? ` — ${c.title}` : ""}`}
                    aria-pressed={chosen === i}
                  >
                    <span className="art-cand-cover">
                      {c.thumb_url ? (
                        <img src={c.thumb_url} alt="" loading="lazy" referrerPolicy="no-referrer" />
                      ) : (
                        <span className="noimg">no preview</span>
                      )}
                    </span>
                    <span className="art-cand-caption">
                      {[KIND_LABELS[c.kind] ?? c.kind, c.year].filter(Boolean).join(" · ")}
                    </span>
                    <span className="art-cand-caption">{SOURCE_LABELS[c.source] ?? c.source}</span>
                    <span className="art-cand-caption">
                      {c.score.toFixed(2)}
                      {applied ? " ✓ applied" : ""}
                    </span>
                  </button>
              );
            })
          )}
          {rowOffersSkip(r.state) && r.candidates.length > 0 && (
            <button
              role="listitem"
              className={"art-cand art-none" + (chosen === NO_COVER ? " chosen" : "")}
              onClick={() => onChoose(NO_COVER)}
              disabled={disabled}
              title="Skip this one: it moves to the Skipped tab"
              aria-pressed={chosen === NO_COVER}
            >
              <span className="art-cand-cover">None of these</span>
              <span className="art-cand-caption">skip</span>
            </button>
          )}
        </div>
      </div>
      {searching && (
        <ArtworkSearchForm
          single={r.single}
          artist={r.artist || r.files[0]?.artist || ""}
          album={r.album || r.files[0]?.album || ""}
          title={r.title || r.files[0]?.title || ""}
          disabled={disabled}
          onSearch={onSearch}
        />
      )}
      {open && (
        <div className="art-tracks">
          {cand && (
            <div className="path-dim">
              {chosen !== undefined
                ? "With the selected cover:"
                : r.applied >= 0
                  ? "With the applied cover, if applied again:"
                  : "With the first cover (select another to compare):"}
            </div>
          )}
          <ul>
            {r.files.map((f) => (
              <li key={f.id}>
                <a href={`#/file/${f.id}`}>
                  {f.track ? `${f.track}. ` : ""}
                  {f.title || "(no title)"}
                </a>
                {cand && (
                  <ul className="artwork-changes">
                    {trackChanges(f, cand, writes, replace).map((c) => (
                      <li key={c.label} className={c.written ? "" : "unwritten"}>
                        {c.label}: {c.text}
                      </li>
                    ))}
                  </ul>
                )}
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

function safeStorage(): Storage | undefined {
  try {
    return window.localStorage;
  } catch {
    return undefined;
  }
}
