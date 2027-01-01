// API client. Auth uses the HttpOnly cookie set by /api/login, so
// <video>/<img> elements authenticate the same way as fetch calls.

export interface Library {
  id: string;
  name: string;
  path: string;
  type: string;
  structure: string;
  upload_placement?: string;
  inbox_path?: string;
  // columns is the ordered list-view column selection; empty/undefined
  // falls back to the per-type default (see defaultColumns in components).
  columns?: string[];
  // default_view is the layout the library opens in ("list" | "grid");
  // empty/undefined falls back to defaultViewForType. A viewer's manual
  // toggle is remembered client-side and overrides this.
  default_view?: string;
  // default_sort is the list-view column the library opens sorted by when
  // the viewer has not clicked a column header; empty/undefined = the type's
  // default (see effective_sort). Must be a sortable column for the library's
  // type; it need not be displayed. default_sort_dir is "asc" | "desc"
  // (empty = asc), ignored when default_sort is empty.
  default_sort?: string;
  default_sort_dir?: string;
  // effective_sort and effective_sort_dir are what the library opens in when
  // the viewer has not chosen: default_sort if set, else the type's default
  // (date for video, photo and mixed, mtime for audio, newest first). Computed
  // by the server and read-only; absent from a server without the
  // library.effective_sort capability. Use librarySort, not these directly.
  effective_sort?: string;
  effective_sort_dir?: string;
  // Cached trash stats, measured by a scan and by every delete or trash
  // change the server makes (the trash is deliberately never indexed, so
  // this is never a live figure). Same fields Settings >
  // Server's StorageStatus already reports per library.
  trash_bytes: number;
  trash_files: number;
  trash_measured?: number;
  // convert_quality is the audio re-encode preset used by container
  // conversion ("low" | "medium" | "high"; empty = medium). It only ever
  // applies to an audio stream MP4 cannot carry — video is never
  // re-encoded. Video libraries only.
  convert_quality?: string;
  // diagnostics controls whether scans keep a record of per-file problems
  // ("errors" | "off"; empty = errors). "off" keeps no history at all — a
  // scan of a library with it off also discards what earlier scans left.
  diagnostics?: string;
  // "off" keeps no daily activity totals for this library. Empty = keep them;
  // they are what the dashboard graphs and they stay on this server.
  usage_stats?: string;
  // "off" hides this library's directory tree from the sidebar entirely.
  // Empty = browsable (the default). Display only — move, upload placement
  // and organize still resolve real directories either way. Useful once a
  // library has hundreds or thousands of folders at its root.
  folder_browsing?: string;
  // backfill_date overrides the server-wide backfill_date_from_mtime
  // setting for this library ("always" | "never"; empty = follow the
  // global setting). Resolved per file kind, not by this library's type —
  // an audio-kind file stays unbackfilled even when this is empty and the
  // global setting is on, unless this is explicitly "always". See
  // internal/dateset.ShouldBackfill.
  backfill_date?: string;
  // scan_schedule is how often the server scans this library on its own
  // ("off" | "daily" | "weekly"; empty = weekly). A scheduled scan is
  // always the cheap tier — verify/all stay deliberate actions.
  scan_schedule?: string;
  // log_schedule is how often scan diagnostics are trimmed to the two
  // caps below ("off" | "daily" | "weekly" | "monthly"; empty = weekly).
  log_schedule?: string;
  // log_max_age is how many days of diagnostics to keep (0 = the default,
  // 90). log_max_entries caps the row count (0 = the default, 1000).
  log_max_age?: number;
  log_max_entries?: number;
  // thumb_time is how many seconds into a video its thumbnail is grabbed
  // from, skipping past fade-ins/title cards (0 = the default, 5).
  thumb_time?: number;
  // embed_default_thumbnail opts this library into writing a default
  // thumbnail into a video that has no embedded cover at all, during its
  // next scan. Off by default.
  embed_default_thumbnail?: boolean;
  // hover_preview turns the grid hover-preview slideshow (mouse hover on
  // web, long-press on iPad/iPhone) on or off. Defaults true, unlike every
  // other boolean here — a video/mixed library gets it without discovering
  // a settings page. Always off-in-effect for photo/audio regardless of
  // this value; the server resolves that, this is the raw stored flag.
  hover_preview?: boolean;
  // hover_preview_frames is how many frames a hover-preview set holds (0 =
  // the default, 5; otherwise 2-10).
  hover_preview_frames?: number;
  // hover_preview_width is the pixel width hover-preview frames render at
  // (0 = the default, 320; otherwise 160/320/480/640). One width per
  // library, not per grid size, so a video has exactly one frame set.
  hover_preview_width?: number;
  // hover_preview_interval_ms is how long each hover-preview frame shows
  // before advancing (0 = the default, 600; otherwise 200-5000).
  hover_preview_interval_ms?: number;
  // chapter_thumbnails shows a picture beside each row of the Chapters tab.
  // Unlike hover_preview it arrives resolved: false for a library that
  // cannot hold video, whatever is stored. So never send it back for such a
  // type, or that false replaces the stored choice. Absent (an older server)
  // means on.
  chapter_thumbnails?: boolean;
  // chapter_thumbnail_offset is how many whole seconds into the chapter the
  // picture is taken, 0-60. 0 is a real value; absent means 2. Read it
  // through chapterThumbOffset (chapterthumbs.ts).
  chapter_thumbnail_offset?: number;
  mounted: boolean;
  writable: boolean;
  file_count: number;
  total_size: number;
  last_scan?: number;
  // next_scan is when the scheduler will next scan this library. Absent
  // when scheduled scanning is off, or when the library has never been
  // scanned (in which case it runs at the next opportunity).
  next_scan?: number;
}

// ScanMode is the scan tier. "pending" compares each file's size and
// modification time against the stat its metadata was read from; "verify"
// additionally re-reads part of every file, which catches edits that
// preserved both and is the only pass that can find media truncated before
// the file was ever indexed; "all" re-extracts everything unconditionally.
export type ScanMode = "pending" | "verify" | "all";

// SCAN_ALL_JOB_ID is the scan-all's Job Queue id; cancelling it stops the
// run after the library in progress.
export const SCAN_ALL_JOB_ID = "scanall:global";

// ScanStatus is one library's current or most recent background scan.
// Scans are detached from the request that starts them, so the UI polls
// this rather than awaiting the POST.
export interface ScanStatus {
  library: string;
  mode: ScanMode;
  state: "running" | "idle";
  // phase names the current pass ("queued" | "walking" | "verify" |
  // "metadata"); done/total are only meaningful for the last two. "queued"
  // means accepted but waiting: the server runs one library scan at a time
  // (TC-0184), and a queued scan already counts as running.
  phase?: string;
  done: number;
  total: number;
  started_at: number;
  finished_at?: number;
  result?: ScanResult; // present once a scan has completed successfully
  error?: string; // present if it failed
}

// ScanAllOutcome is what a scan-all did with one library: scanned it,
// failed, or skipped it (offline, busy, removed, or stopped before its
// turn) with the reason.
export interface ScanAllOutcome {
  library: string;
  state: "completed" | "failed" | "skipped";
  reason?: string;
  error?: string;
  result?: ScanResult;
}

// ScanAllStatus is the current or most recent scan-all: several libraries
// scanned one after another as one server-side job (scanalljob.go).
// outcomes grows as it advances; scan is the current library's own live
// status while one is being scanned.
export interface ScanAllStatus {
  state: "running" | "idle";
  mode?: ScanMode;
  libraries?: string[];
  current?: string;
  // "waiting" while another scan finishes first, else "scanning_library"
  // (deliberately not "scanning", which the Job Queue reads as a similar
  // run's indeterminate progress).
  phase?: "waiting" | "scanning_library";
  outcomes: ScanAllOutcome[];
  started_at?: number;
  finished_at?: number;
  cancelled?: boolean;
  error?: string;
  scan?: ScanStatus;
}

// ScanResult summarizes a dashboard-triggered library scan.
export interface ScanResult {
  found: number;
  added: number;
  updated: number;
  moved: number;
  unchanged: number;
  purged: number;
  total_size: number;
  meta_pending: number;
  meta_updated: number;
  meta_failed: number;
  // Files found truncated. Separate from meta_failed because such a file
  // extracts successfully — it is indexed, searchable and half-playable,
  // which is exactly why nothing else reports it.
  meta_incomplete: number;
}

// LibraryInput is the editable subset of a library (no live stats),
// used for create/edit.
export interface LibraryInput {
  id: string;
  name: string;
  path: string;
  type: string;
  structure: string;
  upload_placement?: string;
  inbox_path?: string;
  columns?: string[];
  default_view?: string;
  default_sort?: string;
  default_sort_dir?: string;
  convert_quality?: string;
  diagnostics?: string;
  usage_stats?: string;
  folder_browsing?: string;
  backfill_date?: string;
  scan_schedule?: string;
  log_schedule?: string;
  log_max_age?: number;
  log_max_entries?: number;
  thumb_time?: number;
  embed_default_thumbnail?: boolean;
  hover_preview?: boolean;
  hover_preview_frames?: number;
  hover_preview_width?: number;
  hover_preview_interval_ms?: number;
  chapter_thumbnails?: boolean;
  chapter_thumbnail_offset?: number;
}

// LibraryEvent is one recorded scan problem: usually a file whose metadata
// could not be read, with the tool's own explanation in `detail`.
export interface LibraryEvent {
  id: number;
  ts: number; // unix seconds
  level: "info" | "warn" | "error";
  // The event vocabulary is a server contract (internal/telemetry). Typed as
  // a union of what this build knows plus string, so a server that has grown a
  // new name stays renderable instead of failing to typecheck the day it lands.
  event:
    | "extract_failed"
    | "media_incomplete"
    | "edit_list_replays"
    | "trailing_data"
    | "scan_done"
    | "scan_error"
    | "write_failed"
    | "write_torn"
    | "convert_failed"
    | "delete_failed"
    | "move_failed"
    | "job_failed"
    | "repair_failed"
    | (string & {});
  file_id?: string;
  path?: string;
  detail?: string;
}

// DamagedFinding is one finding on a damaged file: one of the events Repair
// file fixes, with the server's own sentence on what is wrong.
export interface DamagedFinding {
  event: "media_incomplete" | "trailing_data" | "edit_list_replays" | (string & {});
  level: "warn" | "error";
  ts: number; // unix seconds, when the finding was recorded
  detail?: string;
}

// DamagedFile is one damaged file in the cross-library overview.
export interface DamagedFile {
  library: string;
  library_name: string;
  offline: boolean;
  file_id: string;
  path: string;
  findings: DamagedFinding[]; // one per kind, the newest of each
}

// DamagedFiles is GET /api/libraries/damaged (TC-0231): every library the
// caller administers, merged. files is the full count; items is capped
// (truncated), errors first.
export interface DamagedFiles {
  files: number;
  truncated: boolean;
  items: DamagedFile[];
  // Administered libraries with diagnostics off, which record nothing and
  // so cannot be called clean.
  not_recorded: { library: string; library_name: string }[];
}

// LibraryEvents is a page of diagnostics. counts covers the whole history
// (keyed by level), not just this page.
export interface LibraryEvents {
  events: LibraryEvent[];
  counts: Record<string, number>;
  has_more: boolean;
}

// DailyRow is one library's totals for one local calendar day, from the
// daily rollup.
//
// The two kinds of field are Prometheus' own terms and the distinction is
// load-bearing, not pedantry. The counters hold that day's *increase* — they
// start again at zero each morning, so summing a range is the meaningful
// aggregate. The gauges hold that day's *last sample* — a state, so an
// average or a max means something and a sum does not.
//
// A day the server never ran has no row at all: the rollup writes nothing
// when there is nothing to write. That absence means "none happened" for a
// counter and "never sampled" for a gauge, which is why the two are filled
// differently before anything is plotted (see fill() in activity.tsx).
export interface DailyRow {
  library: string;
  day: string; // "YYYY-MM-DD", local calendar date
  // Counters: the day's increase.
  bytes_sent: number;
  // Bytes accepted FROM clients, kept apart from bytes_sent rather than
  // netted against it: a server whose job is to receive a camera roll and
  // one nobody streams from look identical if you only plot what was served.
  bytes_recv: number;
  uploads: number;
  writes: number;
  events: number;
  // Gauges: the day's last sample.
  files: number;
  bytes: number;
  trash_bytes: number;
}

// LibraryActivity is a library's daily totals over the requested window.
//
// `recording` is false when the library's usage_stats setting is off, so an
// empty graph can say "switched off" rather than "nothing happened" — very
// different answers.
export interface LibraryActivity {
  recording: boolean;
  days: DailyRow[];
}

// TrashEntry is one file in a library's trash. `path` is relative to the
// trash root, which is also where in the library it was deleted from —
// modulo the numeric suffix a name collision adds.
export interface TrashEntry {
  path: string;
  size: number;
  mtime: number; // unix seconds
}

// TrashListing is a page of trash entries plus totals over the whole of it,
// so the space in use can be reported without fetching every entry.
export interface TrashListing {
  entries: TrashEntry[];
  count: number;
  bytes: number;
  truncated: boolean;
}

// TrashDeleteResult is the per-path tally from destroying trash entries.
export interface TrashDeleteResult {
  requested: number;
  deleted: number;
  bytes: number; // freed
  failed: BatchItem[];
}

// TrashRestoreResult is the per-path tally from putting trash entries back.
// restored_path differs from path when the name was taken.
export interface TrashRestoreResult {
  requested: number;
  restored: { path: string; restored_path: string; warning?: string }[];
  failed: BatchItem[];
}

// TrashEmptyResult reports what emptying the trash destroyed.
export interface TrashEmptyResult {
  ok: boolean;
  deleted: number;
  bytes: number;
}

// HoverCacheClearResult reports what a "Clear hover preview cache" action
// removed — the same shape as TrashEmptyResult, but nothing here is
// permanent: a cleared frame simply re-renders the next time someone
// hovers that video.
export interface HoverCacheClearResult {
  ok: boolean;
  deleted: number;
  bytes: number;
}

// TreeNode is one child directory, loaded lazily per level.
export interface TreeNode {
  name: string;
  path: string;
  files: number;
  has_children: boolean;
}

// Chapter is one chapter mark on a video (start/end in seconds).
export interface Chapter {
  start: number;
  end?: number;
  title?: string;
}

// ThumbnailCrop is a crop rectangle as fractions (0..1) of the source
// frame's own width/height, X,Y the top-left corner — the wire shape
// internal/server/thumbnailpick.go's cropInput expects. Never client
// pixels: the <video> may be playing an HLS transcode at a different
// resolution than the file the server crops.
export interface ThumbnailCrop {
  x: number;
  y: number;
  w: number;
  h: number;
}

// KeyframeStatus is GET /api/files/{id}/keyframes' outcome, folded into one
// discriminated union so a caller never has to special-case the 202/404/503
// shapes by hand. "pending" and "unavailable" both mean "no lane yet" —
// [[no-loading-indicators-wait-instead]]: the client shows an empty
// keyframe lane rather than a spinner either way, and "unavailable" is
// also the graceful-degradation path if a probe never completes at all
// (video cutter item finding 3). "unavailable" folds together 404 (no
// video stream, or the file isn't reachable) and 503 (render budget full,
// or ffmpeg missing) — none of those distinctions change what the cutter
// does about it.
export type KeyframeStatus =
  | { state: "ready"; times: number[] }
  | { state: "pending" }
  | { state: "unavailable" };

// WaveformStatus is GET /api/files/{id}/waveform's outcome, the waveform's
// own counterpart to KeyframeStatus above — same reasoning, same three
// states. "unavailable" folds together 404 (no audio stream) and 503
// (render budget full, or ffmpeg missing); nothing that draws a waveform
// needs to tell those apart, any more than the cutter's keyframe lane
// does. peaks is a max-abs amplitude envelope, one entry per bucket
// (0..255) — see internal/waveform.Peaks' own doc comment for why its
// length may be less than what was requested.
export type WaveformStatus =
  | { state: "ready"; peaks: Uint8Array }
  | { state: "pending" }
  | { state: "unavailable" };

// base64ToBytes decodes the waveform endpoint's base64 peaks field.
// encoding/json marshals a Go []byte as base64 automatically (see
// waveform.go's own comment on why that's the wire shape), so this is
// its one required counterpart on the client.
function base64ToBytes(b64: string): Uint8Array {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// SubtitleTrack is one subtitle track on a video or audio file. index is
// its position among the file's subtitle streams — what api.subtitlesURL's
// track param expects — not any kind of stable id. ours marks a track this
// server's own transcription wrote, as opposed to one a user supplied.
// bitmap marks a picture-based track (PGS, VobSub, …) the player can never
// render and the subtitles endpoint 415s — the server's own classification
// (mediainfo.IsBitmapSubtitleCodec), never re-derived here from codec.
export interface SubtitleTrack {
  index: number;
  language?: string;
  ours?: boolean;
  codec?: string;
  bitmap?: boolean;
}

// MediaKind is a single file's own media kind. It is authoritative per
// item and is NOT the library type: a "mixed" library holds files of
// several kinds, so anything rendering or gating one file must key off
// this rather than the library it lives in.
export type MediaKind = "video" | "photo" | "audio";

export interface MediaFile {
  // The server's content signature. Absent until the file's metadata has
  // been extracted. See mediaVersion.
  csig?: string;
  id: string;
  library: string;
  path: string;
  type: MediaKind;
  size: number;
  // mtime is the file's modification time in unix seconds (the filesystem
  // stat, not any metadata date). Always present.
  mtime: number;
  title?: string;
  artist?: string;
  album?: string;
  album_artist?: string;
  genre?: string;
  comment?: string;
  date?: string;
  catalog_number?: string;
  rating?: number;
  // keywords are user-defined tags, normalized lowercase by the server.
  keywords?: string[];
  duration?: number;
  width?: number;
  height?: number;
  video_codec?: string;
  audio_codec?: string;
  bitrate?: number;
  camera?: string;
  gps_lat?: number;
  gps_lon?: number;
  // place is a resolved location read from the file's XMP/IPTC tags (only
  // present when the file already carried it — never looked up).
  place?: {
    city?: string;
    state?: string;
    country?: string;
    country_code?: string;
    sublocation?: string;
  };
  sample_rate?: number;
  channels?: number;
  track?: number;
  chapters?: Chapter[];
  subtitles?: SubtitleTrack[];
  // has_cover is set (only ever true) on an audio file with embedded
  // artwork, the only cover art an audio file has. Absent means none, so
  // a client need not ask /thumb for it and get a 404.
  has_cover?: boolean;
  // loudness is an audio file's measured loudness, absent until a job after a
  // scan has measured it. The numbers are there only when status is "measured".
  loudness?: { status: string; integrated_lufs?: number; true_peak_dbtp?: number };
  // cover_stream is set on a video file with an embedded cover picture
  // (the stream index the server renders its poster from).
  cover_stream?: number;
}

// noVideoStream: a video-kind file the scan found no video stream in (an
// audio-only .mkv, say). Only once scanned (duration known): a file still
// pending has no codec recorded yet either. The server answers 404 for its
// hover frames, and for its poster unless it has a cover picture
// (hasNoPicture), so the dashboard does not ask.
export function noVideoStream(f: MediaFile): boolean {
  return f.type === "video" && f.duration !== undefined && !f.video_codec;
}

export function hasNoPicture(f: MediaFile): boolean {
  if (f.type === "audio") return !f.has_cover;
  return noVideoStream(f) && f.cover_stream === undefined;
}

export interface SearchParams {
  q?: string;
  // Scope. `library` names exactly one; `libraries` is a comma-separated
  // set, which only a saved search can express (the sidebar can select one
  // library or none). They are mutually exclusive — the server rejects
  // both rather than answering their intersection. Neither set means every
  // library the caller can read.
  library?: string;
  libraries?: string;
  path_prefix?: string;
  path?: string;
  genre?: string;
  album?: string;
  album_artist?: string;
  artist?: string;
  comment?: string;
  // keyword filters on exact keyword(s), comma-separated; all must be
  // present (case-insensitive). Distinct from q, which is stemmed full-text.
  keyword?: string;
  // codec filters on a file's primary codec as ffprobe names it (a video's
  // video codec, an audio file's audio codec), comma-separated; any may
  // match, and a "-" prefix excludes ("-hevc"). The server accepts h265/x265 for hevc and x264/avc for h264.
  codec?: string;
  min_rating?: string;
  // date_from/date_to bound the capture date, inclusive. "YYYY-MM-DD"
  // (the server also accepts "YYYY" and "YYYY-MM"). Files with no
  // capture date match no range.
  date_from?: string;
  date_to?: string;
  // min_duration/max_duration bound playback length in SECONDS (video/audio
  // only; photos carry no duration and are excluded). The UI exposes one
  // operator at a time, so only one is ever set: "<" -> max_duration,
  // ">" -> min_duration.
  min_duration?: string;
  max_duration?: string;
  missing?: string;
  // sort is a server sort key (see SORTABLE); order is "desc" to reverse.
  // Omitted = the server default, library then path.
  sort?: string;
  order?: string;
  // seed makes sort=random reproducible: the same seed yields the same
  // order, so paging continues a shuffle instead of re-rolling it. The
  // server picks one (and echoes it) when a random sort omits it.
  seed?: string;
  // with_kinds="1" asks for the per-kind count map. Off by default: the
  // counts replace the plain total query rather than adding one, but the
  // grouping is not free, so only a caller that needs them pays.
  with_kinds?: string;
  // kind restricts results to media kinds ("photo", "video,photo", …).
  kind?: string;
  // bbox is "minLon,minLat,maxLon,maxLat" (map-search region filter).
  bbox?: string;
  // has_gps restricts to files carrying coordinates when "true".
  has_gps?: string;
  // has_chapters/has_subtitles restrict to files carrying at least one
  // chapter mark / subtitle track when "true" — presence only, never a
  // search over what a chapter or subtitle actually says.
  has_chapters?: string;
  has_subtitles?: string;
  limit?: string;
  offset?: string;
}

// POINTS_OMIT lists the SearchParams keys the map's points request must
// not carry. Paging/sort/with_kinds do not apply (the response is an
// unordered, unpaginated point set) and library travels in the path.
// `libraries` is deliberately NOT omitted: at the cross-library scope it
// is the scope, and the dots must answer for the same set the list does.
// has_gps is implied — the endpoint only ever returns geotagged files.
//
// bbox is the interesting one: it is dropped so the dots keep showing
// the whole filtered set even once an area is selected. Scoping them to
// the box already drawn would leave nothing visible outside it, so there
// would be no way to see where else to look, or to pick a new area.
const POINTS_OMIT = new Set<keyof SearchParams>([
  "library",
  "bbox",
  "has_gps",
  "limit",
  "offset",
  "sort",
  "order",
  "seed",
  "with_kinds",
]);

// pointsParams reduces a search to the filters the map's dots should
// honor, so the map plots the current result set rather than the whole
// library. An empty result means nothing is filtering: the dots are the
// library's full geotagged set.
export function pointsParams(p: SearchParams): SearchParams {
  const out: SearchParams = {};
  for (const [k, v] of Object.entries(p)) {
    if (v && !POINTS_OMIT.has(k as keyof SearchParams)) {
      out[k as keyof SearchParams] = v;
    }
  }
  return out;
}

// MapPoint is one entry in the map-search dot set: a place, and how many
// files are there.
//
// An entry is not always one file. Above the server's cap it groups
// coordinates onto a grid, so an entry stands for everything in its cell —
// which is what keeps the response proportional to grid resolution rather than
// to library size. `count` is absent for an exact point (meaning one), and
// `id` is present only when the entry really is a single file.
export interface MapPoint {
  id?: string;
  lon: number;
  lat: number;
  count?: number;
}

// PointsResponse is the map's dot set plus what it stands for.
//
// `total` is the number of FILES and `points.length` is the number of ENTRIES.
// They are equal only while the server is returning exact points; reading the
// array's length as a file count under-reports by the grouping factor the
// moment `grid` is set, silently. Always label from `total`.
export interface PointsResponse {
  points: MapPoint[];
  total: number;
  // Cell size in degrees actually used; absent when the points are exact.
  grid?: number;
}

// SearchResponse is the paginated payload from /api/search.
export interface SearchResponse {
  total: number;
  offset: number;
  limit: number;
  results: MediaFile[];
  // Counts by media kind over the whole match (not the page), present
  // only when with_kinds was asked for. Kinds with no files are absent,
  // so presence is the question a caller can answer with it.
  kinds?: Record<string, number>;
  // The seed this ordering used — echoed for sort=random, absent
  // otherwise, so a client can pin the order it was just served.
  seed?: number;
}

// DuplicateGroup is a set of files sharing one content signature (exact
// duplicates). Members are flat MediaFile records so they render exactly
// like search rows.
export interface DuplicateGroup {
  csig: string;
  files: MediaFile[];
}

// DuplicatesResponse is the payload of GET /api/tools/duplicates.
export interface DuplicatesResponse {
  kind: MediaKind;
  groups: DuplicateGroup[];
  group_count: number;
  file_count: number;
}

// SimilarMember is one member of a similar-media group: the file as the
// index holds it now, plus the run's perceptual difference. score is set
// for photos only (0-40, 0 = the same image); video and audio runs carry
// none, and it is absent rather than 0 — never read a missing score as
// "identical".
export type SimilarMember = MediaFile & { score?: number };

export interface SimilarGroup {
  members: SimilarMember[];
}

// SimilarParams are the tolerances a run used; absent means the default.
export interface SimilarParams {
  max_difference?: number;
  tolerance?: number;
}

// SimilarResponse is the payload of GET /api/tools/similar: the last saved
// report for one kind, resolved against the index now and filtered to what
// the caller can read. With no report yet, groups is empty and created_at
// is absent (a 200, not a 404).
export interface SimilarResponse {
  kind: MediaKind;
  created_at?: string;
  created_by?: string;
  params?: SimilarParams;
  // How long the run's similarity helper took; absent on older reports.
  scan_seconds?: number;
  groups: SimilarGroup[];
  group_count: number;
  file_count: number;
  // Members this caller could read that no longer resolve (deleted, or
  // moved to another library) since the run.
  gone: number;
  // Members in libraries this caller cannot read.
  hidden: number;
  // A scan for this kind is in flight; the report shown is the previous one.
  running: boolean;
  // This server can run a scan at all (its helper tool is installed).
  available: boolean;
}

// SimilarStartRequest is POST /api/tools/similar's body. max_difference
// is for photo runs only (0-40), tolerance for video runs only (0-20); the
// server refuses either on any other kind. There is deliberately no
// library list: a run always covers every library holding the kind.
export interface SimilarStartRequest {
  kind: MediaKind;
  max_difference?: number;
  tolerance?: number;
}

// SessionInfo describes who is signed in (from /api/session or login).
// While impersonating, username/admin/roles describe the impersonated
// user and real_username is the admin behind it.
export interface SessionInfo {
  ok: boolean;
  username?: string;
  admin: boolean;
  roles?: Record<string, string>;
  impersonating?: boolean;
  real_username?: string;
  // language is the account's own interface language, "" for Auto (the
  // browser's language when translated, else the server's), and for a token
  // or open-mode session. Absent from a server older than the field.
  language?: string;
}

// Credentials is either a username/password pair or the API token.
export type Credentials =
  | { username: string; password: string }
  | { token: string };

// User is one account as returned by the admin user API.
export interface User {
  id: string;
  username: string;
  admin: boolean;
  roles: Record<string, string>;
  created_at: number;
  language: string; // "" = Auto
  last_login?: number; // unix seconds; absent = never
  last_seen?: number;
}

export type VolumeLevelingLevel = "off" | "normal" | "stronger";

// Collection is a user-owned group of media files (audio playlist, photo
// album, or video grouping). role is the caller's effective access.
//
// membership is how the member list is produced, a separate axis from
// type: "static" is a curated file list, "dynamic" is a saved search that
// re-resolves on every read, so its item_count is a live query rather than
// a stored number. Both answer /items in this same search-shaped envelope.
export interface Collection {
  id: string;
  owner_id: string;
  name: string;
  type: string;
  membership: "static" | "dynamic";
  // The saved search, as JSON in the same wire vocabulary the URL uses.
  // Empty on a static collection. Parse with savedQueryToParams.
  query: string;
  ordered: boolean;
  description: string;
  // Maximum audio bitrate a device sync downsizes this collection's files
  // to ("96k"|"128k"|"160k"|"192k"), or "" for no cap. Only meaningful (and
  // only settable) on an audio collection. Requires the
  // "collections.sync_max_bitrate" capability; absent on older servers.
  sync_max_bitrate: string;
  // A device sync's policy for a file its platform cannot decode:
  // "transcode" (also what "" means — the default), "skip" (leave it off
  // the device), "original" (download it unplayable, today's behaviour).
  // Only meaningful (and only settable) on a video or mixed collection.
  // Requires the "collections.sync_transcode_video" capability; absent on
  // older servers.
  sync_transcode_video: string;
  // Layout the dashboard opens this collection in ("list"|"table"|"grid"),
  // or "" for the per-type default — mirrors a library's default_view
  // exactly, down to the vocabulary (viewsForType/defaultViewForType).
  // Requires the "collections.default_view" capability; absent on older
  // servers, where the field never reaches storage on write.
  default_view: string;
  // Ordered list-view column keys, or [] for the per-type default — mirrors
  // a library's columns exactly, down to the resolver
  // (resolveColumns/availableColumns/defaultColumns). Requires the
  // "collections.columns" capability; absent on older servers, where the
  // field never reaches storage on write.
  columns: string[];
  // Raise this collection's quiet songs as they play (leveling.ts). On by
  // default for an audio collection, always false for any other type.
  volume_leveling: boolean;
  // How far: "off" exactly when volume_leveling is false. This player raises
  // "stronger" as "normal"; only the phone apps go further.
  volume_leveling_level: VolumeLevelingLevel;
  created_at: number;
  updated_at: number;
  item_count: number;
  total_size: number;
  is_owner: boolean;
  role: "owner" | "admin" | "viewer";
  // Kinds breaks item_count down by the members' own media kind. Present
  // only when collections() was asked withKinds — like total_size on the
  // plain list, it costs the server an extra query per collection.
  kinds?: Record<string, number>;
}

// LayoutEntry is one row of the user's own arrangement of their collections
// list, in display order: a group, or where one collection sits.
export interface LayoutEntry {
  id: string; // the collection's, or for a group one minted here
  parent_id?: string; // the group it is in; absent at the top level
  kind: "group" | "collection";
  name?: string; // groups only
  hidden?: boolean;
  collapsed?: boolean; // groups only
}

// CollectionShare is one sharing grant: a user and their role.
export interface CollectionShare {
  user_id: string;
  username: string;
  role: "admin" | "viewer";
}

// DownloadSummary is POST /api/files/download/summary.
export interface DownloadSummary {
  files: number;
  total_size: number;
  max_size: number;
  too_large: boolean;
  // Names of files that cannot be read and would be left out.
  skipped: string[];
}

// CollectionExportItem/CollectionExportDoc mirror the server's export
// format (openapi.yaml CollectionExport/CollectionExportItem) — the shape
// a file downloaded from exportCollectionURL has, and so the shape a
// client reads back off disk to import one.
export interface CollectionExportItem {
  id: string;
  csig?: string;
  path: string;
  size: number;
  library: string;
  title?: string;
  artist?: string;
  album?: string;
}
export interface CollectionExportDoc {
  format: string;
  format_version: number;
  name: string;
  type: string;
  membership: "static" | "dynamic";
  ordered: boolean;
  description?: string;
  exported_at: string;
  server_version: string;
  item_count: number;
  csig_note: string;
  items: CollectionExportItem[];
}

// ImportCandidate is one file an ambiguous import item's rung considered.
export interface ImportCandidate {
  file_id: string;
  library: string;
  path: string;
}
// ImportMatch is one export item's matching result — see
// matchCollectionImport.
export interface ImportMatch {
  index: number;
  status: "matched" | "ambiguous" | "missing";
  // Which signal resolved a "matched" item (1-5, most to least specific).
  // 5 is the weakest — worth confirming rather than trusting silently
  // like 1-4.
  rung?: number;
  file_id?: string;
  candidates?: ImportCandidate[];
}
export interface ImportMatchResult {
  matched: number;
  ambiguous: number;
  missing: number;
  items: ImportMatch[];
}

// UserDirEntry is the minimal user record (id + username) from
// /api/users/directory, for share pickers.
export interface UserDirEntry {
  id: string;
  username: string;
}

// Selector identifies files for a bulk operation: an explicit id list
// or a search query (all matching). Exactly one is set.
export interface Selector {
  ids?: string[];
  query?: SearchParams;
}

// FieldSummary describes one text field across a selection: the shared
// value when uniform, or the distinct values present when mixed.
export interface FieldSummary {
  common?: string;
  values?: string[];
  mixed: boolean;
}

export interface BatchSummary {
  count: number; // whole selection
  editable: number; // files the caller can write (rest are skipped)
  capped: boolean; // selection exceeds the server cap
  fields: Record<string, FieldSummary>;
  rating: { common?: number; mixed: boolean };
  // Counts by media kind ("video"/"photo"/"audio"); kinds with no files
  // are absent. Photos store a narrower set of tags than video/audio, so
  // the form offers only the fields the selection can actually take.
  kinds: Record<string, number>;
}

// BulkPatch carries only the fields to change (title and track excluded —
// per-file).
export interface BulkPatch {
  genre?: string;
  artist?: string;
  album?: string;
  album_artist?: string;
  comment?: string;
  date?: string;
  rating?: number;
  // keywords replaces or (with keyword_mode "add") unions the keyword list.
  keywords?: string[];
  // gps is the capture location, "latitude, longitude" in decimal degrees.
  // Photos and video, but not audio — the inverse of the fields above it,
  // which apply to video and audio and are dropped for photos. See src/geo.ts.
  gps?: string;
}

// KeywordMode selects how a bulk keyword edit combines with each file's
// existing keywords. Ignored when the patch carries no keywords.
export type KeywordMode = "add" | "replace";

export interface BatchItem {
  path: string;
  reason: string;
}

export interface BatchResult {
  requested: number;
  updated: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// OrganizeMove is the plan for one file: its current path, the path its
// metadata maps to under the library's structure, and whether it can move
// there. status is one of: planned, already_in_place, dest_exists,
// no_structure, no_access, offline, not_writable, error.
export interface OrganizeMove {
  id: string;
  from: string;
  to?: string;
  status: string;
  reason?: string;
}

export interface OrganizeSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually move
  capped: boolean;
  moves: OrganizeMove[];
}

export interface OrganizeResult {
  requested: number;
  moved: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// MoveMove is the plan for one file under an explicit destination: the
// general form of OrganizeMove, which renders its destination from the
// library's structure template instead. to_library is set only for a
// cross-library move. status adds wrong_kind and bad_dest to the organize
// set, and never carries no_structure (a chosen destination needs no
// template).
export interface MoveMove extends OrganizeMove {
  to_library?: string;
}

export interface MoveSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually move
  capped: boolean;
  moves: MoveMove[];
}

export interface MoveResult {
  requested: number;
  moved: number;
  // renamed counts moves that landed on a suffixed name because something
  // was already there (on_conflict "rename").
  renamed: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// MoveOptions is the destination half of a move request. dest_dir is
// library-relative and need not exist — it is created when the move
// applies. Empty toLibrary means "same library as each file".
export interface MoveOptions {
  destDir: string;
  toLibrary?: string;
  onConflict?: "fail" | "rename";
}

// SetDateItem is the plan for one file: its current date tag and the date
// its modification time maps to. status is one of: planned, unchanged,
// blocked (see reason).
export interface SetDateItem {
  id: string;
  path: string;
  current?: string;
  next: string;
  status: string;
  reason?: string;
}

export interface SetDateSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually change
  capped: boolean;
  items: SetDateItem[];
}

export interface SetDateResult {
  requested: number;
  updated: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// RefreshItem is the plan for one file under "Refresh metadata from file".
// status is one of: planned, blocked (see reason). There is no
// "unchanged" — a refresh always re-reads the file.
export interface RefreshItem {
  id: string;
  path: string;
  status: string;
  reason?: string;
}

export interface RefreshSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually be re-read
  capped: boolean;
  items: RefreshItem[];
}

export interface RefreshResult {
  requested: number;
  updated: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// ValidateResult is the outcome of "Validate": the library's "Check files
// for damage" run over a selection. unchanged files matched the index (and
// were checked for truncation); changed ones were re-read from disk.
export interface ValidateResult {
  requested: number;
  unchanged: number;
  changed: number;
  // missing_seconds: playing time lost, when the sample tables say.
  incomplete: { id: string; path: string; missing: number; missing_seconds?: number }[];
  // Files with stray bytes after complete media — nothing missing; "Repair
  // file…" removes them.
  trailing_data: { id: string; path: string; bytes: number }[];
  // Files whose edit list plays the same media more than once — fixed by
  // "Repair file…" on the file's page (docs/user/repair.md).
  edit_list_replays: { id: string; path: string }[];
  skipped: BatchItem[];
  failed: BatchItem[];
}

// RepairIssue is one problem "Repair file…" can fix, found live in the file.
export interface RepairIssue {
  kind: string;
  summary: string;
}

// RepairResult is the outcome of "Repair file…": what was fixed, notes
// (e.g. nothing to repair), and the re-read record.
export interface RepairResult {
  file: MediaFile;
  repaired: { kind: string; detail: string }[];
  notes: string[];
}

// RestoreMetaResult is the outcome of "Set file metadata from database":
// the tags written back (as the index had them), what happened to the
// chapters (absent when the record had none), any field the file did not
// keep, and the re-read record.
export interface RestoreMetaResult {
  file: MediaFile;
  written: { field: string; value: string | number | string[] }[];
  chapters?: { written?: number; skipped?: string };
  not_retained: string[];
  notes: string[];
}

// MovConvertItem is the plan for one file under "Convert to MP4": a
// lossless .mov -> .mp4 remux (video/audio stream-copied, never
// re-encoded). status is one of: planned, blocked (see reason) — blocked
// covers everything that isn't an eligible .mov: not a .mov file, a .mp4
// sibling already exists, no write access, or audio the server's policy
// would refuse to re-encode rather than degrade.
export interface MovConvertItem {
  id: string;
  path: string;
  status: string;
  reason?: string;
}

export interface MovConvertSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually convert
  capped: boolean;
  items: MovConvertItem[];
}

export interface MovConvertResult {
  requested: number;
  converted: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// DeleteItem is the plan for one file under the Delete action. status is
// one of: planned, no_access, offline, not_writable, already_trashed,
// error (see reason). missing means the record has no file on disk — it is
// still purged, which is what the user asked for.
export interface DeleteItem {
  id: string;
  path: string;
  size: number;
  status: string;
  reason?: string;
  missing?: boolean;
}

export interface DeleteSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually be deleted
  bytes: number; // what the trash will hold — NOT space freed
  capped: boolean; // over the cap; the apply will refuse it
  items: DeleteItem[];
}

export interface DeleteResult {
  requested: number;
  deleted: number;
  permanent: boolean;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// PhotoFormat is a conversion target. The server accepts "jpg" as a
// synonym for "jpeg"; the UI only ever sends these two.
export type PhotoFormat = "heic" | "jpeg";

// ConvertItem is the plan for one file: what it is, what it would become,
// and whether it can. status is one of: planned, already_target, not_photo,
// dest_exists, no_backend, no_access, offline, not_writable, error.
export interface ConvertItem {
  id: string;
  path: string;
  to?: string; // library-relative target path
  size: number;
  status: string;
  reason?: string;
}

export interface ConvertSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually convert
  bytes: number; // what those files occupy today
  capped: boolean;
  format: string;
  backend: string; // "" when no encoder is installed on the server
  items: ConvertItem[];
}

export interface ConvertResult {
  requested: number;
  converted: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// ConvertJob is the detached pass: converting hundreds of RAW files runs
// far longer than a request, so the apply returns this and the UI polls
// (see api.convertStatus). state is "running" | "idle".
export interface ConvertJob {
  format: string;
  quality: number;
  backend: string;
  state: string;
  done: number;
  total: number;
  started_at: number;
  finished_at?: number;
  result?: ConvertResult;
  error?: string;
  libraries?: string[];
}

// TranscribeJob is one file's speech-to-text pass as the server reports it —
// mirrors transcribeJob in internal/server/transcribejob.go field for field.
// Unlike convert/scan there is no selector or summary: it always names one
// file, and the slot it runs in is server-wide (one transcription at a time),
// not per-file — see transcribeStatus.
export interface TranscribeJob {
  file: string;
  library: string;
  state: "running" | "idle";
  // percent is whisper's own progress: one update per 30-second chunk of
  // audio, covering the transcription only. The mux that follows is a
  // stream copy, so 100% is followed by a short pause before state flips.
  percent: number;
  started_at: number;
  finished_at?: number;
  // cues/language/written describe a finished run. written distinguishes
  // "no speech was found" (cues 0, written false, no error) from a run that
  // changed the file.
  cues?: number;
  language?: string;
  written?: boolean;
  error?: string;
}

// CutJob is one file's video cut / smart cut as the server reports it —
// mirrors cutJob in internal/server/cutjob.go field for field (job-queue
// item stage 7, finding 6). Like TranscribeJob it always names one file,
// but unlike transcription's server-wide slot, a different file may cut
// concurrently — see api.cutStatus.
export interface CutJob {
  file: string;
  library: string;
  state: "running" | "idle";
  smart: boolean;
  started_at: number;
  finished_at?: number;
  // result names the outcome once state is "idle" and there was no error.
  // new_id/new_path are set only for a "Save as new" cut — the trimmed
  // file's own record, which differs from the source id/path this always
  // carries. Fetch api.file(result.new_id ?? result.id) for the refreshed
  // record; the job itself carries no MediaFile. notes (smart cut only)
  // names each audio/subtitle track the cut could not keep.
  result?: { id: string; path: string; new_id?: string; new_path?: string; notes?: string };
  error?: string;
}

// TranscribeBatchItem is the plan for one file in a batch pass: whether
// it can be transcribed, and why not if not. status is one of: planned,
// not_supported, no_backend, no_access, offline, not_writable, error.
export interface TranscribeBatchItem {
  id: string;
  path: string;
  size: number;
  status: string;
  reason?: string;
}

export interface TranscribeBatchSummary {
  count: number; // files in the (capped) selection
  planned: number; // how many would actually transcribe
  bytes: number; // what those files occupy today
  capped: boolean;
  ready: boolean; // whisper-cli and a model both resolve on this server
  items: TranscribeBatchItem[];
}

export interface TranscribeBatchResult {
  requested: number;
  transcribed: number;
  skipped: BatchItem[];
  failed: BatchItem[];
}

// TranscribeBatchJob is the detached serial pass over a selection —
// deliberately slower and lower-priority than the single-file action
// (TranscribeJob above), which is free to run at the same time and wins
// the CPU when the two contend for it. state is "running" | "idle". See
// api.transcribeBatchStatus for polling and current_file for which file,
// if any, the pass is on right now.
export interface TranscribeBatchJob {
  state: string;
  done: number;
  total: number;
  started_at: number;
  finished_at?: number;
  current_file?: string;
  result?: TranscribeBatchResult;
  error?: string;
  libraries?: string[];
}

// FSListing is one folder on the server's filesystem and its subfolders.
export interface FSDir {
  name: string;
  path: string;
}

// StructureExample is one sample file in a structure preview: what it is
// and where the template puts it, relative to the library root.
export interface StructureExample {
  label: string;
  path: string;
  via_inbox: boolean; // fell back to the inbox (no structure, or a missing tag)
}

export interface FSListing {
  path: string;
  parent?: string; // absent at a filesystem root
  crumbs: FSDir[];
  roots: FSDir[];
  dirs: FSDir[];
  truncated?: boolean;
}

export class Unauthorized extends Error {}

// ApiError is every non-401 refusal from request(): the message is the
// server's `error`, as it always was, plus the status and the whole JSON
// body for a caller that must tell refusals apart (the artwork apply's 409 /
// 422 / 429 / 500-with-guard, TC-0228). A plain `catch (e) { e.message }`
// reads it exactly as before.
export class ApiError extends Error {
  status: number;
  body: Record<string, unknown>;
  constructor(status: number, body: Record<string, unknown>, fallback: string) {
    super(typeof body.error === "string" ? body.error : fallback);
    this.status = status;
    this.body = body;
  }
}

async function request<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, init);
  if (res.status === 401) throw new Unauthorized();
  if (!res.ok) {
    const body = await res.json().catch(() => ({ error: res.statusText }));
    throw new ApiError(res.status, body ?? {}, res.statusText);
  }
  // 204 No Content carries no body by definition (encoding-profile and
  // device-token delete, upload abort/cancel) — res.json() on an empty
  // body throws "Unexpected end of JSON input" rather than resolving to
  // anything a caller typed as Promise<void> could use. Every other
  // status here is expected to carry real JSON.
  if (res.status === 204) return undefined as T;
  return res.json();
}

// moveBody renders MoveOptions into the wire field names. Empty values are
// omitted rather than sent blank: the server reads a missing to_library as
// "same library" and a missing on_conflict as "fail".
function moveBody(opts: MoveOptions) {
  return {
    dest_dir: opts.destDir,
    to_library: opts.toLibrary || undefined,
    on_conflict: opts.onConflict || undefined,
  };
}

function post<T>(url: string, body: unknown, method = "POST"): Promise<T> {
  return request<T>(url, {
    method,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// TranscodeMode is how much of the transcode fallback a server offers.
// "copy" is the useful middle: it serves the files that need only a remux
// (a container or audio track the client cannot handle) and declines the
// ones needing a real video re-encode, which is the position a low-powered
// machine actually wants.
export type TranscodeMode = "full" | "copy" | "off";

// PasswordPolicy is the server's password policy, weakest first: minimum
// 8, 12 and 14 characters; every one refuses common passwords and the
// username.
export type PasswordPolicy = "home" | "standard" | "exposed";

// Settings are server-wide preferences, writable only by a global admin.
// Anyone signed in reads them, but the operational fields (announce_*,
// transcode, hover_cache_max_bytes, and the log/metrics fields this type does
// not model) are sent to a global admin only and are absent otherwise, hence
// optional here; only the admin Server page reads them.
export type HomeScreen = "newest" | "blank";

// HOME_SCREEN_EVENT is dispatched on window when an admin changes
// home_screen, carrying the new value as its detail, so an open browse view
// follows without refetching settings on every visit home.
export const HOME_SCREEN_EVENT = "tc-home-screen";

export type Settings = {
  // always_copy_tag_writes routes every tag write through a copy, rather than
  // only the writes that would resize the file. Protection against a torn
  // whole-file rewrite is unconditional and has no setting; this is the
  // troubleshooting escalation for storage that is actively misbehaving.
  always_copy_tag_writes: boolean;
  // announce_enabled is the operator's switch for mDNS advertisement; it can
  // only turn --announce off, never on where the flag/loopback heuristic say
  // no. announce_available reports that ceiling, so the UI can tell "the
  // deployment forbids this" from "the operator turned it off".
  //
  // announce_available is false on the macOS app (it always runs the server
  // with --announce=false, publishing through Apple's Bonjour API instead),
  // which is what announce_external is
  // for: true there, so the UI can tell "nothing advertises this server"
  // apart from "something else does, outside this setting entirely".
  announce_enabled?: boolean;
  announce_available?: boolean;
  announce_external?: boolean;
  // announce_active is whether this server's own responder is actually
  // running right now, distinct from announce_enabled && announce_available
  // (which only say it is permitted to). discovery.Advertise can still fail
  // — a firewall, or another process already holding UDP 5353 — and
  // announce_error carries that failure's message when it does.
  announce_active?: boolean;
  announce_error?: string;
  // backfill_date_from_mtime has the scan write a date tag derived from a
  // file's own modification time into any file it extracts that has none.
  // Off by default — a new automatic mutation of files scanning never used
  // to touch, not a bug fix, so it stays an explicit opt-in. A library can
  // override this individually — see Library.backfill_date.
  backfill_date_from_mtime: boolean;
  // transcode is the video transcode fallback's policy and what it is
  // costing right now. Grouped rather than flattened because the numbers
  // only mean anything together: a cap says nothing about whether it binds
  // until you can see how many sessions are actually running.
  //
  // mode/available are the same asymmetry as announce_enabled/available,
  // with three positions instead of two: `available` is the ceiling
  // --transcode-fallback set, `mode` is what is in force after the
  // operator's narrowing, and `stored` is their own choice — empty when
  // they have not narrowed anything, so the UI can say "following the
  // flag" rather than pretending they picked the flag's value.
  transcode?: {
    mode: TranscodeMode;
    available: TranscodeMode;
    stored: TranscodeMode | "";
    // ready is false when ffmpeg is missing or there is no cache
    // directory, in which case no mode does anything at all.
    ready: boolean;
    // sessions is the concurrent video re-encode cap; copy_limit is the
    // much higher bound on remux-only sessions, which cost about what
    // direct play costs. encoding/copying are what is running now.
    sessions: number;
    copy_limit: number;
    encoding: number;
    copying: number;
    // max_height is the tallest picture a re-encode produces. Never
    // upscales, and never applies to the remux path.
    max_height: number;
  };
  // server_name is the effective display name a multi-server client shows
  // for this server — the operator's stored override, or this host's name
  // (the same name mDNS discovery already shows) when none is set, so this
  // is never empty. Writable, unlike almost everything else on this page:
  // a display name is a user-facing label with no operational meaning, not
  // a deployment fact a compose file declares, so editing it here widens
  // nothing the way a real deployment switch would.
  server_name: string;
  // hover_cache_max_bytes is the byte ceiling for the video hover-preview
  // slideshow's frame cache, enforced continuously as frames are written
  // and by the weekly cache-eviction job alike. How much of it is actually
  // in use is reported separately, at ServerInfo.hover_cache — this is the
  // preference, that is the measurement.
  hover_cache_max_bytes?: number;
  // default_encoding_profile is the id of the encoding profile (see
  // EncodingProfile below) a bulk-apply action pre-selects, empty when
  // none is set. The profiles themselves live at GET /api/encoding-profiles,
  // not here — this is only the pointer.
  default_encoding_profile: string;
  // Finished-job history's retention: whether the Job Queue keeps finished
  // jobs at all, and for how many days (1–365).
  job_history_enabled: boolean;
  job_history_days: number;
  // password_policy is the policy in force (the stricter of the server's
  // --password-policy floor and the admin's choice) and password_min_length
  // its minimum, for the hint on any form that sets a password. Sent to
  // every signed-in user.
  password_policy: PasswordPolicy;
  password_min_length: number;
  // home_screen is what the All-libraries home shows before any search:
  // "newest" (every readable file, newest capture date first, the default)
  // or "blank" (a search prompt). Sent to every signed-in user.
  home_screen: HomeScreen;
  // language is the server's language, a BCP 47 tag: the interface
  // language for an account on Auto whose browser language is not
  // available, and the default wherever the dashboard needs a language of
  // its own, such as a new subtitle track's. Sent to every signed-in user.
  language: string;
  // languages is every value language (and an account's own language,
  // besides Auto) may take: the server's list (db.Languages), the only one.
  // Absent from a server older than the field.
  languages?: string[];
  // Admin only: the flag's floor, the admin's stored choice ("" = following
  // the flag), and whether the server listens beyond loopback (the hint).
  password_policy_floor?: PasswordPolicy;
  password_policy_stored?: PasswordPolicy | "";
  network_reachable?: boolean;
};

// EncodingProfile is a server-level, named recipe for re-encoding a video:
// h265, the source's own frame rate held constant, a raw CRF and an AAC
// audio bitrate. Nothing about dimensions, cropping or filters — a profile
// is a short list of named, validated fields, not an ffmpeg argument box.
// Readable by anyone signed in; writable only by a global admin.
//
// crf used to be a closed three-level enum ("quality": low/medium/high)
// plus a separate server-computed "crf" echo of what that level actually
// resolved to per codec. The encode UI overhaul tracker item (2026-09-22)
// retired the enum after a real user directly asked for finer control ("I
// couldn't set q30 or q32 as easily if I wanted to"): crf is now the one
// and only field, always an explicit number (no "" empty-means-default
// convention the way codec/audio_bitrate keep) — there is no longer an
// enum-vs-resolved pair to show separately.
export type EncodingProfile = {
  id: string;
  name: string;
  // "" reads as the built-in default for both, exactly like a library's
  // empty-means-default columns — so raising a default later needs no
  // rewrite of existing profiles. "" for codec means h265.
  codec: "" | "h264" | "h265";
  // ffmpeg's own -crf range (0-51), identical for both codecs — but an
  // x265 CRF and an x264 CRF are not perceptually comparable.
  crf: number;
  audio_bitrate: "" | "128k" | "160k" | "192k" | "256k";
  created_at: number;
  updated_at: number;
};

// EncodeApplyItem is the plan for one file in an applied-profile pass:
// whether it would be re-encoded, and why not if not. status is one of:
// planned, not_video, no_access, offline, not_writable — the per-file
// refusals (unsupported container, no video stream, chapter pictures)
// only surface once the pass actually reaches that file (skipped/failed
// in the result), the same plan/apply split "Convert to MP4…" uses.
export interface EncodeApplyItem {
  id: string;
  path: string;
  size: number;
  codec?: string; // the file's current video codec, for context
  // to is set only for a .mov file — the .mp4 path it converts to as
  // part of applying the profile, automatically, not a separate step.
  to?: string;
  status: string;
  reason?: string;
}

export interface EncodeApplySummary {
  count: number;
  planned: number;
  // converting is how many of the planned files change container to .mp4
  // as part of this apply (.mov, and every non-MP4-family container);
  // converting_mov is its .mov subset, kept for older clients.
  converting: number;
  converting_mov: number;
  bytes: number;
  capped: boolean;
  profile: EncodingProfile;
  // crf/audio_bitrate are the *resolved* settings this run would use — the
  // profile's own stored defaults, or this request's overrides. codec is
  // never overridable per run, so it is always profile.codec and is not
  // repeated here.
  crf: number;
  audio_bitrate: EncodingProfile["audio_bitrate"];
  items: EncodeApplyItem[];
  // Whether this server can run a quality_check (ffmpeg with libvmaf),
  // probed once per process. Absent from a server that predates the
  // check (video.encode_quality_check), which the popup reads as "hide
  // the control" — the dashboard ships with its server, so that happens
  // only under `npm run dev` against an older one.
  quality_check_available?: boolean;
  // Set when quality_check_available is false; shown beside the disabled
  // control.
  quality_check_unavailable_reason?: string;
}

// QualityCheckLevel is a vidqc quality check's effort: vidqc's own Medium
// (≈1 sample/s) and Quick (≈1 sample every 3 s), both denser on a short clip
// (at least 300 / 100 samples). "thorough" is not offered.
export type QualityCheckLevel = "default" | "quick";

export interface EncodeApplyResult {
  requested: number;
  applied: number;
  skipped: BatchItem[];
  failed: BatchItem[];
  // NewID/NewPath are set only when this pass ran a single-file
  // save-as-new encode and it succeeded — the id/path of the second record
  // ApplyProfileFile minted. Absent for every overwrite-in-place run and
  // for a bulk pass, which never offers save-as-new (decision 2 of the
  // encode UI overhaul tracker item).
  new_id?: string;
  new_path?: string;
  // notes names, per applied file, the streams dropped because no MP4 can
  // carry them (undecodable audio, bitmap subtitles). Absent when none.
  notes?: BatchItem[];
}

// EncodeApplyJob is the detached serial pass applying an encoding profile
// over a selection — strictly serial and priced against the server's
// shared --transcode-sessions budget (the same one live playback fallback
// draws from), so it can run far longer than a batch transcription pass
// over the same selection. state is "running" | "idle".
export interface EncodeApplyJob {
  profile_id: string;
  profile_name: string;
  codec: EncodingProfile["codec"];
  crf: number;
  audio_bitrate: EncodingProfile["audio_bitrate"];
  state: string;
  done: number;
  total: number;
  started_at: number;
  finished_at?: number;
  current_file?: string;
  result?: EncodeApplyResult;
  error?: string;
  libraries?: string[];
  // The quality check this pass runs after its one file commits; absent
  // when it is off.
  quality_check?: QualityCheckLevel;
  // "quality_check" while that check runs (done is held back and there is
  // no percent), "encoding" otherwise; absent once idle.
  phase?: "encoding" | "quality_check";
}

// VersionInfo is GET /api/version, trimmed to what the dashboard uses.
export type VersionInfo = {
  license: string;
  source_url: string;
  // What this server can do, by name ("artwork.lookup", …): having a
  // feature, not that it is turned on.
  capabilities?: string[];
};

// ServerInfo is the Settings > Server view: what an operator needs to answer
// "is this server healthy" and "why did that not work". Admin-only.
export type HelperStatus = {
  name: string;
  found: boolean;
  path?: string;
  version?: string;
  optional: boolean;
  // What stops working without it — the part that makes the panel useful.
  enables: string;
  // Where this tool's own source lives — several are GPL/LGPL and exec'd
  // rather than linked (see packaging/macos/licenses/README.md); absent for
  // tools with no stable public source page worth linking.
  source_url?: string;
};

export type JobStatus = {
  job: string;
  scope: string; // library id, or "" for server-wide
  last_run?: number;
  last_ok?: number;
  last_error?: string;
};

export type StorageStatus = {
  library: string;
  files: number;
  bytes: number;
  trash_files: number;
  trash_bytes: number;
  // When the trash was last measured. Absent means never, so the
  // figures should not be presented as current.
  trash_measured?: number;
  // Same "last measured" story as trash, but for .tc-staging (upload_sweep)
  // and resting remux temps (temp_sweep) — both measured by temp_sweep.
  staging_files: number;
  staging_bytes: number;
  staging_measured?: number;
  temp_files: number;
  temp_bytes: number;
  temp_measured?: number;
};

// Setup is the Settings > Setup view: the optional components this server
// knows how to describe, and which are present under <data dir>/plugins.
// Admin-only, like ServerInfo — it names filesystem paths and reports
// whether this server may open an outbound connection.
export type SetupComponent = {
  name: string;
  kind: string; // "local_asset" is the only one implemented
  // What stops working without it, in a person's words. This is what makes
  // the panel worth having: "ggml-base.bin: not installed" says nothing.
  enables: string;
  license?: string;
  source_url?: string;

  // Whether this component pinned a URL and a digest. False means
  // install-by-hand only — a legitimate registry entry, not a broken one —
  // so the page must not offer an Install button that can only ever fail.
  downloadable: boolean;

  found: boolean;
  // Where the asset belongs. Absent when the server has no data dir, in
  // which case nothing can be installed at all.
  path?: string;
  // Actual size on disk, and the size the registry expects. Both are
  // reported so a mismatch is visible: a file of the wrong size is present
  // but unusable, and showing only found would present a truncated asset
  // as a healthy one.
  bytes?: number;
  expected_bytes?: number;

  // A download in flight right now, and how far it has got (counted
  // against expected_bytes). error is why the last attempt failed; it is
  // cleared by a successful install or by removing the component.
  installing?: boolean;
  downloaded_bytes?: number;
  error?: string;
};

export type Setup = {
  // Always an array. Empty means "nothing is offered", never "the page
  // failed" — which is every server until a feature registers a component.
  components: SetupComponent[];
  // Whether this server is permitted to fetch a component. Off unless an
  // admin turns it on; a fresh install makes no outbound connection at all.
  downloads_enabled: boolean;
  // Where assets live, so the page can say where "here" is for a hand
  // placed file. Absent when the server has no data dir.
  plugin_dir?: string;
  // Online artwork lookup (TC-0228), the other network switch. Absent on a
  // server older than the feature.
  artwork_lookup?: ArtworkLookupState;
};

// ArtworkLookupState is the same object on GET /api/setup and GET
// /api/integrations: the admin's switch, the fill-field ceiling, the result
// retention, and what a lookup contacts and sends.
export type ArtworkFillField = "album" | "genre" | "date" | "ids";
export type ArtworkLookupState = {
  enabled: boolean;
  fill: ArtworkFillField[]; // what lookups may fill; [] = the picture only
  fields: ArtworkFillField[]; // every field an admin could allow
  keep_days: number; // 1-90
  hosts: string[];
  sent: string[];
};
export type ArtworkLookupPatch = {
  enabled?: boolean;
  fill?: ArtworkFillField[];
  keep_days?: number;
};

// The one-file lookup's answer (GET /api/files/{id}/artwork/candidates).
export type ArtworkTier = "exact" | "compilation" | "best" | "";
export type ArtworkChange = {
  field: "album" | "genre" | "date" | "musicbrainz_releasegroup_id" | "itunes_collection_id";
  current: string;
  value: string;
  // false: the file has a value, written only when apply's `replace` names it
  fills: boolean;
};
export type ArtworkCandidate = {
  ref: string;
  source: "itunes" | "musicbrainz";
  artist: string;
  album: string;
  title?: string;
  score: number;
  tier: ArtworkTier;
  thumb_url: string;
  image_url: string;
  id: string;
  by_id?: boolean;
  kind: "album" | "ep" | "single" | "compilation";
  write_album: string;
  genre?: string;
  year?: string;
  changes: ArtworkChange[];
};
export type ArtworkFileValues = {
  album: string;
  genre: string;
  date: string;
  has_cover: boolean;
  musicbrainz_releasegroup_id?: string;
  itunes_collection_id?: string;
};
export type ArtworkResultRow = {
  id: number;
  state: "review" | "applied" | "nothing" | "skipped";
  applied: number; // candidate index, -1 when none
  looked_up_at: number;
  expires_at: number;
};
export type ArtworkCandidates = {
  file: ArtworkFileValues;
  fill: ArtworkFillField[];
  candidates: ArtworkCandidate[];
  result?: ArtworkResultRow;
  skipped?: boolean;
  errors?: string[];
};
export type ArtworkWrote = { fields: string[]; picture: boolean; ids: string[] };
export type ArtworkApplyResult = { file: MediaFile; wrote: ArtworkWrote; kept: string[] };
// A run's tally (artworkRunResult): the job's result while it runs and its
// job-history summary once it stops. Groups are lookup groups (an album, or
// a single). A stop is `stopped` + `message` on a run that still finishes
// "completed": never read that state alone as success.
export type ArtworkRunResult = {
  run: string;
  mode: "lookup" | "apply";
  accept?: string;
  selected: number;
  not_audio: number;
  has_artwork: number;
  other_libraries: number;
  already_looked_up: number;
  files: number;
  groups: number;
  applied: number;
  review: number;
  nothing: number;
  failed: number;
  looked_up: number;
  applied_files: number;
  refused: number;
  not_reached: number;
  stopped?: "rate_limit" | "turned_off";
  rate_limited?: string;
  message?: string;
  guard?: { file: string; step: string; diff: unknown[] };
};
// POST /api/artwork/lookups/summary: the run previewed, no catalog asked.
export type ArtworkLookupSummary = ArtworkRunResult & {
  singles: number;
  estimate_seconds: number;
  // Where the already_looked_up tracks are on Album art.
  looked_up_rows?: { row: number; state: "review" | "applied" | "nothing" | "skipped"; files: number }[];
};
export type ArtworkLookupStart = {
  selector: Selector;
  accept: "exact" | "compilation" | "best" | "ask";
  fill: ArtworkFillField[];
  again: boolean;
};
// GET /api/artwork/lookups: the current or last run the caller can see.
// A finished run reads "idle" with finished_at, its result and any error
// (a guard trip); a run never seen reads "idle" with nothing else.
export type ArtworkRun = {
  state: "running" | "idle";
  run?: string;
  mode?: "lookup" | "apply";
  done?: number;
  total?: number;
  started_at?: number;
  finished_at?: number;
  estimate_seconds?: number;
  result?: ArtworkRunResult;
  error?: string;
};
// Tools › Album art: one results row (an album group or a single).
export type ArtworkResultFile = {
  id: string;
  title: string;
  artist: string;
  album: string;
  genre: string;
  date: string;
  track?: number;
  has_cover: boolean;
  musicbrainz_releasegroup_id?: string;
  itunes_collection_id?: string;
};
export type ArtworkResult = {
  // Why the catalogs could not answer, on a "nothing" row.
  error?: string;
  id: number;
  library: string;
  state: "review" | "applied" | "nothing" | "skipped";
  tier: string;
  artist: string;
  album?: string;
  title?: string;
  single: boolean;
  // Stored candidates: no ref and no changes (the row is server state, so
  // apply names a candidate by index).
  candidates: Omit<ArtworkCandidate, "ref" | "changes">[];
  applied: number; // index written, -1 when none
  run?: string;
  looked_up_at: number;
  expires_at: number;
  files: ArtworkResultFile[];
  // What the lookup was asked to fill; null when not recorded.
  fill?: ArtworkFillField[] | null;
};
export type ArtworkResultsPage = { rows: ArtworkResult[]; total: number; limit: number; offset: number };

// Job is one entry in GET /api/jobs — a currently running job aggregated
// from one of the six independent registries
// (TC-0132).
// There is no pending state: this is a live view, never a queue to drain.
// id is "<kind>:<scope>" (e.g. "encode:global", "scan:<libid>"), stable
// and route-safe under encodeURIComponent.
export type Job = {
  id: string;
  kind: string;
  title: string;
  state: string;
  library?: string;
  // Set instead of library by the batch-style kinds that can span several
  // libraries at once (convert, transcribebatch, encode); install sets
  // neither, since it touches no library at all.
  libraries?: string[];
  done?: number;
  total?: number;
  // 0 (and omitted) means unknown, not "0%" — matching the server's own
  // percentOf convention.
  percent?: number;
  // A resolved library path when present — never a bare file id, and
  // absent entirely for a caller without write access on it.
  current_file?: string;
  started_at: number;
  finished_at?: number;
  cancellable: boolean;
  error?: string;
  // Set only by encode: "quality_check" while its vidqc check runs, when
  // done is held back and percent is 0 — show indeterminate progress.
  // "scanning" for a similar-media run, which reports no progress at all.
  // "queued" for a library scan waiting for another to finish (TC-0184), or a
  // loudness job waiting for another library's.
  phase?: "encoding" | "quality_check" | "scanning" | "queued";
};

// JobHistoryEntry is one finished job, kept for the server's retention
// window (Settings > Server). kind/title/library/libraries match Job, so
// one row layout serves both lists; job_id is the live id it ran under.
export type JobHistoryEntry = {
  id: number;
  job_id: string;
  kind: string;
  title: string;
  state: "completed" | "failed" | "cancelled";
  library?: string;
  libraries?: string[];
  done?: number;
  total?: number;
  // Items that failed inside a pass that otherwise completed.
  failed?: number;
  started_at: number;
  finished_at: number;
  // Username as of the run. Absent with scheduled false means no account
  // started it (the API token, or an open-mode server).
  started_by?: string;
  scheduled?: boolean;
  // error and summary are present only for a caller who could also clear
  // the row (write access on its libraries) — both routinely carry paths.
  // summary is per-kind JSON; see jobs.tsx's summaryLines.
  error?: string;
  summary?: Record<string, unknown>;
  // True when the row has saved output (only encode saves any). Shown to
  // anyone who can see the row, but the log route needs what summary
  // does — so offer it on has_log && summary, never has_log alone.
  has_log?: boolean;
};

export type JobsResponse = {
  // Always an array, even when nothing is running — never null.
  jobs: Job[];
  // Finished jobs inside the retention window, newest first. Always an
  // array; absent only from a server that predates job history.
  history?: JobHistoryEntry[];
  // The retention window in days, 0 when history is turned off.
  history_days?: number;
};

export type ServerInfo = {
  helpers: HelperStatus[];
  jobs: JobStatus[];
  storage: StorageStatus[];
  log: { file: string; level: string; bytes?: number };
  metrics: { enabled: boolean; path?: string; flag?: string };
  database: { path: string; bytes: number };
  // Thumbnail/render cache size, measured by the last thumb_evict run.
  // Includes hover-preview frames too — hover_cache below is that subset
  // broken out on its own, not a replacement for this total.
  thumb_cache: { bytes: number; files: number; measured_at?: number };
  // The video hover-preview slideshow's frame cache, same shape as
  // thumb_cache, measured on the last eviction pass or cap-enforcement
  // sweep, whichever ran more recently. See Settings.hover_cache_max_bytes
  // for the ceiling this is measured against.
  hover_cache: { bytes: number; files: number; measured_at?: number };
  // Free/total space per filesystem the server writes to — omitted per-entry
  // if the probe failed or timed out (e.g. a dropped network mount).
  disk: { label: string; path: string; free_bytes: number; total_bytes: number }[];
};

// UploadSession is one in-flight upload. `offset` is how many bytes the
// server actually holds — the resume point after a dropped connection.
export interface UploadSession {
  id: string;
  library: string;
  filename?: string;
  ext?: string;
  size: number;
  offset: number;
  dest_dir?: string;
  expires_at?: number;
}

// UploadCommit is what a finished upload produced. `viaInbox` says the
// library's structure template could not place the file, so it was set
// aside rather than filed — worth showing, since it is the difference
// between "done" and "done, go and tag it".
export interface UploadCommit {
  duplicate: boolean;
  viaInbox: boolean;
  file: MediaFile;
}

// DeviceToken is a credential left on a device so a background upload
// survives the app being suspended. The secret half is never returned by
// anything but the call that mints it.
export interface DeviceToken {
  id: string;
  user_id: string;
  name?: string;
  library?: string;
  scope: string;
  created_at: number;
  last_used?: number;
  expires_at?: number;
}

// DeviceTokenRow is a device token joined to its owner's username, for
// the admin listing.
export interface DeviceTokenRow extends DeviceToken {
  username: string;
}

// SessionRow is one signed-in browser or app, for the admin listing. id
// names the row for revoking; it is not the session cookie.
export interface SessionRow {
  id: string;
  user_id?: string;
  username: string; // "" = signed in with the API token
  created_at: number;
  last_seen?: number;
  expires_at: number;
  user_agent?: string;
  ip?: string;
  current?: boolean; // the session making the request
}

export const api = {
  login: (creds: Credentials) => post<SessionInfo>("/api/login", creds),
  logout: () => post<{ ok: boolean }>("/api/logout", {}),
  async session(): Promise<SessionInfo | null> {
    const res = await fetch("/api/session");
    return res.ok ? res.json() : null;
  },
  changePassword: (current: string, newPassword: string) =>
    post<{ ok: boolean }>("/api/users/me/password", { current, new: newPassword }),
  users: () => request<User[]>("/api/users"),
  createUser: (u: {
    username: string;
    password: string;
    admin: boolean;
    roles: Record<string, string>;
    language: string;
  }) => post<User>("/api/users", u),
  updateUser: (
    id: string,
    patch: {
      password?: string;
      admin?: boolean;
      roles?: Record<string, string>;
      language?: string;
    }
  ) => post<User>(`/api/users/${id}`, patch, "PATCH"),
  // updateMe changes the caller's own preferences (interface language).
  updateMe: (patch: { language?: string }) =>
    post<SessionInfo>("/api/users/me", patch, "PATCH"),
  deleteUser: (id: string) =>
    request<{ ok: boolean }>(`/api/users/${id}`, { method: "DELETE" }),
  impersonate: (id: string) =>
    post<SessionInfo>(`/api/users/${id}/impersonate`, {}),
  stopImpersonating: () => post<SessionInfo>("/api/impersonate/stop", {}),
  settings: () => request<Settings>("/api/settings"),
  serverInfo: () => request<ServerInfo>("/api/server-info"),
  // The unauthenticated handshake; the Settings nav reads license/source_url
  // from it so every user, not only an admin, is shown where the source is.
  version: () => request<VersionInfo>("/api/version"),
  // GET /api/jobs, for the Job Queue page's polling — every currently
  // running job across all six registries, filtered to what the caller
  // may see.
  jobs: () => request<JobsResponse>("/api/jobs"),
  // The job detail page's captured output (job-queue item stage 5) —
  // fetched the same non-JSON way api.serverLog is, since it is plain
  // text, not a JSON document.
  async jobLog(id: string): Promise<string> {
    const res = await fetch(`/api/jobs/${encodeURIComponent(id)}/log`);
    if (res.status === 401) throw new Unauthorized();
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error ?? res.statusText);
    }
    return res.text();
  },
  // A finished job's saved output (GET /api/jobs/history/{id}/log) — the
  // same text/plain shape as jobLog, kept with the history row. For an
  // encode with a quality check, this is where vidqc's report lives.
  async jobHistoryLog(id: number): Promise<string> {
    const res = await fetch(`/api/jobs/history/${id}/log`);
    if (res.status === 401) throw new Unauthorized();
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error ?? res.statusText);
    }
    return res.text();
  },
  // DELETE /api/jobs/{id} — cancel (job-queue item stage 6). Returns the
  // updated job, not a bare ok — same posture as encodeApplyCancel below,
  // which this generalizes over all six registries.
  cancelJob: (id: string) =>
    request<Job>(`/api/jobs/${encodeURIComponent(id)}`, { method: "DELETE" }),
  // DELETE /api/jobs/history — drops every finished job the caller may
  // manage (write access on its libraries); rows they cannot are left.
  clearJobHistory: () =>
    request<{ removed: number }>("/api/jobs/history", { method: "DELETE" }),
  // ---- optional components (Settings > Setup) ----
  //
  // Every one of these returns the same document, so an action never needs
  // a follow-up fetch to know what the page now holds.
  setup: () => request<Setup>("/api/setup"),
  updateSetup: (patch: { downloads_enabled?: boolean; artwork_lookup?: ArtworkLookupPatch }) =>
    post<Setup>("/api/setup", patch, "PATCH"),
  // ---- online artwork lookup (TC-0228) ----
  //
  // Any signed-in user, on or off: whether lookups are on and what they may
  // fill, for deciding whether to offer the menu entry at all.
  integrations: () =>
    request<{ artwork_lookup: ArtworkLookupState }>("/api/integrations"),
  // Without fresh, a file with a live results row is answered from it (no
  // catalog is asked, `result` set); fresh asks the catalogs and replaces it.
  // With terms it is a custom search: only what that text found.
  artworkCandidates: (id: string, fresh = false, terms?: Record<string, string>) => {
    const q = terms ? new URLSearchParams(terms).toString() : fresh ? "fresh=1" : "";
    return request<ArtworkCandidates>(`/api/files/${encodeURIComponent(id)}/artwork/candidates${q && "?" + q}`);
  },
  artworkApply: (
    id: string,
    body: { ref: string; fill: ArtworkFillField[]; replace: string[] }
  ) => post<ArtworkApplyResult>(`/api/files/${encodeURIComponent(id)}/artwork/apply`, body),
  artworkLookupStatus: () => request<ArtworkRun>("/api/artwork/lookups"),
  // Many files (stage 5): the preview (no catalog asked, answered while
  // off too), the start (202 with the run), and cancel.
  artworkLookupSummary: (body: ArtworkLookupStart) =>
    post<ArtworkLookupSummary>("/api/artwork/lookups/summary", body),
  artworkLookupStart: (body: ArtworkLookupStart) => post<ArtworkRun>("/api/artwork/lookups", body),
  artworkLookupCancel: () => request<ArtworkRun>("/api/artwork/lookups", { method: "DELETE" }),
  // Tools › Album art. Rows the caller can write; all answer while off.
  artworkResults: (p: { state?: string; library?: string; run?: string; rows?: string; limit?: number; offset?: number }) => {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(p)) if (v !== undefined && v !== "") q.set(k, String(v));
    return request<ArtworkResultsPage>(`/api/artwork/results?${q}`);
  },
  artworkResultsCount: () => request<{ review: number }>("/api/artwork/results/count"),
  // A small job in the one artwork slot (202 with the run).
  artworkResultsApply: (body: {
    choices: { row: number; candidate: number }[];
    fill: ArtworkFillField[];
    replace: string[];
  }) => post<ArtworkRun>("/api/artwork/results/apply", body),
  artworkResultsSearch: (
    row: number,
    terms: { source: string; artist: string; album?: string; title?: string }
  ) => post<{ row: ArtworkResult; added: number; errors?: string[] }>("/api/artwork/results/search", { row, ...terms }),
  artworkResultsSkip: (ids: number[]) => post<{ skipped: number }>("/api/artwork/results/skip", { ids }),
  artworkResultsClear: (by: { ids: number[] } | { state: string }) =>
    request<{ removed: number }>(
      "/api/artwork/results?" +
        ("ids" in by ? `ids=${by.ids.join(",")}` : `state=${encodeURIComponent(by.state)}`),
      { method: "DELETE" }
    ),
  // Starts a detached download and returns immediately (202). Progress
  // arrives on the component's own row from setup(), not from here.
  installComponent: (name: string) =>
    post<Setup>(`/api/setup/${encodeURIComponent(name)}/install`, {}),
  // Cancels an install in flight, or removes the installed file when there
  // is none. Not gated by downloads_enabled: deleting a file is not a
  // network act.
  removeComponent: (name: string) =>
    request<Setup>(`/api/setup/${encodeURIComponent(name)}`, { method: "DELETE" }),
  async serverLog(lines = 200): Promise<string> {
    const res = await fetch(`/api/server-log?lines=${lines}`);
    if (res.status === 401) throw new Unauthorized();
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error ?? res.statusText);
    }
    return res.text();
  },
  // transcode_mode is a patch-only key: it narrows Settings.transcode, and
  // is not a field of it. "" clears the narrowing and follows the flag.
  updateSettings: (
    patch: Omit<Partial<Settings>, "password_policy"> & {
      transcode_mode?: TranscodeMode | "";
      // "" stops choosing and follows the --password-policy floor again.
      password_policy?: PasswordPolicy | "";
    },
  ) =>
    post<Settings>("/api/settings", patch, "PATCH"),
  // ---- video encoding profiles ----
  encodingProfiles: () => request<{ profiles: EncodingProfile[] }>("/api/encoding-profiles"),
  createEncodingProfile: (body: {
    name: string;
    codec?: EncodingProfile["codec"];
    crf?: number;
    audio_bitrate?: EncodingProfile["audio_bitrate"];
  }) => post<EncodingProfile>("/api/encoding-profiles", body),
  // Only the fields a PATCH actually accepts — created_at/updated_at are
  // server-computed and read-only, so they are deliberately not part of
  // this type.
  updateEncodingProfile: (
    id: string,
    patch: Partial<Pick<EncodingProfile, "name" | "codec" | "crf" | "audio_bitrate">>,
  ) => post<EncodingProfile>(`/api/encoding-profiles/${encodeURIComponent(id)}`, patch, "PATCH"),
  deleteEncodingProfile: (id: string) =>
    request<void>(`/api/encoding-profiles/${encodeURIComponent(id)}`, { method: "DELETE" }),
  // encodeApplySummary previews which selected files would be re-encoded
  // with profileId (plus optional per-run crf/audio_bitrate overrides),
  // without touching the filesystem.
  encodeApplySummary: (
    selector: Selector,
    profileId: string,
    overrides?: { crf?: number; audio_bitrate?: string },
  ) =>
    post<EncodeApplySummary>("/api/files/encode/summary", {
      selector,
      profile_id: profileId,
      ...overrides,
    }),
  // encodeApply starts a serial pass over every "planned" file and returns
  // 202 with the job. Only one pass may be in flight at once; poll
  // encodeApplyStatus for progress. saveAsNew/filename are single-file only
  // (resolveEncodeApply rejects save_as_new unless the selector resolves to
  // exactly one file) — the bulk selection-bar call site never sets them.
  // quality_check is single-file too, but the bulk bar may send it when
  // its selection is one file; absent means off.
  encodeApply: (
    selector: Selector,
    profileId: string,
    overrides?: {
      crf?: number;
      audio_bitrate?: string;
      save_as_new?: boolean;
      filename?: string;
      quality_check?: QualityCheckLevel;
    },
  ) =>
    post<EncodeApplyJob>("/api/files/encode", {
      selector,
      profile_id: profileId,
      ...overrides,
    }),
  // encodeApplyStatus reports the current or most recent pass.
  encodeApplyStatus: () => request<EncodeApplyJob>("/api/files/encode"),
  // encodeApplyCancel stops an in-flight pass. Files already re-encoded
  // stay re-encoded; it only stops starting more of them.
  encodeApplyCancel: () => request<EncodeApplyJob>("/api/files/encode", { method: "DELETE" }),
  // ---- uploads ----
  //
  // An upload is three calls, not one: open a session, append bytes with
  // Content-Range, then commit. The shape is forced by placement — the
  // server cannot know a destination path until it has read the file's own
  // metadata, so there is no URL to PUT to until the bytes are all there.
  createUpload: (library: string, body: { filename: string; size: number; dest_dir?: string }) =>
    post<UploadSession>(`/api/libraries/${encodeURIComponent(library)}/uploads`, body),
  // Appends one chunk and returns the server's offset afterwards. A 409
  // means the server disagrees about where we are; its Upload-Offset header
  // carries the truth and the caller resumes from there rather than
  // guessing, because a guess is how a file ends up with a hole that every
  // header check calls healthy.
  appendUpload: async (
    id: string,
    chunk: Blob,
    start: number,
    total: number,
  ): Promise<{ offset: number; conflict: boolean }> => {
    const res = await fetch(`/api/uploads/${encodeURIComponent(id)}`, {
      method: "PATCH",
      headers: {
        "Content-Type": "application/octet-stream",
        "Content-Range": `bytes ${start}-${start + chunk.size - 1}/${total}`,
      },
      body: chunk,
    });
    if (res.status === 401) throw new Unauthorized();
    const offset = Number(res.headers.get("Upload-Offset") ?? start);
    if (res.status === 409) return { offset, conflict: true };
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error ?? res.statusText);
    }
    return { offset, conflict: false };
  },
  // Commits a completed session. A 200 means the library already held these
  // exact bytes, which to an uploader is success; a 201 means a new file.
  completeUpload: async (id: string): Promise<UploadCommit> => {
    const res = await fetch(`/api/uploads/${encodeURIComponent(id)}/complete`, { method: "POST" });
    if (res.status === 401) throw new Unauthorized();
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error ?? res.statusText);
    }
    const body = await res.json();
    return {
      duplicate: res.status === 200,
      viaInbox: res.headers.get("X-Upload-Placement") === "inbox",
      file: (body.file ?? body) as MediaFile,
    };
  },
  abandonUpload: (id: string) =>
    fetch(`/api/uploads/${encodeURIComponent(id)}`, { method: "DELETE" }),

  // Per-device credentials for background uploads. The secret comes back
  // exactly once, from createDeviceToken; the listing never carries it.
  deviceTokens: () => request<{ tokens: DeviceToken[] }>("/api/device-tokens"),
  // Every device on the server, with its owner. Admin-only, and the one
  // place "which devices can reach my libraries" is answerable.
  sessions: () => request<{ sessions: SessionRow[] }>("/api/sessions/all"),
  revokeSession: (id: string) =>
    request<void>(`/api/sessions/${encodeURIComponent(id)}`, { method: "DELETE" }),
  allDeviceTokens: () =>
    request<{ tokens: DeviceTokenRow[] }>("/api/device-tokens/all"),
  createDeviceToken: (body: { name: string; library: string; days?: number }) =>
    post<{ token: string; detail: DeviceToken }>("/api/device-tokens", body),
  deleteDeviceToken: (id: string) =>
    request<void>(`/api/device-tokens/${encodeURIComponent(id)}`, { method: "DELETE" }),
  libraries: () => request<Library[]>("/api/libraries"),
  // Admin-only. An empty path starts at the server user's home.
  fsDirs: (path: string, signal?: AbortSignal) =>
    request<FSListing>(`/api/fs/dirs?path=${encodeURIComponent(path)}`, { signal }),
  // Where a structure template would place a few made-up files, as the
  // server's own placement rule decides (GET /api/structure/preview). An
  // invalid template rejects with the validator's message.
  structurePreview: (template: string, type: string, inboxPath: string, signal?: AbortSignal) =>
    request<{ examples: StructureExample[] }>(
      `/api/structure/preview?${new URLSearchParams({ template, type, inbox_path: inboxPath })}`,
      { signal }
    ),
  createLibrary: (lib: LibraryInput) => post<LibraryInput>("/api/libraries", lib),
  updateLibrary: (id: string, patch: Partial<Omit<LibraryInput, "id">>) =>
    post<LibraryInput>(`/api/libraries/${encodeURIComponent(id)}`, patch, "PATCH"),
  deleteLibrary: (id: string) =>
    request<{ ok: boolean }>(`/api/libraries/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  // Starts a scan and returns the job it created; it does not wait for the
  // scan to finish. Poll scanStatus for progress and the summary.
  scanLibrary: (id: string, mode: ScanMode = "pending") =>
    post<ScanStatus>(`/api/libraries/${encodeURIComponent(id)}/scan`, { mode }),
  scanStatus: (id: string) =>
    request<ScanStatus>(`/api/libraries/${encodeURIComponent(id)}/scan`),
  // Starts one job that scans the given libraries one at a time, in order
  // (capability "scan.all"). Stop it with cancelJob(SCAN_ALL_JOB_ID).
  scanAll: (mode: ScanMode, libraries: string[]) =>
    post<ScanAllStatus>("/api/libraries/scan", { mode, libraries }),
  scanAllStatus: () => request<ScanAllStatus>("/api/libraries/scan"),
  // Recorded scan problems, newest first. `before` pages backwards by id.
  // Requires admin rights on the library.
  libraryEvents: (id: string, opts: { limit?: number; before?: number } = {}) => {
    const qs = new URLSearchParams();
    if (opts.limit) qs.set("limit", String(opts.limit));
    if (opts.before) qs.set("before", String(opts.before));
    return request<LibraryEvents>(
      `/api/libraries/${encodeURIComponent(id)}/events?${qs}`
    );
  },
  // damagedFiles lists the files scans found damaged across every library
  // the caller administers. A caller who administers none gets an empty
  // overview, not an error.
  damagedFiles: () => request<DamagedFiles>("/api/libraries/damaged"),
  clearLibraryEvents: (id: string) =>
    request<{ ok: boolean }>(
      `/api/libraries/${encodeURIComponent(id)}/events`,
      { method: "DELETE" }
    ),
  // libraryActivity returns a library's daily totals, oldest first. Days with
  // nothing recorded are absent rather than zeroed — the client decides what
  // a hole means, because only it knows the difference between "none that
  // day" and "before this library was keeping totals at all".
  //
  // Needs read access rather than admin: these are the owner's own numbers
  // about their own library.
  libraryActivity: (id: string, days?: number) => {
    const qs = new URLSearchParams();
    if (days) qs.set("days", String(days));
    return request<LibraryActivity>(
      `/api/libraries/${encodeURIComponent(id)}/activity?${qs}`
    );
  },
  // libraryTrash lists what a library's trash holds. count/bytes are totals
  // over the whole trash even when entries is capped, so the space in use
  // can be shown without fetching every entry. Requires admin rights on the
  // library, and a mounted one — an unreachable trash is not an empty one.
  libraryTrash: (id: string, limit?: number) => {
    const qs = new URLSearchParams();
    if (limit) qs.set("limit", String(limit));
    return request<TrashListing>(
      `/api/libraries/${encodeURIComponent(id)}/trash?${qs}`
    );
  },
  // deleteTrashEntries destroys the named trashed files. This is permanent:
  // a trashed file has no record, so there is nothing left to recover from.
  deleteTrashEntries: (id: string, paths: string[]) =>
    post<TrashDeleteResult>(
      `/api/libraries/${encodeURIComponent(id)}/trash/delete`,
      { paths }
    ),
  // restoreTrashEntries moves the named trashed files back into the library.
  restoreTrashEntries: (id: string, paths: string[]) =>
    post<TrashRestoreResult>(
      `/api/libraries/${encodeURIComponent(id)}/trash/restore`,
      { paths }
    ),
  // emptyTrash destroys everything in the library's trash, freeing the space
  // it was holding on the library's own volume.
  emptyTrash: (id: string) =>
    request<TrashEmptyResult>(
      `/api/libraries/${encodeURIComponent(id)}/trash`,
      { method: "DELETE" }
    ),
  // clearHoverCacheLibrary removes only this library's cached hover-preview
  // frames; clearHoverCacheGlobal removes every library's. Neither is
  // destructive in any lasting sense — a cleared frame simply re-renders on
  // the next hover.
  clearHoverCacheLibrary: (id: string) =>
    request<HoverCacheClearResult>(
      `/api/libraries/${encodeURIComponent(id)}/hoverpreview/cache`,
      { method: "DELETE" }
    ),
  clearHoverCacheGlobal: () =>
    request<HoverCacheClearResult>("/api/hoverpreview/cache", { method: "DELETE" }),
  // tree loads one directory level; prefix "" is the top level.
  tree: (library: string, prefix = "") => {
    const qs = new URLSearchParams();
    if (prefix) qs.set("prefix", prefix);
    return request<TreeNode[]>(
      `/api/libraries/${encodeURIComponent(library)}/tree?${qs}`
    );
  },
  search: (params: SearchParams) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) if (v) qs.set(k, v);
    return request<SearchResponse>(`/api/search?${qs}`);
  },
  // duplicates finds exact-duplicate groups (files sharing a content
  // signature) for one media kind, across libraries the caller can read.
  duplicates: (kind: MediaKind) =>
    request<DuplicatesResponse>(`/api/tools/duplicates?kind=${kind}`),
  // similar reads the last similar-media report for one kind (any
  // signed-in user); similarStart runs a new one (global admin only) and
  // answers with the job — follow it on /api/jobs as similar:global.
  similar: (kind: MediaKind) =>
    request<SimilarResponse>(`/api/tools/similar?kind=${kind}`),
  similarStart: (req: SimilarStartRequest) => post<Job>("/api/tools/similar", req),
  // points returns the coordinates of the geotagged files matching the
  // filters in qs (built by pointsParams), for plotting the map-search
  // dots. It takes the built query string rather than the params object
  // so callers can use it as a value-compared effect dependency.
  // library omitted = the cross-library scope, which is its own endpoint
  // rather than a blank path segment: the per-library route's read-access
  // check is made against its path id, and there is no id to check here.
  points: (library: string | undefined, qs = "") =>
    request<PointsResponse>(
      library
        ? `/api/libraries/${encodeURIComponent(library)}/points?${qs}`
        : `/api/points?${qs}`
    ),
  file: (id: string) => request<MediaFile>(`/api/files/${id}`),
  // updateChapters replaces a video's chapter list (an empty list clears
  // them). The server remuxes the file and returns the refreshed record.
  updateChapters: (id: string, chapters: { start: number; title?: string }[]) =>
    post<MediaFile>(`/api/files/${id}/chapters`, { chapters }, "PUT"),
  // updateSubtitles replaces one subtitle track's cues (PUT
  // /api/files/{id}/subtitles, internal/server/subtitleedit.go). track is
  // the ordinal among the file's own subtitle streams — SubtitleTrack.index
  // — and cues are plain start/end seconds, mirroring updateChapters'
  // shape; the server does the sort/renumber/min-span/blank-line rules
  // (subwrite's own SRT normalization), not this client. replaceForeign
  // must be set to edit a track this server did not write — omitting it
  // against a foreign track 409s with ErrForeignSubtitles, which is what
  // the editor's once-per-session confirm exists to head off. The server
  // remuxes and returns the refreshed record, exactly like
  // updateChapters/updateThumbnail — unlike cutFile, which detaches (stage
  // 7) rather than remuxing inline on the request.
  updateSubtitles: (
    id: string,
    patch: {
      track: number;
      language?: string;
      cues: { start: number; end: number; text: string }[];
      replaceForeign?: boolean;
    }
  ) =>
    post<MediaFile>(
      `/api/files/${id}/subtitles`,
      {
        track: patch.track,
        language: patch.language || undefined,
        cues: patch.cues,
        replace_foreign: patch.replaceForeign || undefined,
      },
      "PUT"
    ),
  // deleteSubtitleTrack permanently removes one subtitle track (DELETE
  // /api/files/{id}/subtitles?track=N, internal/server/subtitleedit.go).
  // Irreversible — the editor's own confirm modal is the deliberate-
  // consent step; unlike updateSubtitles there is no replaceForeign-style
  // flag, since deleting overwrites no one's transcript content. Returns
  // the refreshed record, exactly like updateSubtitles, so the caller can
  // read the new subtitles list and pick the next track to show without a
  // second fetch.
  // addSubtitleTrack starts a new subtitle track (POST
  // /api/files/{id}/subtitles, capability subtitles.add): appended last,
  // marked as this server's unless imported (cues from a file the user
  // supplied), every existing track kept. language is a
  // two- or three-letter code ("" is stored as "und"); cues must hold at
  // least one non-blank cue. Returns the refreshed record; the new track
  // is the last entry of its subtitles.
  addSubtitleTrack: (
    id: string,
    language: string,
    cues: { start: number; end: number; text: string }[],
    imported?: boolean
  ) =>
    post<MediaFile>(`/api/files/${id}/subtitles`, {
      language: language || undefined,
      cues,
      imported: imported || undefined,
    }),
  deleteSubtitleTrack: (id: string, track: number) =>
    request<MediaFile>(`/api/files/${id}/subtitles?track=${track}`, { method: "DELETE" }),
  // updateThumbnail embeds the chosen frame as the file's cover-art stream,
  // replacing any existing one (internal/server/thumbnailpick.go). `crop`
  // is normalised (0..1, top-left origin) against the source frame's own
  // dimensions, never client pixels — the browser may be scrubbing an HLS
  // transcode at a different resolution than the file. Omitting it stores
  // the full, uncropped frame. The server remuxes and returns the
  // refreshed record, exactly like updateChapters.
  updateThumbnail: (id: string, patch: { time: number; crop?: ThumbnailCrop }) =>
    post<MediaFile>(`/api/files/${id}/thumbnail`, patch, "PUT"),
  // keyframes fetches (or polls) the whole-file keyframe index a lossless
  // cut can land on (internal/keyframes, video cutter item stage 1). It
  // deliberately does not go through request()/Unauthorized-throws-only
  // for a 401: 200/202/404/503 are all valid, expected outcomes here, not
  // errors, so this reads the status code directly rather than letting
  // !res.ok raise. Retry-After is 1s per the server's own doc comment;
  // the caller is expected to poll at that interval while pending.
  keyframes: async (id: string): Promise<KeyframeStatus> => {
    const res = await fetch(`/api/files/${id}/keyframes`);
    if (res.status === 401) throw new Unauthorized();
    if (res.status === 200) {
      const body = (await res.json()) as { times: number[] };
      return { state: "ready", times: body.times ?? [] };
    }
    if (res.status === 202) return { state: "pending" };
    return { state: "unavailable" };
  },
  // waveform fetches (or polls) a file's audio waveform — a peak-amplitude
  // envelope, one array entry per bucket (enhance-subtitles item stage 3,
  // internal/server/waveform.go). Same shape as keyframes above and for
  // the same reason: 200/202/404/503 are all valid, expected outcomes,
  // not errors, so this reads the status directly rather than letting
  // request()'s !res.ok path raise. Retry-After is 1s; poll at that
  // interval while pending. buckets omitted uses the server's own default
  // (2000) — pass it only when a caller actually wants a different
  // resolution, e.g. a future zoomed-in slice (the item's own out-of-
  // scope note keeps this parameterized for that reason).
  waveform: async (id: string, buckets?: number): Promise<WaveformStatus> => {
    const qs = buckets ? `?buckets=${buckets}` : "";
    const res = await fetch(`/api/files/${id}/waveform${qs}`);
    if (res.status === 401) throw new Unauthorized();
    if (res.status === 200) {
      const body = (await res.json()) as { peaks: string };
      return { state: "ready", peaks: base64ToBytes(body.peaks) };
    }
    if (res.status === 202) return { state: "pending" };
    return { state: "unavailable" };
  },
  // cutFile starts a lossless trim ([start, end) is kept, everything else
  // discarded), detached — it does NOT wait for it (job-queue item stage
  // 7). saveAsNew selects "Save as new" (a second file and record,
  // original untouched) over the default "Save cut" (in place, original
  // retired to trash). Poll cutStatus for the outcome; the result id
  // differs from `id` only for "Save as new".
  //
  // smart requests a frame-exact ("smart") cut instead: start/end need not
  // land on a keyframe, at the cost of re-encoding the slivers outside the
  // nearest ones — never using the named profile's own codec, which the
  // server always matches to the source file instead (see
  // internal/smartcut's own doc comment). profileId is required whenever
  // smart is true (the server 400s outright, before starting the job,
  // otherwise); quality/audioBitrate optionally override that profile's
  // own stored defaults for this run only — the video cutter no longer
  // exposes a profile picker (real-device finding: the profile's own
  // codec never applied, so showing one read as a choice that didn't
  // describe what would happen) and instead always passes both, see
  // videocut.tsx's own SMART_CUT_QUALITY/SMART_CUT_AUDIO_BITRATE.
  cutFile: (
    id: string,
    patch: {
      start: number;
      end: number;
      saveAsNew?: boolean;
      smart?: boolean;
      profileId?: string;
      // The literal wire level a smart cut overrides with — Smart Cut's
      // own contract, decoupled from EncodingProfile (which no longer has
      // a "quality" field at all since the encode UI overhaul retired the
      // enum from the Profile CRUD/apply path; this endpoint's own wire
      // shape did not change, so it keeps the three literal levels
      // directly rather than borrowing a type that no longer exists).
      quality?: "" | "low" | "medium" | "high";
      audioBitrate?: EncodingProfile["audio_bitrate"];
    },
  ) =>
    post<CutJob>(`/api/files/${id}/cut`, {
      start: patch.start,
      end: patch.end,
      save_as_new: patch.saveAsNew || undefined,
      smart: patch.smart || undefined,
      profile_id: patch.smart ? patch.profileId : undefined,
      quality: patch.smart ? patch.quality : undefined,
      audio_bitrate: patch.smart ? patch.audioBitrate : undefined,
    }),
  // cutStatus reports a file's current or most recent cut, for progress
  // polling. Answers even for a file never cut in this process (an idle
  // job), so a poller never has to special-case the likeliest response —
  // same posture as transcribeStatus.
  cutStatus: (id: string) => request<CutJob>(`/api/files/${id}/cut`),
  // updateFile writes edited descriptive tags (+ rating) back into the
  // media file and returns the refreshed record. Each field is optional;
  // an empty string clears the tag, rating 0 clears the rating.
  updateFile: (
    id: string,
    patch: {
      title?: string;
      artist?: string;
      album?: string;
      album_artist?: string;
      genre?: string;
      comment?: string;
      date?: string;
      track?: string;
      rating?: number;
      keywords?: string[];
      // gps is the capture location as "latitude, longitude" in decimal
      // degrees — see src/geo.ts, which is the only place that order is
      // interpreted. Empty clears it. Photos and video; the server rejects it
      // for audio with a 400 rather than dropping it silently.
      gps?: string;
    }
  ) => post<MediaFile>(`/api/files/${id}`, patch, "PATCH"),
  // batchSummary returns each bulk field's shared/mixed value for a
  // selection, so the bulk-edit form can pre-populate.
  batchSummary: (selector: Selector) =>
    post<BatchSummary>("/api/files/batch/summary", { selector }),
  // batchUpdate writes the patch (only the given fields) into every file
  // in the selection and returns per-file outcomes.
  batchUpdate: (selector: Selector, patch: BulkPatch, keywordMode?: KeywordMode) =>
    post<BatchResult>("/api/files/batch", { selector, patch, keyword_mode: keywordMode }),
  // organizeSummary previews where each selected file would move under its
  // library's structure template (no filesystem change).
  organizeSummary: (selector: Selector) =>
    post<OrganizeSummary>("/api/files/organize/summary", { selector }),
  // organize moves every "planned" file into its target path and updates
  // the stored path, returning per-file outcomes.
  organize: (selector: Selector) =>
    post<OrganizeResult>("/api/files/organize", { selector }),
  // moveSummary previews where each selected file would land under an
  // explicit destination directory (no filesystem change).
  moveSummary: (selector: Selector, opts: MoveOptions) =>
    post<MoveSummary>("/api/files/move/summary", { selector, ...moveBody(opts) }),
  // move relocates every "planned" file into the destination, preserving
  // record ids, and returns per-file outcomes.
  move: (selector: Selector, opts: MoveOptions) =>
    post<MoveResult>("/api/files/move", { selector, ...moveBody(opts) }),
  // setDateSummary previews the date each selected file would get from its
  // own modification time (no filesystem change).
  setDateSummary: (selector: Selector) =>
    post<SetDateSummary>("/api/files/setdate/summary", { selector }),
  // setDate writes the mtime-derived date into every "planned" file and
  // updates the stored date, returning per-file outcomes.
  setDate: (selector: Selector) =>
    post<SetDateResult>("/api/files/setdate", { selector }),
  // refreshSummary previews which selected files can be re-read from disk
  // (no filesystem change).
  refreshSummary: (selector: Selector) =>
    post<RefreshSummary>("/api/files/refresh/summary", { selector }),
  // refresh re-extracts every "planned" file's metadata directly from
  // disk, returning per-file outcomes. For the case a scan's own witness
  // cannot help with: the file was manually replaced or repaired with its
  // mtime and size preserved.
  refresh: (selector: Selector) =>
    post<RefreshResult>("/api/files/refresh", { selector }),
  // validateSummary previews which selected files can be validated — the
  // same plan as refreshSummary (which files can be touched at all).
  validateSummary: (selector: Selector) =>
    post<RefreshSummary>("/api/files/validate/summary", { selector }),
  // validate re-reads the selected files whose content changed and checks
  // the rest for truncation — "Check files for damage" for a selection.
  validate: (selector: Selector) =>
    post<ValidateResult>("/api/files/validate", { selector }),
  // restoreMetadata writes the tags (and chapters, when the length still
  // matches) the index holds for a file back into it, then returns the
  // re-read record.
  restoreMetadata: (id: string) =>
    post<RestoreMetaResult>(`/api/files/${id}/restore-metadata`, {}),
  // repairIssues lists what "Repair file…" would fix in the file right now;
  // repairFile fixes it (on a copy renamed over the original, never a
  // re-encode) and returns the re-read record.
  repairIssues: (id: string) =>
    request<{ issues: RepairIssue[] }>(`/api/files/${id}/repair`),
  repairFile: (id: string) => post<RepairResult>(`/api/files/${id}/repair`, {}),
  // movConvertSummary previews which selected .mov files would convert to
  // .mp4 (no filesystem change) — including probing each candidate's
  // codecs, since the server's policy can refuse audio it would
  // otherwise have to re-encode.
  movConvertSummary: (selector: Selector) =>
    post<MovConvertSummary>("/api/files/movconvert/summary", { selector }),
  // movConvert remuxes every "planned" .mov file to .mp4 — video and
  // audio stream-copied, never re-encoded — returning per-file outcomes.
  // The record id is preserved; the original is retired to trash.
  movConvert: (selector: Selector) =>
    post<MovConvertResult>("/api/files/movconvert", { selector }),
  // deleteSummary previews which selected files can be deleted and how
  // many bytes the trash would hold (no filesystem change).
  deleteSummary: (selector: Selector) =>
    post<DeleteSummary>("/api/files/delete/summary", { selector }),
  // deleteFiles moves every "planned" file to its library trash and purges
  // its record. permanent unlinks instead; it is not exposed in the UI yet.
  deleteFiles: (selector: Selector, permanent = false) =>
    post<DeleteResult>("/api/files/delete", { selector, permanent }),
  // convertSummary previews what each selected photo would convert to (no
  // filesystem change), and reports which encoder the server has.
  convertSummary: (selector: Selector, format: PhotoFormat) =>
    post<ConvertSummary>("/api/files/convert/summary", { selector, format }),
  // convert starts the pass and returns the job — it does NOT wait for it.
  // A RAW develop is seconds per file, so the outcome arrives through
  // convertStatus polling.
  convert: (selector: Selector, format: PhotoFormat, quality?: number) =>
    post<ConvertJob>("/api/files/convert", { selector, format, quality }),
  // convertStatus reports the current or most recent conversion. There is
  // one pass server-wide, so it takes no id.
  convertStatus: () => request<ConvertJob>("/api/files/convert"),
  // transcribe starts a speech-to-text pass on one file, detached — it does
  // NOT wait for it. The slot is server-wide (one transcription at a time),
  // so a busy response names whichever file is already running.
  transcribe: (id: string) =>
    post<TranscribeJob>(`/api/files/${id}/transcribe`, {}),
  // transcribeStatus reports the file's current or most recent
  // transcription, for progress polling. Answers even for a file never
  // transcribed in this process (an idle job), so a poller never has to
  // special-case the likeliest response.
  transcribeStatus: (id: string) =>
    request<TranscribeJob>(`/api/files/${id}/transcribe`),
  // transcribeCancel stops an in-flight transcription, or clears a finished
  // job's recorded error when nothing is running. Either way the file
  // itself is untouched — the mux only renames into place after it
  // succeeds.
  transcribeCancel: (id: string) =>
    request<TranscribeJob>(`/api/files/${id}/transcribe`, { method: "DELETE" }),
  // transcribeBatchSummary previews which selected files would be
  // transcribed (no filesystem change), and reports whether this server
  // can transcribe at all.
  transcribeBatchSummary: (selector: Selector) =>
    post<TranscribeBatchSummary>("/api/files/transcribe/summary", { selector }),
  // transcribeBatch starts a serial pass over every "planned" file and
  // returns the job — it does NOT wait for it. Runs at a lower priority
  // than the single-file action (internal/nice.BatchLevel), so the two
  // may be in flight at once; poll transcribeBatchStatus for progress.
  transcribeBatch: (selector: Selector) =>
    post<TranscribeBatchJob>("/api/files/transcribe", { selector }),
  // transcribeBatchStatus reports the current or most recent batch pass.
  // There is one pass server-wide, so it takes no id.
  transcribeBatchStatus: () => request<TranscribeBatchJob>("/api/files/transcribe"),
  // transcribeBatchCancel stops an in-flight pass. Files already
  // transcribed stay transcribed; only files not yet reached are affected.
  transcribeBatchCancel: () =>
    request<TranscribeBatchJob>("/api/files/transcribe", { method: "DELETE" }),
  // renameFile renames one file in place (basename only, same directory),
  // preserving its record id. Strict single-file, like deleteFile: real
  // status codes, and it returns the refreshed record so the UI updates
  // live without a scan.
  renameFile: (id: string, name: string) =>
    post<MediaFile>(`/api/files/${id}/rename`, { name }),
  // deleteFile removes one file, reporting real status codes rather than a
  // per-file tally.
  deleteFile: (id: string, permanent = false) =>
    request<{ ok: boolean; trashed?: string }>(
      `/api/files/${id}${permanent ? "?permanent=1" : ""}`,
      { method: "DELETE" }
    ),
  // fileRaw returns the full stored MongoDB document (every persisted
  // field), not the curated MediaFile projection.
  fileRaw: (id: string, version: string) =>
    request<Record<string, unknown>>(`/api/files/${id}/raw?v=${encodeURIComponent(version)}`),
  // rotateFile turns a photo or video by its orientation flag, in degrees clockwise
  // and relative to how it shows now. ⚠️ Not idempotent: never retry it; a
  // caller that does not know the outcome re-reads the record instead.
  rotateFile: (id: string, rotate: 90 | -90) =>
    post<{ file: MediaFile; notes: string[] }>(`/api/files/${id}/transform`, { rotate }),
  // streamURL is the file's own bytes: what a player plays. A player takes
  // it once for the file it mounted on (player.tsx, popup.tsx), so that a
  // rating changing the version does not restart playback.
  streamURL: (id: string, version: string) =>
    `/api/files/${id}/stream?v=${encodeURIComponent(version)}`,
  // hlsURL is the transcode fallback's media playlist, used only after
  // direct play has already failed for this file in this browser (see
  // hlsfallback.ts). Fetching it starts no work on the server — the
  // playlist is computed from the indexed duration — so it is safe to ask
  // for the moment a failure is detected. Segment URIs inside it are
  // relative, so this URL is the only one a player needs.
  hlsURL: (id: string) => `/api/files/${id}/hls/index.m3u8`,
  // thumbURL points at the cached preview. version is mediaVersion(file),
  // carried only as a `v=` cache-busting token — the server never reads it
  // — so that a write to the file (a new thumbnail, a rotation) changes the
  // URL and the browser's HTTP cache can't keep serving yesterday's
  // picture. Always pass the freshest record you have; a stale version
  // defeats the point. Optional t seeks a video frame;
  // optional w requests a smaller cached max-edge (allow-listed server-side:
  // 160/320/480/640) so grid views download only the pixels they show.
  thumbURL: (id: string, version: string, t?: number, w?: number) => {
    const q = new URLSearchParams();
    q.set("v", version);
    if (t !== undefined) q.set("t", String(t));
    if (w !== undefined) q.set("w", String(w));
    return `/api/files/${id}/thumb?${q.toString()}`;
  },
  // previewURL points at one frame of the grid hover-preview slideshow
  // (video hover preview stage 2/4): GET /files/{id}/preview/{n}. n is the
  // zero-based index into the library's server-computed offset ladder — no
  // client (this one, Mac, or iOS) computes offsets or a frame count of its
  // own, it only requests 0..frameCount-1 and treats a 404 as "no such
  // frame; hold the current one", which also covers the feature being off
  // for this file's library or its duration being unknown. version is the
  // same v= cache-busting token thumbURL uses, for the same reason.
  previewURL: (id: string, version: string, n: number) => {
    const q = new URLSearchParams();
    q.set("v", version);
    return `/api/files/${id}/preview/${n}?${q.toString()}`;
  },
  // thumbnailPreviewURL renders the exact frame a pick would embed — the
  // read-only counterpart to updateThumbnail, plugged straight into an
  // <img src>. No cache-busting token: the response is Cache-Control:
  // no-store, so there is nothing to bust — every request names its own
  // exact time+crop and is never meant to be reused. crop omitted means
  // the full frame, the same wire shape updateThumbnail's body uses.
  thumbnailPreviewURL: (id: string, time: number, crop?: ThumbnailCrop) => {
    const q = new URLSearchParams();
    q.set("t", String(time));
    if (crop) {
      q.set("x", String(crop.x));
      q.set("y", String(crop.y));
      q.set("w", String(crop.w));
      q.set("h", String(crop.h));
    }
    return `/api/files/${id}/thumbnail/preview?${q.toString()}`;
  },
  // viewURL is the photo/poster render the detail page displays. version is
  // the cache-busting token described on thumbURL above. Optional w picks a larger cached max-edge (allow-listed
  // server-side: 2048/2560/3840); pick it with viewTier(), not by hand.
  viewURL: (id: string, version: string, w?: number) => {
    const q = new URLSearchParams();
    q.set("v", version);
    if (w !== undefined) q.set("w", String(w));
    return `/api/files/${id}/view?${q.toString()}`;
  },
  // fullURL is the largest displayable rendering of a photo, capped at 6000px
  // on the long edge: the original bytes when the browser can decode them, a
  // server render for HEIC/RAW or anything past the cap. It backs the viewer's
  // Inspect action and is never fetched as a side effect of zooming.
  //
  // version is the same v= cache-busting token thumbURL/viewURL use, for the
  // same reason — found missing here specifically (this endpoint's own
  // response sets an Etag + a day-long max-age, and a browser does not even
  // revalidate against that Etag until the freshness window lapses, so a
  // photo replaced in place — a HEIC-to-JPEG conversion, say — could serve
  // the old bytes for up to a day with no v= to force a new URL). Always
  // pass the freshest record's version; a stale one defeats the point the
  // same way it would for thumbURL.
  fullURL: (id: string, version: string) =>
    `/api/files/${id}/full?v=${encodeURIComponent(version)}`,
  // downloadURL saves the raw file as-is (attachment disposition, original
  // name). Same endpoint as streamURL — ?download=1 only flips inline→save.
  downloadURL: (id: string, version: string) =>
    `/api/files/${id}/stream?download=1&v=${encodeURIComponent(version)}`,
  // jpegURL downloads a full-resolution JPEG conversion of a HEIC/HEIF photo.
  jpegURL: (id: string, version: string) =>
    `/api/files/${id}/jpeg?v=${encodeURIComponent(version)}`,
  // subtitlesURL extracts one subtitle track: format "vtt" (default) for
  // a player <track src>, "srt" for a human-readable download. track
  // omitted lets the server pick (prefers the track it wrote itself,
  // else the first one) — see SubtitleTrack.index for what a specific
  // value means.
  subtitlesURL: (
    id: string,
    track?: number,
    format: "vtt" | "srt" = "vtt",
    download?: boolean
  ) => {
    const qs = new URLSearchParams({ format });
    if (track !== undefined) qs.set("track", String(track));
    if (download) qs.set("download", "1");
    return `/api/files/${id}/subtitles?${qs}`;
  },
  // fetchSubtitleText fetches a track's SRT as plain text — what the
  // subtitle editor parses client-side to seed its rows and its raw-SRT
  // view (the item's own decision: "the server never grows an SRT
  // parser — it only renders one"). Not request()/post(), since the
  // response body is text/plain, not JSON; a non-2xx still carries the
  // usual {"error": …} body, so that part is read the same way.
  fetchSubtitleText: async (id: string, track?: number): Promise<string> => {
    const res = await fetch(api.subtitlesURL(id, track, "srt"));
    if (res.status === 401) throw new Unauthorized();
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error ?? res.statusText);
    }
    return res.text();
  },

  // ---- collections ----
  // collections lists every collection the caller can see. Plain (no
  // args) is the sidebar's cheap call — no size, no kind breakdown, since
  // it renders every visible collection on every page. withSize/withKinds
  // opt into a live count/size/kind-breakdown per collection (one extra
  // query each, server-side) for the management page, which is the one
  // place that cost is worth paying.
  collections: (opts?: { withSize?: boolean; withKinds?: boolean }) => {
    const qs = new URLSearchParams();
    if (opts?.withSize) qs.set("with_size", "1");
    if (opts?.withKinds) qs.set("with_kinds", "1");
    const s = qs.toString();
    return request<Collection[]>(`/api/collections${s ? `?${s}` : ""}`);
  },
  collection: (id: string) => request<Collection>(`/api/collections/${id}`),
  collectionLayout: () =>
    request<{ entries: LayoutEntry[] }>("/api/users/me/collection-layout").then((r) => r.entries),
  setCollectionLayout: (entries: LayoutEntry[]) =>
    post<{ entries: LayoutEntry[] }>("/api/users/me/collection-layout", { entries }, "PUT").then(
      (r) => r.entries
    ),
  createCollection: (body: {
    name: string;
    type: string;
    membership?: "static" | "dynamic";
    query?: string;
    ordered?: boolean;
    description?: string;
    sync_max_bitrate?: string;
    sync_transcode_video?: string;
    default_view?: string;
    columns?: string[];
    volume_leveling_level?: VolumeLevelingLevel;
  }) => post<Collection>("/api/collections", body),
  // query is editable where type and membership are not — changing the
  // criteria is the point of a saved search.
  updateCollection: (
    id: string,
    patch: {
      name?: string;
      query?: string;
      ordered?: boolean;
      description?: string;
      sync_max_bitrate?: string;
      sync_transcode_video?: string;
      default_view?: string;
      columns?: string[];
      volume_leveling_level?: VolumeLevelingLevel;
    }
  ) => post<Collection>(`/api/collections/${id}`, patch, "PATCH"),
  deleteCollection: (id: string) =>
    request<{ ok: boolean }>(`/api/collections/${id}`, { method: "DELETE" }),
  // freezeCollection converts a dynamic collection (a saved search) to
  // static, in place: the query is resolved once and written as ordered
  // membership. One-way — there is no un-freeze.
  freezeCollection: (id: string) => post<Collection>(`/api/collections/${id}/freeze`, {}),
  // exportCollectionURL points at the collection's JSON export — a
  // standalone, human-readable file (header block + ordered member list),
  // not the /search envelope collectionItems returns. Same download
  // convention as downloadURL: the server marks the response as an
  // attachment, so a plain navigation saves the file rather than trying to
  // render JSON in the tab.
  exportCollectionURL: (id: string) => `/api/collections/${id}/export`,
  // downloadSummary says what the ZIP would hold; ask it before submitting
  // the form downloadZipURL names, which cannot show an error. The selector
  // goes in a form body (field "selector", JSON), since a long list of ids
  // does not fit in a URL. There is no download of "everything": select first.
  downloadSummary: (selector: Selector) =>
    request<DownloadSummary>("/api/files/download/summary", {
      method: "POST",
      body: new URLSearchParams({ selector: JSON.stringify(selector) }),
    }),
  downloadZipURL: "/api/files/download",
  // collectionItems returns every member file in the /search envelope,
  // unpaginated, in membership order. Passing a seed switches it to the
  // same seeded random order /api/search uses — which deliberately
  // overrides an ordered collection's own order.
  collectionItems: (id: string, seed?: string) => {
    const qs = new URLSearchParams();
    if (seed) {
      qs.set("sort", "random");
      qs.set("seed", seed);
    }
    const s = qs.toString();
    return request<SearchResponse>(`/api/collections/${id}/items${s ? `?${s}` : ""}`);
  },
  // addCollectionItems appends file ids and returns the refreshed collection.
  addCollectionItems: (id: string, fileIds: string[]) =>
    post<Collection>(`/api/collections/${id}/items`, { file_ids: fileIds }),
  removeCollectionItem: (id: string, fileId: string) =>
    request<{ ok: boolean }>(`/api/collections/${id}/items/${fileId}`, {
      method: "DELETE",
    }),
  reorderCollection: (id: string, order: string[]) =>
    post<{ ok: boolean }>(`/api/collections/${id}/items`, { order }, "PATCH"),
  collectionShares: (id: string) =>
    request<CollectionShare[]>(`/api/collections/${id}/shares`),
  setCollectionShare: (id: string, userId: string, role: string) =>
    post<CollectionShare>(`/api/collections/${id}/shares/${userId}`, { role }, "PUT"),
  removeCollectionShare: (id: string, userId: string) =>
    request<{ ok: boolean }>(`/api/collections/${id}/shares/${userId}`, {
      method: "DELETE",
    }),
  // matchCollectionImport is the read-only half of importing a collection
  // exported by exportCollectionURL (this server or another): given the
  // parsed export doc, it reports which file on this server each item
  // resolves to, writing nothing — no collection, no membership. Creating
  // the collection and populating it are createCollection +
  // addCollectionItems, called by the caller itself with the resolved
  // ids (in the export's own order) once a person has reviewed the
  // report.
  matchCollectionImport: (doc: CollectionExportDoc) =>
    post<ImportMatchResult>("/api/collections/import/match", doc),
  userDirectory: () => request<UserDirEntry[]>("/api/users/directory"),
};

// VIEW_TIERS mirrors the server's viewSizes allow-list; FULL_MAX_EDGE mirrors
// its fullMaxEdge ceiling. Both are duplicated deliberately — the client has
// to know what it will receive to label the Inspect button honestly, and a
// round-trip to ask would defeat the point of a button that says what it costs.
const VIEW_TIERS = [2048, 2560, 3840];
export const FULL_MAX_EDGE = 6000;

// mediaVersion is the cache-busting token for every URL that serves a
// file's bytes or a picture made from them. The content signature, because
// a write can leave the size as it was (a rotation changes one tag value);
// the size where no signature has been recorded yet.
export function mediaVersion(file: Pick<MediaFile, "csig" | "size">): string {
  return file.csig || String(file.size);
}

// viewTier picks the render tier for this display: the smallest one that still
// covers the screen's longest edge in device pixels. It reads the *screen*, not
// the window, because fullscreen is one keypress away and re-fetching on the
// way into it would both cost a round-trip and change the natural size the
// viewer's whole geometry is expressed in.
export function viewTier(): number {
  const px =
    Math.max(window.screen.width, window.screen.height) *
    (window.devicePixelRatio || 1);
  return VIEW_TIERS.find((t) => t >= px) ?? VIEW_TIERS[VIEW_TIERS.length - 1];
}

// inspectGain describes what Inspect would deliver for a photo already shown
// at loadedLongEdge, or undefined when it would not be worth the fetch. The
// 1.2 threshold is what keeps the button off a 12 MP phone photo already
// rendered at the 3840 tier, where the honest answer is "there is nothing more
// to see". Dimensions come from exiftool pre-rotation, so only the long edge
// and the pixel count are meaningful — never which side is which.
export function inspectGain(
  file: MediaFile,
  loadedLongEdge: number
): { longEdge: number; megapixels: number; capped: boolean } | undefined {
  if (!file.width || !file.height || !loadedLongEdge) return undefined;
  const origLong = Math.max(file.width, file.height);
  const longEdge = Math.min(origLong, FULL_MAX_EDGE);
  if (longEdge <= loadedLongEdge * 1.2) return undefined;
  const scale = longEdge / origLong;
  const mp = (file.width * scale * (file.height * scale)) / 1e6;
  return {
    longEdge,
    megapixels: Math.round(mp * 10) / 10,
    capped: origLong > FULL_MAX_EDGE,
  };
}

export function formatSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = bytes;
  let i = -1;
  do {
    v /= 1024;
    i++;
  } while (v >= 1024 && i < units.length - 1);
  return `${v.toFixed(1)} ${units[i]}`;
}

export function formatDuration(seconds?: number): string {
  if (!seconds) return "";
  const s = Math.round(seconds);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  const mm = h > 0 ? String(m).padStart(2, "0") : String(m);
  return `${h > 0 ? h + ":" : ""}${mm}:${String(sec).padStart(2, "0")}`;
}

// formatSpan renders how long something took, to two units: "2h 14m",
// "3m 5s", "12s". For elapsed work, not media positions (formatDuration).
export function formatSpan(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s % 60}s`;
  return `${s}s`;
}

// formatBitrate renders a bits/sec value in the compact kbps form used
// by the audio list column (e.g. 128000 -> "128k"); "–" when unknown.
export function formatBitrate(bps?: number): string {
  if (!bps) return "–";
  return `${Math.round(bps / 1000)}k`;
}

// chapterTime formats a chapter offset as m:ss / h:mm:ss. Unlike
// formatDuration (which returns "" for 0), it always renders, so a first
// chapter at 0 shows "0:00". Shared by the detail player and the chapter
// editor.
export function chapterTime(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = String(s % 60).padStart(2, "0");
  const mm = h > 0 ? String(m).padStart(2, "0") : String(m);
  return `${h > 0 ? h + ":" : ""}${mm}:${sec}`;
}

// preciseTime formats an offset as m:ss.mmm, for the chapter editor.
//
// Chapter marks are stored to the millisecond — internal/chapterwrite
// writes START in a 1/1000s timebase — but chapterTime rounds to whole
// seconds, so the editor would otherwise show two marks 400ms apart as
// the same time, and stepping by a second would land somewhere the
// display could not distinguish. Three decimals is exactly what gets
// written, so what you read is what is stored.
export function preciseTime(seconds: number): string {
  // Truncate the whole value to milliseconds first, exactly as the
  // server does (`int64(start * 1000)`), rather than formatting the
  // fractional part separately: binary floats make 90.29 * 1000 land at
  // 90289.99…, so splitting first would show .290 where .289 is written.
  const ms = Math.floor(Math.max(0, seconds) * 1000);
  return `${chapterTime(Math.floor(ms / 1000))}.${String(ms % 1000).padStart(3, "0")}`;
}

// parseClock reads a typed time, the inverse of preciseTime: "ss[.mmm]",
// "m:ss[.mmm]" or "h:mm:ss[.mmm]" (the editors' Go to field). Fields after
// the first must be under 60; anything else, including a negative or empty
// value, is null. Callers clamp the result to the file's duration.
export function parseClock(raw: string): number | null {
  const m = /^(?:(?:(\d+):)?(\d+):)?(\d+(?:\.\d+)?)$/.exec(raw.trim());
  if (!m) return null;
  const [, h, min, sec] = m;
  const s = Number(sec);
  if (min !== undefined && (s >= 60 || (h !== undefined && Number(min) >= 60))) return null;
  return Number(h ?? 0) * 3600 + Number(min ?? 0) * 60 + s;
}

// formatElapsed renders a unix-seconds timestamp as "5 minutes ago" — the
// Job Queue page's "started 5 minutes ago" reading. Every other timestamp
// in the dashboard is the absolute new Date(unix * 1000).toLocaleString()
// idiom; this is a second, deliberately new time convention rather than a
// replacement for that one (finding 12,
// TC-0132).
export function formatElapsed(unixSeconds: number): string {
  const s = Math.max(0, Math.floor(Date.now() / 1000) - unixSeconds);
  if (s < 60) return "just now";
  const m = Math.floor(s / 60);
  if (m < 60) return `${m} minute${m === 1 ? "" : "s"} ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h} hour${h === 1 ? "" : "s"} ago`;
  const d = Math.floor(h / 24);
  return `${d} day${d === 1 ? "" : "s"} ago`;
}

// prettyLabel turns "album_artist" into "Album Artist".
export function prettyLabel(field: string): string {
  return field
    .split("_")
    .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
    .join(" ");
}
