package server

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/diskspace"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// helperTTL caches the probe. Versions cannot change without the binary being
// replaced under a running server, and the common reason to reload this page
// is that someone just installed a missing tool — so short enough that they see
// it, long enough that ten execs are not on the path of every page load.
const helperTTL = time.Minute

// helperSpec describes one exec'd tool: whether the product works without it,
// and what stops working when it is missing.
//
// The "enables" text is the whole point of this panel. "kid3-cli: not found"
// tells an operator nothing; "ratings and tags cannot be saved on video or
// audio" tells them why the thing they just tried did nothing. This is the
// panel that would have turned the bundled-kid3-without-its-plugin bug from a
// day of bisecting into one glance.
//
// sourceURL exists for the same reason the licenses/ directory exists in the
// macOS bundle (see packaging/macos/licenses/README.md): these tools are
// exec'd, never linked, but several are GPL/LGPL, and pointing at where their
// source lives is better transparency than a release-page asset nobody reads
// — this page is what an operator actually opens. Empty for tools with no
// stable public source page worth linking (sips is a private Apple utility).
type helperSpec struct {
	name      string
	optional  bool
	enables   string
	sourceURL string
	// version is the argument that prints one. Empty when the tool has none —
	// kid3-cli genuinely does not: it answers "--version does not exist" and
	// then waits on stdin, which is its own small trap.
	version string
}

var helperSpecs = []helperSpec{
	{name: "ffprobe", enables: "reading video and audio technical metadata", version: "-version", sourceURL: "https://ffmpeg.org/download.html#get-sources"},
	{name: "ffmpeg", enables: "thumbnails, chapter editing, and container conversion", version: "-version", sourceURL: "https://ffmpeg.org/download.html#get-sources"},
	{name: "exiftool", enables: "reading and writing photo metadata", version: "-ver", sourceURL: "https://exiftool.org/"},
	{name: "kid3-cli", enables: "saving ratings and tags on video and audio files", sourceURL: "https://invent.kde.org/multimedia/kid3"},
	{name: "heif-convert", enables: "decoding HEIC/HEIF photos", version: "-v", sourceURL: "https://github.com/strukturag/libheif"},
	{name: "heif-thumbnailer", enables: "fast HEIC/HEIF thumbnails", version: "-v", sourceURL: "https://github.com/strukturag/libheif"},
	{name: "czkawka_cli", optional: true, enables: "perceptual similar-media detection", version: "--version", sourceURL: "https://github.com/qarmin/czkawka"},
	{name: "vips", optional: true, enables: "photo conversion to HEIC or JPEG (Linux)", version: "--version", sourceURL: "https://github.com/libvips/libvips"},
	{name: "dcraw_emu", optional: true, enables: "developing RAW photos before conversion (Linux)", sourceURL: "https://www.libraw.org/"},
	{name: "sips", optional: true, enables: "photo conversion to HEIC or JPEG (macOS)"},
	// Reworded 2026-09-03 alongside the whisper-base component's Enables,
	// when the transcribe API landed and "nothing uses it yet" became
	// false.
	//
	// --version prints "whisper.cpp version: 1.9.2" on stdout; the ggml
	// backend chatter goes to stderr, which probeVersion does not capture.
	// On a cold machine the very first invocation compiles Metal shaders
	// (~11 s observed) and will exceed probeVersion's 2 s bound — the
	// version is then simply absent, which is the documented graceful case,
	// and it self-heals once the shader cache is warm.
	{name: "whisper-cli", optional: true, enables: "speech-to-text transcription (needs a model from Settings > Setup too)", version: "--version", sourceURL: "https://github.com/ggml-org/whisper.cpp"},
}

// helperStatus is one tool as the dashboard shows it.
type helperStatus struct {
	Name      string `json:"name"`
	Found     bool   `json:"found"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	Optional  bool   `json:"optional"`
	Enables   string `json:"enables"`
	SourceURL string `json:"source_url,omitempty"`
}

// jobStatus is one maintenance job's health, straight from job_runs.
type jobStatus struct {
	Job     string `json:"job"`
	Scope   string `json:"scope"` // library id, or "" for server-wide
	LastRun int64  `json:"last_run,omitempty"`
	LastOK  int64  `json:"last_ok,omitempty"`
	LastErr string `json:"last_error,omitempty"`
}

// logStatus tells an admin where the logs are — the question whose answer
// differs on every platform, which is the reason the file exists at all.
type logStatus struct {
	File  string `json:"file"` // "" when logging to stderr only
	Level string `json:"level"`
	Bytes int64  `json:"bytes,omitempty"`
}

// metricsStatus reports whether the scrape endpoint is being served, and names
// the flag when it is not. It deliberately cannot turn it on: a setting may
// narrow what the flags permit, never widen it, so that a compose file still
// fully describes what a server exposes.
type metricsStatus struct {
	Enabled bool   `json:"enabled"`
	Path    string `json:"path,omitempty"`
	Flag    string `json:"flag,omitempty"`
}

// storageStatus is one library's disk footprint, including the numbers that
// are otherwise only visible by drilling into each library in turn: how much
// its trash, upload staging, and resting remux temps are holding.
type storageStatus struct {
	Library         string `json:"library"`
	Files           int64  `json:"files"`
	Bytes           int64  `json:"bytes"`
	TrashFiles      int64  `json:"trash_files"`
	TrashBytes      int64  `json:"trash_bytes"`
	TrashMeasured   int64  `json:"trash_measured,omitempty"`
	StagingFiles    int64  `json:"staging_files"`
	StagingBytes    int64  `json:"staging_bytes"`
	StagingMeasured int64  `json:"staging_measured,omitempty"`
	TempFiles       int64  `json:"temp_files"`
	TempBytes       int64  `json:"temp_bytes"`
	TempMeasured    int64  `json:"temp_measured,omitempty"`
}

// databaseStatus names the SQLite file and its size on disk, including its
// WAL/SHM siblings — the database is never just index.db in WAL mode.
type databaseStatus struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// thumbCacheStatus is the thumbnail/render cache's size as of the last
// thumb_evict run — measured there, not on this page load, for the same
// reason trash size is measured by a scan rather than walked here.
type thumbCacheStatus struct {
	Bytes      int64 `json:"bytes"`
	Files      int64 `json:"files"`
	MeasuredAt int64 `json:"measured_at,omitempty"`
}

// diskStatus is free/total space on one filesystem the server writes to.
// A statfs call, not a walk, so unlike storage/cache it is safe to take live
// on every page load — bounded by diskStatusTimeout in case the path sits on
// a spun-down or dropped mount.
type diskStatus struct {
	Label      string `json:"label"`
	Path       string `json:"path"`
	FreeBytes  int64  `json:"free_bytes"`
	TotalBytes int64  `json:"total_bytes"`
}

type serverInfo struct {
	Helpers    []helperStatus   `json:"helpers"`
	Jobs       []jobStatus      `json:"jobs"`
	Storage    []storageStatus  `json:"storage"`
	Log        logStatus        `json:"log"`
	Metrics    metricsStatus    `json:"metrics"`
	Database   databaseStatus   `json:"database"`
	ThumbCache thumbCacheStatus `json:"thumb_cache"`
	// HoverCache is the video hover-preview slideshow's frame cache,
	// reported separately from ThumbCache (same shape, same "measured on
	// the last pass, not this page load" convention) so the feature's own
	// cost is visible rather than inferred from the combined total — a
	// hover frame is already counted inside ThumbCache too, this is an
	// additional breakout, not a replacement.
	HoverCache thumbCacheStatus `json:"hover_cache"`
	Disk       []diskStatus     `json:"disk"`
}

// diskStatusTimeout bounds one diskspace.Free call. Same reasoning as
// mountCheckTTL in metricsource.go: a spun-down or dropped mount must not
// hang the settings page, and a statfs on a healthy local disk returns in
// microseconds, so this has ample margin.
const diskStatusTimeout = 2 * time.Second

// probeDiskFree calls diskspace.Free bounded by diskStatusTimeout, so a
// data dir on a hung network mount cannot stall the settings page. Returns
// ok=false on error or timeout, in which case the caller omits the entry
// rather than failing the whole response.
func probeDiskFree(path string) (free, total uint64, ok bool) {
	type result struct {
		free, total uint64
		err         error
	}
	ch := make(chan result, 1)
	go func() {
		f, t, err := diskspace.Free(path)
		ch <- result{f, t, err}
	}()
	select {
	case r := <-ch:
		return r.free, r.total, r.err == nil
	case <-time.After(diskStatusTimeout):
		return 0, 0, false
	}
}

// dbFileSize sums the size of the SQLite file and its WAL/SHM siblings — in
// WAL mode (see internal/db/db.go) the database is always three files, and
// reporting only index.db would understate it, sometimes considerably, right
// after a burst of writes and before a checkpoint.
func dbFileSize(path string) int64 {
	if path == "" {
		return 0
	}
	var total int64
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	return total
}

// helperCache memoizes the probe.
var helperCache struct {
	mu     sync.Mutex
	result []helperStatus
	taken  time.Time
}

// probeHelpers reports each tool's presence and version.
//
// Version probes are bounded by a short context: a tool that hangs on startup
// must not hang the settings page, and one that has no version argument is
// simply reported without one rather than being run and waited on.
func probeHelpers(ctx context.Context) []helperStatus {
	helperCache.mu.Lock()
	if helperCache.result != nil && time.Since(helperCache.taken) < helperTTL {
		out := helperCache.result
		helperCache.mu.Unlock()
		return out
	}
	helperCache.mu.Unlock()

	out := make([]helperStatus, 0, len(helperSpecs))
	for _, spec := range helperSpecs {
		st := helperStatus{Name: spec.name, Optional: spec.optional, Enables: spec.enables, SourceURL: spec.sourceURL}
		if path, err := exec.LookPath(spec.name); err == nil {
			st.Found, st.Path = true, path
			if spec.version != "" {
				st.Version = probeVersion(ctx, spec.name, spec.version)
			}
		}
		out = append(out, st)
	}

	helperCache.mu.Lock()
	helperCache.result, helperCache.taken = out, time.Now()
	helperCache.mu.Unlock()
	return out
}

// probeVersion runs a tool's version argument and returns its first line.
//
// stdin is /dev/null because several of these drop into an interactive prompt
// when they do not recognize an argument — the same trap the bundle's
// verify script documents — and a settings page must not be able to hang on
// one.
func probeVersion(ctx context.Context, name, arg string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, arg)
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	// ffmpeg prints "ffmpeg version 8.0 Copyright …"; the tail is noise in a
	// table cell.
	if len(line) > 80 {
		line = line[:80] + "…"
	}
	return line
}

// handleServerInfo reports server health for the Settings > Server page.
//
// Global admin only. It names the filesystem paths of the log and every helper
// binary, which is operator information rather than library information — a
// per-library admin has no business with it, and neither does an impersonated
// session.
func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	info := serverInfo{
		Helpers: probeHelpers(r.Context()),
		Log: logStatus{
			File:  telemetry.LogFile(),
			Level: strings.ToLower(telemetry.Level().String()),
		},
		Metrics: metricsStatus{Enabled: s.metricsEnabled()},
	}
	if info.Log.File != "" {
		if st, err := os.Stat(info.Log.File); err == nil {
			info.Log.Bytes = st.Size()
		}
	}
	if info.Metrics.Enabled {
		info.Metrics.Path = "/metrics"
	} else {
		info.Metrics.Flag = "--metrics-token"
	}

	// Storage, so "which library needs emptying" is one glance instead of a
	// drill-in per library. The trash figures are the ones a scan cached — this
	// handler walks nothing, because walking every library's trash on a
	// settings page load is how a diagnostic page becomes the problem.
	stats, err := s.store.LibraryStats(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	info.Storage = []storageStatus{}
	for _, st := range stats {
		info.Storage = append(info.Storage, storageStatus{
			Library: st.ID, Files: st.FileCount, Bytes: st.TotalSize,
			TrashFiles: st.TrashFiles, TrashBytes: st.TrashBytes,
			TrashMeasured:   st.TrashMeasured,
			StagingFiles:    st.StagingFiles,
			StagingBytes:    st.StagingBytes,
			StagingMeasured: st.StagingMeasured,
			TempFiles:       st.TempFiles,
			TempBytes:       st.TempBytes,
			TempMeasured:    st.TempMeasured,
		})
	}
	sort.Slice(info.Storage, func(i, j int) bool {
		// Fullest trash first: the page exists to answer "where is my space".
		if info.Storage[i].TrashBytes != info.Storage[j].TrashBytes {
			return info.Storage[i].TrashBytes > info.Storage[j].TrashBytes
		}
		return info.Storage[i].Library < info.Storage[j].Library
	})

	runs, err := s.store.JobRuns(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	// Empty rather than nil: a nil slice marshals to null, and a client that
	// reasonably reads `jobs.length` then throws on a server where nothing has
	// run yet — which is every server on its first day.
	info.Jobs = []jobStatus{}
	for _, run := range runs {
		js := jobStatus{Job: run.Job, Scope: run.Scope, LastErr: run.LastErr}
		if !run.LastRun.IsZero() {
			js.LastRun = run.LastRun.Unix()
		}
		if !run.LastOK.IsZero() {
			js.LastOK = run.LastOK.Unix()
		}
		info.Jobs = append(info.Jobs, js)
	}
	// Stable order: the map iteration is random, and a table that reshuffles
	// on every poll is unreadable.
	sort.Slice(info.Jobs, func(i, j int) bool {
		if info.Jobs[i].Job != info.Jobs[j].Job {
			return info.Jobs[i].Job < info.Jobs[j].Job
		}
		return info.Jobs[i].Scope < info.Jobs[j].Scope
	})

	// Database and thumbnail cache size, and disk free space — "is this
	// server running out of room", the server-wide counterpart to the
	// per-library Storage figures above.
	info.Database = databaseStatus{Path: s.dbPath, Bytes: dbFileSize(s.dbPath)}
	bytes, files, measured := s.store.ThumbCacheStats(r.Context())
	info.ThumbCache = thumbCacheStatus{Bytes: bytes, Files: files, MeasuredAt: measured}
	hoverBytes, hoverFiles, hoverMeasured := s.store.HoverCacheStats(r.Context())
	info.HoverCache = thumbCacheStatus{Bytes: hoverBytes, Files: hoverFiles, MeasuredAt: hoverMeasured}

	info.Disk = []diskStatus{}
	dbDir := ""
	if s.dbPath != "" {
		dbDir = filepath.Dir(s.dbPath)
	}
	thumbParentDir := ""
	if s.thumbDir != "" {
		thumbParentDir = filepath.Dir(s.thumbDir) // the data dir; also holds the log file
	}
	for _, d := range []struct{ label, path string }{
		{"Data", thumbParentDir},
		{"Database", dbDir},
	} {
		if d.path == "" || (d.label == "Database" && d.path == thumbParentDir) {
			continue // same filesystem as Data, or nothing configured — one row is enough
		}
		if free, total, ok := probeDiskFree(d.path); ok {
			info.Disk = append(info.Disk, diskStatus{
				Label: d.label, Path: d.path,
				FreeBytes: int64(free), TotalBytes: int64(total),
			})
		}
	}

	writeJSON(w, info)
}

// maxLogTail bounds a log request. The file is capped at 10 MB by rotation, so
// this is about the response rather than the file.
const maxLogTail = 2000

// handleServerLog returns the tail of the log file.
//
// Global admin only, and refused while impersonating: the log spans every
// library and names paths from all of them, so it is not something to be read
// through someone else's session — an admin who wants it can stop impersonating
// and ask for it as themselves.
func (s *Server) handleServerLog(w http.ResponseWriter, r *http.Request) {
	if caller(r).impersonated {
		jsonError(w, http.StatusForbidden, "stop impersonating to read the server log")
		return
	}
	path := telemetry.LogFile()
	if path == "" {
		jsonError(w, http.StatusNotFound,
			"this server logs to stderr only — see --log-file, or `docker logs`")
		return
	}
	lines := maxLogTail
	if n, err := strconv.Atoi(r.URL.Query().Get("lines")); err == nil && n > 0 && n < maxLogTail {
		lines = n
	}
	f, err := os.Open(path)
	if err != nil {
		s.internalError(w, err)
		return
	}
	defer f.Close()

	// Read forward keeping a ring of the last N lines. The file is bounded by
	// rotation, so this is simpler than seeking backwards and cannot mis-handle
	// a partial line at an arbitrary offset.
	ring := make([]string, 0, lines)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if len(ring) == lines {
			ring = ring[1:]
		}
		ring = append(ring, sc.Text())
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	for _, line := range ring {
		w.Write([]byte(line))
		w.Write([]byte("\n"))
	}
}

var _ = db.GlobalScope // jobStatus.Scope follows the same convention
