// Package config defines the tidecomb library model and its
// validation. Library definitions live in the SQLite store (there is no
// config file); this package owns the Library type, the per-type
// defaults, the validation rules shared by the CLI and the server, and
// the resolution of the database file path.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/layout"
	"github.com/tidecomb/tidecomb-server/internal/schedule"
	"github.com/tidecomb/tidecomb-server/internal/staging"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// DBPathEnvVar overrides the database file path when set.
const DBPathEnvVar = "TIDECOMB_DB_PATH"

const (
	appDirName = "tidecomb"
	dbFileName = "index.db"
)

// MaxIDLen bounds a library id so ids stay short and path-safe.
const MaxIDLen = 40

// MediaType enumerates supported library media types.
type MediaType string

const (
	MediaTypeVideo MediaType = "video"
	MediaTypePhoto MediaType = "photo"
	MediaTypeAudio MediaType = "audio"
	// MediaTypeMixed is a library that may hold files of any kind. It is
	// not a fourth kind a file can be: each file still indexes as video,
	// photo, or audio (derived from its extension), and every per-file
	// behavior switches on that. See KindsFor.
	MediaTypeMixed MediaType = "mixed"
)

// Library defines one media library.
type Library struct {
	// ID is the stable key referenced by the database and CLI arguments.
	ID string `json:"id"`
	// Name is the display name; defaults to ID.
	Name string `json:"name"`
	// Path is the absolute base path of the library.
	Path string `json:"path"`
	// Type is the library type: "video", "photo", "audio", or "mixed"
	// ("photos"/"music" accepted as aliases). It bounds which files are
	// indexed and supplies the dashboard defaults; a file's own kind is
	// derived from its extension (see KindsFor).
	Type MediaType `json:"type"`
	// Structure is the destination-path template for new files added to
	// this library: a slash-separated layout of {token} segments
	// rendered from a file's metadata by internal/layout (e.g.
	// "{genre}/{rating}/{artist} - {title}"). A token may carry quoted
	// conditional affixes that appear only when it has a value —
	// {track" - "} drops the number and separator for an untracked file
	// (kid3-style). Empty = no managed layout.
	Structure string `json:"structure"`
	// UploadPlacement decides where an uploaded file lands inside this
	// library: "structure" (empty means the same) renders Structure and
	// falls back to the inbox for a file whose metadata cannot fill the
	// template; "inbox" always uses the inbox. A client that genuinely
	// knows its destination — the dashboard, with a folder tree in front
	// of the user — overrides both per upload session.
	//
	// The fallback exists because a camera roll is not uniformly tagged.
	// Rendering {year}/{month"/"}{filename} for a screenshot with no EXIF
	// date yields "Unknown Year/", so an untagged import sprays Unknown
	// directories through the tree; one inbox is a place you can browse,
	// fix metadata in, and then organize out of.
	//
	// This field governs upload sessions only. Organize ignores the
	// "inbox" mode and always tries Structure (falling back to the inbox
	// only when the file's own metadata can't fill it or there is no
	// Structure) — otherwise "inbox, always" would make organize a
	// permanent no-op for the library, which contradicts the workflow the
	// setting is for.
	UploadPlacement string `json:"upload_placement,omitempty"`
	// InboxPath is the library-relative directory that placement falls
	// back to, and that organize moves a file to when its metadata cannot
	// fill Structure. Empty = DefaultInboxDir.
	//
	// It is deliberately *not* dot-prefixed: unlike .tc-staging (bytes in
	// flight, which the scan walk must never see) the inbox holds real,
	// finished files that have to be indexed, browsable and editable.
	InboxPath string `json:"inbox_path,omitempty"`
	// Columns is the ordered list of list-view column keys shown for this
	// library in the dashboard (table types only). Empty = fall back to
	// DefaultColumns for the type. Validated against ValidColumnKeys.
	Columns []string `json:"columns,omitempty"`
	// DefaultView is the layout the dashboard opens this library in:
	// "list", "table" or "grid". Empty = fall back to DefaultViewFor the
	// type. Validated against ValidViews. A viewer's manual toggle is
	// remembered client-side and overrides this default.
	DefaultView string `json:"default_view,omitempty"`
	// DefaultSort is the list-view column the dashboard sorts this library
	// by when the viewer has not chosen an explicit sort. Empty = the type's
	// default (EffectiveSort), newest first; to list alphabetically, set it
	// to "path" explicitly. It must be a *sortable*
	// column (see sortableColumns) that applies to the library's type. It
	// need not be one of the displayed Columns. Validated in ValidateLibrary.
	DefaultSort string `json:"default_sort,omitempty"`
	// DefaultSortDir is the direction DefaultSort orders in: "asc" or
	// "desc". Empty = ascending. Ignored when DefaultSort is empty.
	DefaultSortDir string `json:"default_sort_dir,omitempty"`
	// ConvertQuality is the audio re-encode preset used by `tidecomb convert`
	// ("low", "medium", "high"; empty = medium). It applies to an audio
	// stream that has to be re-encoded: one the MP4 container cannot carry
	// beside a converted video, or the whole of a legacy audio file being
	// converted to .m4a. Audio that stream-copies is untouched either way,
	// and video is never re-encoded, so there is deliberately no video
	// quality setting. Only valid for types conversion applies to (see
	// TypeCanConvert).
	ConvertQuality string `json:"convert_quality,omitempty"`
	// Diagnostics controls whether scans record per-file problems for this
	// library: "errors" keeps them, "off" keeps none and hides the history.
	// Empty = the default, which is "errors".
	//
	// A recorded event holds a path, a file id and a tool's error text —
	// nothing the files table does not already hold about the same file —
	// so the default is on. The switch exists because a library owner may
	// still not want a scan's findings retained, and turning it off both
	// stops new writes and offers to purge what is there.
	Diagnostics string `json:"diagnostics,omitempty"`
	// UsageStats is "off" to keep no daily totals for this library. Empty
	// means the default, which is to keep them — they are what the dashboard
	// graphs, and they never leave this server.
	UsageStats string `json:"usage_stats,omitempty"`
	// FolderBrowsing is "off" to hide this library's directory tree from
	// browsing clients (dashboard sidebar, Apple's folder rows) entirely.
	// Empty means the default, which is on.
	//
	// A library laid out with field filters that already cover it —
	// artist/album/genre in a Plex-style music tree — gets nothing from
	// folder browsing that filtering doesn't already do faster, and a large
	// one pays for the tree in scroll length every time: a 70k-file, 1,400
	// root-directory music library renders all 1,400 rows in the dashboard
	// sidebar with no windowing. Off by library, not globally, because a
	// video or photo library with a handful of top-level folders still
	// benefits from browsing them.
	FolderBrowsing string `json:"folder_browsing,omitempty"`
	// BackfillDate overrides the global backfill_date_from_mtime setting
	// for this library: "" follows the global default, "always"/"never"
	// force it on/off regardless. Resolved per file kind, not by this
	// library's Type — see dateset.ShouldBackfill.
	BackfillDate string `json:"backfill_date,omitempty"`
	// ScanSchedule is how often the background scheduler scans this
	// library: "off", "daily" or "weekly". Empty = the default, which is
	// weekly. A scheduled scan is always the cheap tier (stat-witness
	// drift); "verify" and "all" re-read file content and stay deliberate
	// user actions.
	ScanSchedule string `json:"scan_schedule,omitempty"`
	// LogSchedule is how often the scheduler applies LogMaxAge and
	// LogMaxEntries to this library's recorded scan diagnostics: "off",
	// "daily", "weekly" or "monthly". Empty = the default, which is weekly.
	//
	// Retention used to happen only at the end of a scan, so a library
	// nobody scanned kept its events forever.
	LogSchedule string `json:"log_schedule,omitempty"`
	// LogMaxAge is how many days of scan diagnostics to keep. 0 = the
	// default (DefaultLogMaxAgeDays). Negative is rejected.
	LogMaxAge int `json:"log_max_age,omitempty"`
	// LogMaxEntries caps how many diagnostics rows a library keeps,
	// newest first. 0 = the default (DefaultLogMaxEntries).
	LogMaxEntries int `json:"log_max_entries,omitempty"`
	// ThumbTime is how many seconds into a video its thumbnail is grabbed
	// from, skipping past fade-ins/title cards. 0 = the default
	// (DefaultThumbTimeSeconds). Negative is rejected. See ThumbSeekSeconds.
	ThumbTime float64 `json:"thumb_time,omitempty"`
	// EmbedDefaultThumbnail opts this library into a scan-time write: a
	// video with no embedded cover-art stream at all gets one, captured at
	// ThumbSeekSeconds and written into the file itself (see
	// internal/thumbembed). Off by default — a scan must never rewrite a
	// user's media file without this being turned on explicitly. Reading a
	// thumbnail (an existing embedded cover, or the dynamic fallback) never
	// depends on this setting; it only gates the write.
	EmbedDefaultThumbnail bool `json:"embed_default_thumbnail,omitempty"`
	// HoverPreview turns on the hover-preview slideshow (mouse hover on web
	// and Mac, long-press on iPad/iPhone): a few frames sampled across a
	// video, cycled in place of the static poster. Unlike every other bool
	// on this struct, its built-in default is *on* — a new video/mixed
	// library gets it without discovering a settings page — so this field
	// holds the resolved value directly rather than "0 means built-in";
	// see HoverPreviewEnabled, which additionally forces it off for a
	// library that cannot hold video at all (photo, audio).
	HoverPreview bool `json:"hover_preview"`
	// HoverPreviewFrames is how many frames a hover-preview set holds. 0 =
	// the default (DefaultHoverPreviewFrames); else 2..10. See
	// HoverPreviewFrameCount.
	HoverPreviewFrames int `json:"hover_preview_frames,omitempty"`
	// HoverPreviewWidth is the pixel width hover-preview frames are
	// rendered at, in the cache key alongside the file — changing it
	// orphans the old set. 0 = the default (DefaultHoverPreviewWidth);
	// else one of HoverPreviewWidths. See HoverPreviewFrameWidth.
	HoverPreviewWidth int `json:"hover_preview_width,omitempty"`
	// HoverPreviewIntervalMS is the slideshow's per-frame interval, in
	// milliseconds. 0 = the default (DefaultHoverPreviewIntervalMS); else
	// 200..5000. Presentational only, but library-level so the feature
	// looks the same on every client. See HoverPreviewInterval.
	HoverPreviewIntervalMS int `json:"hover_preview_interval_ms,omitempty"`
	// ChapterThumbnails shows a picture beside each chapter in a client's
	// Chapters tab. On by default, so like HoverPreview it holds the value
	// itself. Clients build the pictures from the ordinary /thumb route, so
	// no route enforces this: API responses must report
	// ChapterThumbnailsEnabled, not this stored flag.
	ChapterThumbnails bool `json:"chapter_thumbnails"`
	// ChapterThumbnailOffset is how many whole seconds after a chapter's
	// start its picture is taken, to get past black frames and fades. Unlike
	// the settings above, 0 is a real value (the chapter's first frame) and
	// not "use the default", so there is no omitempty and a new library must
	// be given DefaultChapterThumbnailOffset explicitly.
	ChapterThumbnailOffset int `json:"chapter_thumbnail_offset"`
}

// KindsFor returns the media kinds a library of this type may hold.
//
// This is the one bridge between the two type systems: a *library* type
// is admin configuration that bounds which files are indexed and supplies
// the dashboard's defaults, while a *file* kind is a property of the file
// itself (derived from its extension, stored as doc.type) that drives
// extraction, thumbnailing, editability and rendering. Single-kind types
// return one element; "mixed" returns all three. Unknown types return nil,
// so a type that reaches here without being wired up indexes nothing
// rather than silently defaulting to video.
func KindsFor(t MediaType) []MediaType {
	switch NormalizeType(t) {
	case MediaTypeVideo:
		return []MediaType{MediaTypeVideo}
	case MediaTypePhoto:
		return []MediaType{MediaTypePhoto}
	case MediaTypeAudio:
		return []MediaType{MediaTypeAudio}
	case MediaTypeMixed:
		return []MediaType{MediaTypeVideo, MediaTypePhoto, MediaTypeAudio}
	default:
		return nil
	}
}

// HasKind reports whether kinds contains k.
func HasKind(kinds []MediaType, k MediaType) bool {
	for _, kind := range kinds {
		if kind == k {
			return true
		}
	}
	return false
}

// TypeHasVideo reports whether a library of this type can contain video
// files.
func TypeHasVideo(t MediaType) bool {
	return HasKind(KindsFor(t), MediaTypeVideo)
}

// TypeHasAudio reports whether a library of this type can contain audio
// files.
func TypeHasAudio(t MediaType) bool {
	return HasKind(KindsFor(t), MediaTypeAudio)
}

// TypeCanConvert reports whether container conversion applies to a library
// of this type, and so whether the ConvertQuality preset is meaningful for
// it. That is everything holding video or audio — only a photo library has
// nothing `tidecomb convert` can act on.
func TypeCanConvert(t MediaType) bool {
	return TypeHasVideo(t) || TypeHasAudio(t)
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// DefaultStructure returns the suggested destination-path template for a
// media type, used to pre-fill the field when a type is chosen. Empty for
// unknown types.
func DefaultStructure(t MediaType) string {
	switch t {
	case MediaTypeVideo:
		return "{genre}/{rating}/{artist} - {title}"
	case MediaTypePhoto:
		// A date tree keyed on the file's own name: camera imports are
		// rarely titled, and {title} would rename every one of them to
		// "Unknown Title". The month level truncates when only a year is
		// known, so a partially-tagged import still lands sensibly.
		return `{year}/{month"/"}{filename}`
	case MediaTypeAudio:
		return `{album_artist}/{album}/{track" - "}{title}`
	case MediaTypeMixed:
		// A mixed library has no genre/artist spine to organize by, so
		// date first — and the same filename reasoning as photo, since
		// most of what lands here is camera output.
		return `{year}/{month"/"}{filename}`
	default:
		return ""
	}
}

// DefaultInboxDir is the library-relative inbox directory used when a
// library sets no InboxPath of its own.
const DefaultInboxDir = "Inbox"

// Upload placement modes. Empty means UploadPlacementStructure.
const (
	// UploadPlacementStructure renders the library's Structure template
	// and falls back to the inbox when the file's metadata cannot fill
	// it (or the library has no template at all).
	UploadPlacementStructure = "structure"
	// UploadPlacementInbox sends every upload to the inbox regardless of
	// how well tagged it is, for a library whose owner would rather sort
	// by hand than have a template guess.
	UploadPlacementInbox = "inbox"
)

// ValidUploadPlacement reports whether p is a known placement mode.
// Empty is valid and means UploadPlacementStructure.
func ValidUploadPlacement(p string) bool {
	switch p {
	case "", UploadPlacementStructure, UploadPlacementInbox:
		return true
	}
	return false
}

// InboxDir returns lib's library-relative inbox directory, resolving the
// empty-means-default convention. One helper so the upload commit and
// organize cannot drift apart about where the inbox is.
func InboxDir(lib Library) string {
	if lib.InboxPath != "" {
		return lib.InboxPath
	}
	return DefaultInboxDir
}

// CleanRelDir normalizes a caller-supplied, library-relative directory
// and refuses anything that must never reach a path built from it. field
// names the setting in the error text, since the same rules guard an
// upload's dest_dir, a move's destination and a library's inbox_path.
//
// It returns "" (no error) for an empty or "." directory, meaning the
// library root; callers that require a directory check for that.
func CleanRelDir(field, dir string) (string, error) {
	dir = filepath.ToSlash(strings.TrimSpace(dir))
	if dir == "" || dir == "." {
		return "", nil
	}
	if strings.HasPrefix(dir, "/") || filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s must be library-relative, not absolute: %q", field, dir)
	}
	var out []string
	for _, seg := range strings.Split(dir, "/") {
		if seg == "" || seg == "." {
			continue // tolerate redundant // and ./
		}
		if seg == ".." {
			return "", fmt.Errorf(`%s must not contain ".." segments: %q`, field, dir)
		}
		if strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("%s must not contain a dot-prefixed segment (%q); the scan walk skips them: %q", field, seg, dir)
		}
		out = append(out, seg)
	}
	return strings.Join(out, "/"), nil
}

// columnTypes maps each selectable list-view column key to the media
// *kinds* it applies to (never MediaTypeMixed — a mixed library's valid
// keys are the union over its kinds, computed by ValidColumnKeys). It is
// the server-side source of truth for column validation; the dashboard
// keeps a matching render registry keyed by the same strings. Photos
// default to a grid but also support a list view, so a subset of keys
// (incl. the "thumb" preview) lists MediaTypePhoto.
var columnTypes = map[string][]MediaType{
	"thumb":          {MediaTypeVideo, MediaTypePhoto},
	"rating":         {MediaTypeVideo, MediaTypeAudio, MediaTypePhoto},
	"genre":          {MediaTypeVideo, MediaTypeAudio},
	"artist":         {MediaTypeVideo, MediaTypeAudio},
	"title":          {MediaTypeVideo, MediaTypeAudio, MediaTypePhoto},
	"album":          {MediaTypeVideo, MediaTypeAudio},
	"album_artist":   {MediaTypeVideo, MediaTypeAudio},
	"date":           {MediaTypeVideo, MediaTypeAudio, MediaTypePhoto},
	"comment":        {MediaTypeVideo, MediaTypeAudio},
	"catalog_number": {MediaTypeVideo, MediaTypeAudio},
	"track":          {MediaTypeVideo, MediaTypeAudio},
	"duration":       {MediaTypeVideo, MediaTypeAudio},
	"res":            {MediaTypeVideo},
	"video_codec":    {MediaTypeVideo},
	"chapters":       {MediaTypeVideo},
	"bitrate":        {MediaTypeVideo, MediaTypeAudio},
	"audio_codec":    {MediaTypeVideo, MediaTypeAudio},
	"sample_rate":    {MediaTypeAudio},
	"channels":       {MediaTypeAudio},
	"size":           {MediaTypeVideo, MediaTypeAudio, MediaTypePhoto},
	"mtime":          {MediaTypeVideo, MediaTypeAudio, MediaTypePhoto},
	"path":           {MediaTypeVideo, MediaTypeAudio, MediaTypePhoto},
}

// sortableColumns names the list-view column keys the server can order a
// browse by. It mirrors the keys of search.SortKeys (which owns the SQL);
// config cannot import search (search -> db -> config is a cycle), so the
// set is duplicated here for ValidateLibrary. Keep the two in sync: a key
// added to search.SortKeys is only offerable as a default sort once it also
// appears here (and, for a column, in columnTypes).
var sortableColumns = map[string]bool{
	"path":         true,
	"title":        true,
	"artist":       true,
	"album":        true,
	"album_artist": true,
	"genre":        true,
	"date":         true,
	"rating":       true,
	"mtime":        true,
	"size":         true,
}

// Sort directions. The empty string resolves to ascending.
const (
	SortAsc  = "asc"
	SortDesc = "desc"
)

// ValidSortDir reports whether s names a sort direction. The empty string
// is valid and means the default (ascending).
func ValidSortDir(s string) bool {
	return s == "" || s == SortAsc || s == SortDesc
}

// DefaultSortFor is the sort a library of this type opens in when it has no
// DefaultSort of its own: newest first (TC-0142). Video, photo and mixed
// libraries sort by date, which falls back to the modified time for a file with
// no date tag, so a capture date places a file and an edit does not move it.
// Audio sorts by the modified time: its date tags are mostly a bare year or
// nothing, and what a music library's "newest" means is what was added or
// touched lately. An unknown type gets the modified time too.
//
// A text search is not sorted by this: the server ranks it by relevance when
// no sort is given, and clients must send none for a query with search text.
func DefaultSortFor(t MediaType) (key, dir string) {
	switch NormalizeType(t) {
	case MediaTypeVideo, MediaTypePhoto, MediaTypeMixed:
		return "date", SortDesc
	default:
		return "mtime", SortDesc
	}
}

// EffectiveSort is the sort and direction a client should open the library in
// when the viewer has not chosen one: the library's own DefaultSort and
// DefaultSortDir (an empty direction is ascending), else the type's default.
// Clients read this from the library listing rather than each keeping its own
// table, so they cannot disagree.
func (l Library) EffectiveSort() (key, dir string) {
	if l.DefaultSort == "" {
		return DefaultSortFor(l.Type)
	}
	if l.DefaultSortDir == SortDesc {
		return l.DefaultSort, SortDesc
	}
	return l.DefaultSort, SortAsc
}

// DefaultColumns returns the default ordered list-view columns for a media
// type, used when a library has no explicit Columns. Photos and mixed
// libraries default to a grid, so thumb is left out here — the columns
// here are for when such a library is shown in table view instead, and
// thumb stays available in the column picker for anyone who wants it.
func DefaultColumns(t MediaType) []string {
	switch NormalizeType(t) {
	case MediaTypeVideo:
		return []string{"rating", "genre", "artist", "title", "duration", "res", "path"}
	case MediaTypeAudio:
		// Title and artist lead because the iPhone's one-line table row shows
		// only the first two columns; with rating and genre first, a track
		// without a rating read as just its genre.
		return []string{"title", "artist", "album", "duration", "rating", "genre", "bitrate", "path"}
	case MediaTypePhoto:
		return []string{"title", "rating", "date", "path"}
	case MediaTypeMixed:
		// Only keys that read sensibly for every kind a mixed library can
		// hold; duration is blank for stills rather than wrong.
		return []string{"title", "rating", "date", "duration", "path"}
	default:
		return nil
	}
}

// views lists the layouts each media type supports, most-default first
// (element 0 is the type's default view). All three views — list, table
// and grid — are valid for every media type; only the default differs.
var views = map[MediaType][]string{
	MediaTypeVideo: {"list", "table", "grid"},
	MediaTypeAudio: {"list", "table", "grid"},
	MediaTypePhoto: {"grid", "list", "table"},
	MediaTypeMixed: {"grid", "list", "table"},
}

// ConvertQualities returns the audio re-encode presets, weakest first, for
// CLI help and the dashboard's select. The values and their bitrates are
// owned by internal/convert; this is only the validation surface.
func ConvertQualities() []string {
	out := make([]string, 0, len(convert.Qualities))
	for _, q := range convert.Qualities {
		out = append(out, string(q))
	}
	return out
}

// ValidConvertQuality reports whether s names a known preset. The empty
// string is valid and means "use the default".
func ValidConvertQuality(s string) bool {
	return convert.Quality(s).Valid()
}

// Diagnostics settings. DiagnosticsErrors is the default the empty string
// resolves to; DiagnosticsOff suppresses recording entirely.
const (
	DiagnosticsErrors = "errors"
	DiagnosticsOff    = "off"
	// UsageStatsOff switches off a library's daily totals and deletes the ones
	// already kept, exactly as DiagnosticsOff does for scan history.
	UsageStatsOff = "off"
	// FolderBrowsingOff hides a library's directory tree from browsing
	// clients. It touches display only — it has no effect on move, upload
	// placement or organize, which still resolve real directories.
	FolderBrowsingOff = "off"
	// BackfillDateAlways and BackfillDateNever override the global
	// backfill_date_from_mtime setting for one library regardless of file
	// kind; the empty string falls through to the per-kind default
	// resolution instead (see dateset.ShouldBackfill).
	BackfillDateAlways = "always"
	BackfillDateNever  = "never"
)

// DiagnosticsModes returns the settings, most-recording first, for the
// dashboard's select.
func DiagnosticsModes() []string {
	return []string{DiagnosticsErrors, DiagnosticsOff}
}

// ValidDiagnostics reports whether s names a known setting. The empty string
// is valid and means "use the default".
func ValidDiagnostics(s string) bool {
	return s == "" || s == DiagnosticsErrors || s == DiagnosticsOff
}

// ValidUsageStats reports whether s names a known setting. The empty string is
// valid and means "use the default", which is to keep them.
func ValidUsageStats(s string) bool {
	return s == "" || s == UsageStatsOff
}

// ValidFolderBrowsing reports whether s names a known setting. The empty
// string is valid and means "use the default", which is on.
func ValidFolderBrowsing(s string) bool {
	return s == "" || s == FolderBrowsingOff
}

// ValidBackfillDate reports whether s names a known setting. The empty
// string is valid and means "use the global default".
func ValidBackfillDate(s string) bool {
	return s == "" || s == BackfillDateAlways || s == BackfillDateNever
}

// RecordsDiagnostics reports whether a library keeps a record of scan
// problems. This is the single place the empty-means-default rule lives.
func (l Library) RecordsDiagnostics() bool {
	return l.Diagnostics != DiagnosticsOff
}

// RecordsUsage reports whether a library keeps daily totals.
//
// Its own switch rather than riding Diagnostics, because the two answer
// different questions with different sensitivities: diagnostics is "what went
// wrong with this library", usage is "how is this library used". Someone may
// reasonably want failures recorded and usage not, and overloading one setting
// would make declining a usage history cost them their failure diagnostics.
//
// What it enables is the point, and the UI should say so: these are the daily
// totals the dashboard graphs a library's activity from. They stay on this
// server.
func (l Library) RecordsUsage() bool {
	return l.UsageStats != UsageStatsOff
}

// BrowsesFolders reports whether a library's directory tree should be
// offered to browsing clients at all. Display only: move, upload placement
// and organize all resolve real directories regardless of this setting —
// only the browse-by-folder UI reads it.
func (l Library) BrowsesFolders() bool {
	return l.FolderBrowsing != FolderBrowsingOff
}

// Scheduler defaults. A library that has never been configured is
// maintained weekly, which is often enough that nothing accumulates
// unboundedly and rare enough that a spinning disk is left alone.
const (
	// DefaultLogMaxAgeDays is how long scan diagnostics are kept by
	// default. The value of an old event decays fast: what matters is the
	// current state of the library, and a rescan regenerates it.
	DefaultLogMaxAgeDays = 90
	// DefaultLogMaxEntries caps a library's diagnostics history. A scan of
	// a badly broken library can produce one event per file.
	DefaultLogMaxEntries = 1000
	// MaxLogMaxEntries bounds what an admin may configure, so a typo
	// cannot turn the cap off by making it enormous.
	MaxLogMaxEntries = 100000
	// MaxLogMaxAgeDays bounds the age cap at roughly ten years.
	MaxLogMaxAgeDays = 3650
	// DefaultThumbTimeSeconds is how far into a video its thumbnail is
	// grabbed from by default, chosen to clear a typical fade-in or title
	// card without landing past the end of a short clip.
	DefaultThumbTimeSeconds = 5.0
	// MaxThumbTimeSeconds bounds what an admin may configure, so a typo
	// (seconds entered as milliseconds, say) cannot land on a nonsense seek.
	MaxThumbTimeSeconds = 3600.0
	// DefaultHoverPreviewFrames is how many frames a hover-preview set
	// holds when a library hasn't overridden it.
	DefaultHoverPreviewFrames = 5
	// MinHoverPreviewFrames and MaxHoverPreviewFrames bound what a library
	// may configure. The upper bound is about hover duration, not clip
	// length: at the default interval, 10 frames is a 6.0s loop, and
	// reaching the tail needs an unbroken 5.4s hover — see the tracker
	// item's findings for why a larger N buys little in ordinary use.
	// (Those numbers were 12s and 10.8s while the default interval was
	// 1200ms; halving it to 600 weakens this argument without inverting
	// it — 5.4s is still far longer than an ordinary hover — so the upper
	// bound stays at 10.)
	MinHoverPreviewFrames = 2
	MaxHoverPreviewFrames = 10
	// DefaultHoverPreviewWidth is the pixel width hover-preview frames
	// render at when a library hasn't overridden it. Provisional: it is a
	// per-library setting rather than a constant specifically so the
	// honest comparison against 480/640 (see HoverPreviewWidths) can be
	// made on real hardware before this default is treated as settled.
	DefaultHoverPreviewWidth = 320
	// DefaultHoverPreviewIntervalMS is the slideshow's per-frame interval,
	// milliseconds, when a library hasn't overridden it. Lowered from 1200
	// to 600 after real use: the point of the hover is to learn quickly
	// what a file is about, and at 1200ms the pointer had usually moved on
	// before enough of the set had played to answer that. The column is a
	// sentinel (0 = "use this"), so changing this constant moves every
	// library that hasn't set an explicit value, with no migration.
	DefaultHoverPreviewIntervalMS = 600
	// MinHoverPreviewIntervalMS and MaxHoverPreviewIntervalMS bound what a
	// library may configure.
	MinHoverPreviewIntervalMS = 200
	MaxHoverPreviewIntervalMS = 5000
	// DefaultChapterThumbnailOffset is the offset, in seconds, a new library
	// starts with. The column default in internal/db must match it.
	DefaultChapterThumbnailOffset = 2
	// MaxChapterThumbnailOffset bounds what a library may configure.
	MaxChapterThumbnailOffset = 60
)

// HoverPreviewWidths returns the pixel widths a library's hover-preview
// frames may render at, narrowest first. One width per library (not one
// per grid size) keeps the "one video, one frame set" rule the whole cache
// argument rests on — see the tracker item's finding on the S/M/L
// multiplier.
func HoverPreviewWidths() []int {
	return []int{160, 320, 480, 640}
}

// ValidHoverPreviewWidth reports whether w is one of HoverPreviewWidths.
// 0 is valid and means "use the built-in default".
func ValidHoverPreviewWidth(w int) bool {
	if w == 0 {
		return true
	}
	for _, v := range HoverPreviewWidths() {
		if v == w {
			return true
		}
	}
	return false
}

// ScanSchedules returns the frequencies a library scan may be set to.
// Monthly is deliberately absent: a library unscanned for a month has
// drifted far enough that the index is not worth trusting.
func ScanSchedules() []string {
	return []string{schedule.Off, schedule.Daily, schedule.Weekly}
}

// LogSchedules returns the frequencies log cleanup may be set to.
func LogSchedules() []string {
	return []string{schedule.Off, schedule.Daily, schedule.Weekly, schedule.Monthly}
}

// ScanFrequency resolves the library's scan schedule, applying the
// default. This and its siblings below are the single place the
// empty-means-default rule lives, as RecordsDiagnostics is for diagnostics.
func (l Library) ScanFrequency() string {
	if l.ScanSchedule == "" {
		return schedule.Weekly
	}
	return l.ScanSchedule
}

// LogFrequency resolves the library's log-cleanup schedule.
func (l Library) LogFrequency() string {
	if l.LogSchedule == "" {
		return schedule.Weekly
	}
	return l.LogSchedule
}

// LogRetentionAge resolves how long diagnostics are kept. A zero return
// means the age cap is off, which only an explicit negative-free config
// cannot produce today — it is honoured so a future "keep forever" needs
// no new plumbing.
func (l Library) LogRetentionAge() time.Duration {
	days := l.LogMaxAge
	if days == 0 {
		days = DefaultLogMaxAgeDays
	}
	if days < 0 {
		return 0
	}
	return time.Duration(days) * 24 * time.Hour
}

// LogRetentionEntries resolves the cap on retained diagnostics rows.
func (l Library) LogRetentionEntries() int {
	if l.LogMaxEntries <= 0 {
		return DefaultLogMaxEntries
	}
	return l.LogMaxEntries
}

// ThumbSeekSeconds resolves how far into a video its thumbnail is grabbed
// from, applying the built-in default when unset. An embedded cover art
// stream, when the file has one, takes precedence over this at the call
// site (internal/server/media.go) — this is just the library's own floor.
func (l Library) ThumbSeekSeconds() float64 {
	if l.ThumbTime <= 0 {
		return DefaultThumbTimeSeconds
	}
	return l.ThumbTime
}

// HoverPreviewEnabled resolves whether this library's hover-preview
// slideshow is active: the stored flag, forced off for a library that
// cannot hold video at all (photo, audio) regardless of what the column
// says. There is no per-collection override and no per-file exception —
// one library means one width means one frame set per video.
func (l Library) HoverPreviewEnabled() bool {
	return l.HoverPreview && TypeHasVideo(l.Type)
}

// HoverPreviewFrameCount resolves how many frames a hover-preview set
// holds, applying the built-in default when unset.
func (l Library) HoverPreviewFrameCount() int {
	if l.HoverPreviewFrames == 0 {
		return DefaultHoverPreviewFrames
	}
	return l.HoverPreviewFrames
}

// HoverPreviewFrameWidth resolves the pixel width hover-preview frames
// render at, applying the built-in default when unset.
func (l Library) HoverPreviewFrameWidth() int {
	if l.HoverPreviewWidth == 0 {
		return DefaultHoverPreviewWidth
	}
	return l.HoverPreviewWidth
}

// HoverPreviewInterval resolves the slideshow's per-frame interval,
// applying the built-in default when unset.
func (l Library) HoverPreviewInterval() time.Duration {
	ms := l.HoverPreviewIntervalMS
	if ms == 0 {
		ms = DefaultHoverPreviewIntervalMS
	}
	return time.Duration(ms) * time.Millisecond
}

// ChapterThumbnailsEnabled resolves whether clients show chapter
// thumbnails for this library: the stored flag, forced off for a library
// that cannot hold video. The stored flag is kept, so a library whose type
// changes away from video and back has the setting its owner chose.
func (l Library) ChapterThumbnailsEnabled() bool {
	return l.ChapterThumbnails && TypeHasVideo(l.Type)
}

// ValidViews returns the layouts a media type supports (default first).
func ValidViews(t MediaType) []string {
	return views[NormalizeType(t)]
}

// DefaultViewFor returns a media type's built-in default layout, used when
// a library has no explicit DefaultView.
func DefaultViewFor(t MediaType) string {
	if v := views[NormalizeType(t)]; len(v) > 0 {
		return v[0]
	}
	return "list"
}

// ValidColumnKeys reports which list-view column keys are allowed for a
// library type: the union of the keys valid for each kind the type can
// hold, so a mixed library offers every column its files might fill.
func ValidColumnKeys(t MediaType) map[string]bool {
	kinds := KindsFor(t)
	out := make(map[string]bool)
	for key, types := range columnTypes {
		for _, ct := range types {
			if HasKind(kinds, ct) {
				out[key] = true
				break
			}
		}
	}
	return out
}

// NormalizeType maps common plural aliases to their canonical media type.
func NormalizeType(t MediaType) MediaType {
	switch t {
	case "photos":
		return MediaTypePhoto
	case "music":
		return MediaTypeAudio
	default:
		return t
	}
}

// validFrequency reports an unknown or inapplicable schedule frequency.
// The empty string is always accepted: it means "use the default".
func validFrequency(field, value string, allowed []string) error {
	if value == "" {
		return nil
	}
	for _, a := range allowed {
		if a == value {
			return nil
		}
	}
	return fmt.Errorf("%s %q is not valid (want one of %v)", field, value, allowed)
}

// ValidateLibrary checks and normalizes a single library definition in
// place: it enforces the id format, absolute path, and media type, maps
// type aliases, validates the structure template, and defaults Name to
// ID. It does not touch the filesystem — use CheckPathExists for that.
func ValidateLibrary(lib *Library) error {
	switch {
	case lib.ID == "":
		return fmt.Errorf("id is required")
	case len(lib.ID) > MaxIDLen:
		return fmt.Errorf("id must be at most %d characters", MaxIDLen)
	case !idRe.MatchString(lib.ID):
		return fmt.Errorf("id must be lowercase letters, digits, %q or %q and start with a letter or digit", "-", "_")
	case lib.Path == "":
		return fmt.Errorf("path is required")
	case !filepath.IsAbs(lib.Path):
		return fmt.Errorf("path must be absolute, got %q", lib.Path)
	case filepath.Base(filepath.Clean(lib.Path)) == staging.Dir:
		// Same argument as the trash directory below: staged files are
		// half-written uploads with valid signatures over partial bytes,
		// so indexing them lets move detection rewrite a live record onto
		// an incomplete file.
		return fmt.Errorf("path is a tidecomb upload staging directory: %q", lib.Path)
	case filepath.Base(filepath.Clean(lib.Path)) == trash.Dir:
		// Registering a trash directory as a library would index every
		// file in it, which hands move detection a retired original that
		// matches its own replacement — reconcileMoves would then rewrite
		// a live record onto the trash path.
		return fmt.Errorf("path is a tidecomb trash directory: %q", lib.Path)
	}
	lib.Type = NormalizeType(lib.Type)
	switch lib.Type {
	case MediaTypeVideo, MediaTypePhoto, MediaTypeAudio, MediaTypeMixed:
	case "":
		return fmt.Errorf("type is required")
	default:
		return fmt.Errorf("unknown media type %q", lib.Type)
	}
	if lib.Structure != "" {
		if err := layout.Validate(lib.Structure); err != nil {
			return fmt.Errorf("structure: %w", err)
		}
	}
	if !ValidUploadPlacement(lib.UploadPlacement) {
		return fmt.Errorf("upload_placement %q is not valid (want structure or inbox)", lib.UploadPlacement)
	}
	if lib.InboxPath != "" {
		clean, err := CleanRelDir("inbox_path", lib.InboxPath)
		if err != nil {
			return err
		}
		if clean == "" {
			return fmt.Errorf("inbox_path must name a directory, not the library root")
		}
		lib.InboxPath = clean
	}
	if len(lib.Columns) > 0 {
		valid := ValidColumnKeys(lib.Type)
		for _, key := range lib.Columns {
			if !valid[key] {
				return fmt.Errorf("column %q is not valid for %s libraries", key, lib.Type)
			}
		}
	}
	if lib.DefaultView != "" {
		ok := false
		for _, v := range ValidViews(lib.Type) {
			if v == lib.DefaultView {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("view %q is not valid for %s libraries", lib.DefaultView, lib.Type)
		}
	}
	if !ValidSortDir(lib.DefaultSortDir) {
		return fmt.Errorf("default_sort_dir %q is not valid (want asc or desc)", lib.DefaultSortDir)
	}
	if lib.DefaultSort != "" {
		if !sortableColumns[lib.DefaultSort] {
			return fmt.Errorf("default_sort %q is not a sortable column", lib.DefaultSort)
		}
		// The column need not be displayed: a viewer who hides a column can
		// still have the library open sorted by it. It must exist for the
		// type, though: album on a photo library would sort on nothing.
		if !ValidColumnKeys(lib.Type)[lib.DefaultSort] {
			return fmt.Errorf("default_sort %q does not apply to a %s library", lib.DefaultSort, NormalizeType(lib.Type))
		}
	}
	if lib.ConvertQuality != "" {
		if !TypeCanConvert(lib.Type) {
			return fmt.Errorf("convert_quality is only valid for libraries that can hold video or audio, not %s", lib.Type)
		}
		if !ValidConvertQuality(lib.ConvertQuality) {
			return fmt.Errorf("convert_quality %q is not valid (want low, medium or high)", lib.ConvertQuality)
		}
	}
	if !ValidDiagnostics(lib.Diagnostics) {
		return fmt.Errorf("diagnostics %q is not valid (want errors or off)", lib.Diagnostics)
	}
	if !ValidUsageStats(lib.UsageStats) {
		return fmt.Errorf("usage_stats %q is not valid (want off, or empty to keep them)", lib.UsageStats)
	}
	if !ValidFolderBrowsing(lib.FolderBrowsing) {
		return fmt.Errorf("folder_browsing %q is not valid (want off, or empty to browse)", lib.FolderBrowsing)
	}
	if !ValidBackfillDate(lib.BackfillDate) {
		return fmt.Errorf("backfill_date %q is not valid (want always, never, or empty for the global default)", lib.BackfillDate)
	}
	if err := validFrequency("scan_schedule", lib.ScanSchedule, ScanSchedules()); err != nil {
		return err
	}
	if err := validFrequency("log_schedule", lib.LogSchedule, LogSchedules()); err != nil {
		return err
	}
	if lib.LogMaxAge < 0 || lib.LogMaxAge > MaxLogMaxAgeDays {
		return fmt.Errorf("log_max_age must be between 0 and %d days, got %d", MaxLogMaxAgeDays, lib.LogMaxAge)
	}
	if lib.LogMaxEntries < 0 || lib.LogMaxEntries > MaxLogMaxEntries {
		return fmt.Errorf("log_max_entries must be between 0 and %d, got %d", MaxLogMaxEntries, lib.LogMaxEntries)
	}
	if lib.ThumbTime < 0 || lib.ThumbTime > MaxThumbTimeSeconds {
		return fmt.Errorf("thumb_time must be between 0 and %g seconds, got %g", MaxThumbTimeSeconds, lib.ThumbTime)
	}
	if lib.HoverPreviewFrames != 0 && (lib.HoverPreviewFrames < MinHoverPreviewFrames || lib.HoverPreviewFrames > MaxHoverPreviewFrames) {
		return fmt.Errorf("hover_preview_frames must be 0 (default) or between %d and %d, got %d", MinHoverPreviewFrames, MaxHoverPreviewFrames, lib.HoverPreviewFrames)
	}
	if !ValidHoverPreviewWidth(lib.HoverPreviewWidth) {
		return fmt.Errorf("hover_preview_width must be 0 (default) or one of %v, got %d", HoverPreviewWidths(), lib.HoverPreviewWidth)
	}
	if lib.HoverPreviewIntervalMS != 0 && (lib.HoverPreviewIntervalMS < MinHoverPreviewIntervalMS || lib.HoverPreviewIntervalMS > MaxHoverPreviewIntervalMS) {
		return fmt.Errorf("hover_preview_interval_ms must be 0 (default) or between %d and %d, got %d", MinHoverPreviewIntervalMS, MaxHoverPreviewIntervalMS, lib.HoverPreviewIntervalMS)
	}
	if lib.ChapterThumbnailOffset < 0 || lib.ChapterThumbnailOffset > MaxChapterThumbnailOffset {
		return fmt.Errorf("chapter_thumbnail_offset must be between 0 and %d seconds, got %d", MaxChapterThumbnailOffset, lib.ChapterThumbnailOffset)
	}
	if lib.Name == "" {
		lib.Name = lib.ID
	}
	return nil
}

// CheckPathExists reports whether path is an existing directory, with a
// friendly error otherwise. The mutation paths (CLI/server) call it so a
// library is never saved pointing at a missing directory.
func CheckPathExists(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("path does not exist: %s", path)
		}
		return fmt.Errorf("checking path %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("path is not a directory: %s", path)
	}
	return nil
}

// DefaultDBPath returns the platform-appropriate SQLite file location
// (~/.config/tidecomb/index.db on Linux).
func DefaultDBPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locating user config dir: %w", err)
	}
	return filepath.Join(dir, appDirName, dbFileName), nil
}

// ResolveDBPath returns the effective SQLite path: the flag value, then
// $TIDECOMB_DB_PATH, then the default.
func ResolveDBPath(flagValue string) (string, error) {
	switch {
	case flagValue != "":
		return flagValue, nil
	case os.Getenv(DBPathEnvVar) != "":
		return os.Getenv(DBPathEnvVar), nil
	default:
		return DefaultDBPath()
	}
}
