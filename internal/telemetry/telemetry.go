package telemetry

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Defaults for the rotated log file. Ten megabytes across five files is a
// couple of weeks of a busy server at this log volume, and it is small enough
// that nobody has to think about it on a media drive.
const (
	DefaultMaxBytes int64 = 10 << 20
	DefaultKeep           = 5

	// DefaultFileName is the log's name inside the data directory. The data
	// dir is already a volume in the container and already exists on macOS, so
	// the file needs no new configuration to land somewhere sensible.
	DefaultFileName = "tidecomb.log"

	// FileOff disables the log file, leaving stderr only. Spelled as a value
	// rather than an empty string because empty means "use the default path",
	// following the same empty-means-default convention as the library columns.
	FileOff = "off"
)

// level is the process-wide level, held in a LevelVar so it can be changed at
// runtime. That is not a convenience: the operator setting that overrides the
// flag is editable from the dashboard, and an admin turning on debug during an
// incident should not have to restart the server they are diagnosing.
var level = new(slog.LevelVar)

// configured is the level Init was given — the deployment's declared default,
// kept so that clearing the stored override restores it rather than leaving
// the level wherever the last override put it.
var configured slog.Level

// current holds what Init opened, so Close can release it and tests can reset.
var current struct {
	mu   sync.Mutex
	file *rotator
}

// Options configures Init.
type Options struct {
	// Level is the starting level. A settings override applied later through
	// SetLevel wins over it.
	Level slog.Level

	// File is the log file path. Empty means DefaultFileName inside DataDir;
	// FileOff means stderr only.
	File string

	// DataDir is where an empty File resolves against.
	DataDir string

	// MaxBytes and Keep bound the file. Zero means the defaults.
	MaxBytes int64
	Keep     int

	// JSON selects the JSON handler over the text one.
	JSON bool

	// Stderr is the always-on destination, injectable for tests.
	Stderr io.Writer
}

// Init installs the process logger and returns a closer for the log file.
//
// A file that cannot be opened is not fatal: logging to stderr and saying so is
// strictly better than refusing to start a media server because a log path is
// wrong, and the operator sees the complaint on the destination that works.
func Init(o Options) (io.Closer, error) {
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	configured = o.Level
	level.Set(o.Level)

	dests := []io.Writer{o.Stderr}
	var file *rotator
	if path := resolveFile(o); path != "" {
		var err error
		file, err = openRotator(path, o.MaxBytes, o.Keep)
		if err != nil {
			// Install the stderr-only logger first, so the warning lands.
			install(o.JSON, dests...)
			slog.Warn("logging to file disabled", "path", path, "err", err)
			return noopCloser{}, nil
		}
		dests = append(dests, file)
	}
	install(o.JSON, dests...)

	current.mu.Lock()
	current.file = file
	current.mu.Unlock()

	if file != nil {
		return file, nil
	}
	return noopCloser{}, nil
}

// resolveFile applies the empty-means-default and "off" rules.
func resolveFile(o Options) string {
	switch {
	case strings.EqualFold(o.File, FileOff):
		return ""
	case o.File != "":
		return o.File
	case o.DataDir != "":
		return filepath.Join(o.DataDir, DefaultFileName)
	default:
		return "" // nowhere sensible to put it; stderr only
	}
}

func install(asJSON bool, dests ...io.Writer) {
	w := io.MultiWriter(dests...)
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewTextHandler(w, opts)
	if asJSON {
		h = slog.NewJSONHandler(w, opts)
	}
	slog.SetDefault(slog.New(h))
}

// SetLevel changes the level for every subsequent record. Safe to call from a
// request handler: this is how the settings override is applied without a
// restart.
func SetLevel(l slog.Level) { level.Set(l) }

// Level reports the level in force.
func Level() slog.Level { return level.Level() }

// ResetLevel returns to the level Init was given, which is what clearing the
// stored override means.
func ResetLevel() { level.Set(configured) }

// LogFile reports the path being written to, or "" when logging to stderr
// only. The dashboard shows it so that "where are the logs" has one answer on
// every platform, which is the whole reason for having a file.
func LogFile() string {
	current.mu.Lock()
	defer current.mu.Unlock()
	if current.file == nil {
		return ""
	}
	return current.file.path
}

// ParseLevel maps the operator's vocabulary onto slog's levels. Unlike
// slog.Level.UnmarshalText it rejects the numeric forms ("WARN+2"), because
// this parses a flag and a stored setting, where a typo should be a clear
// error rather than a surprising level.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, fmt.Errorf("unknown log level %q (want debug, info, warn or error)", s)
}

// LevelNames are the accepted spellings, for flag help and the settings UI.
var LevelNames = []string{"debug", "info", "warn", "error"}

// Event names. The vocabulary is an API: these are rendered in the UI, will be
// queried, and are the join key to the metric each one increments. Adding a
// name is cheap; changing one breaks whatever is already reading it.
//
// Phase 0 emits them as a log field. Phase 1 gives them library_events rows —
// which is why the call sites already name their event rather than being
// revisited later.
const (
	EventWriteFailed   = "write_failed"   // a tag or chapter write was refused or errored
	EventWriteTorn     = "write_torn"     // the integrity check caught a short file
	EventConvertFailed = "convert_failed" // a photo conversion failed
	EventDeleteFailed  = "delete_failed"  // a delete left the library inconsistent
	EventMoveFailed    = "move_failed"    // a move or organize could not complete
	EventJobFailed     = "job_failed"     // a scheduled maintenance job errored
	// EventUploadFailed is the only event ingest adds, and it is a failure
	// like every other name here. There is deliberately no upload_succeeded:
	// backing up a camera roll would mint five thousand rows in one night,
	// which is how a vocabulary of failures turns into a write load. Volume
	// belongs in the daily rollup as a counter.
	EventUploadFailed = "upload_failed" // an upload was refused or could not be indexed
	// EventEncodeFailed is a per-file failure in an applied encoding
	// profile pass (video cutter item stage 5) — the re-encode itself
	// errored, or the retire/rename/reindex commit after it did.
	EventEncodeFailed = "encode_failed"
	// EventRepairFailed is a Repair file action (internal/server/repair.go)
	// that could not fix the file; the original is left untouched.
	EventRepairFailed = "repair_failed"
)

// Signal is one thing worth reporting.
//
// Event is a stable name and the join key across tiers — treat the vocabulary
// as an API, because it will be rendered in the UI and queried. An empty Event
// means "log only", which is the honest distinction between a developer detail
// and something a user can act on; it is not a missing field.
type Signal struct {
	Event   string     // stable name, e.g. "write_torn"; empty = log only
	Level   slog.Level // defaults to Error when a Signal carries an Err
	Library string     // "" = server-wide, matching the job_runs scope convention
	FileID  string
	Path    string // library-relative
	Detail  string // human-readable, the tool's own message where there is one
	Err     error
}

// EventSink receives the Signals that name an event, for the tier this package
// cannot implement itself: writing a library_events row needs internal/db, and
// telemetry is called from internal/tagwrite and internal/photoconvert, which
// have no business dragging the database in.
//
// So the server installs the sink and this package stays a leaf. Record must
// not block — it is called from request handlers — and must not fail loudly: a
// Signal that cannot be stored has already been logged, which is the tier that
// must never be lossy.
type EventSink interface {
	Record(Signal)
}

// Reporter renders Signals. A nil *Reporter is valid and logs without
// recording, which is what every test and every log-only caller wants.
type Reporter struct {
	sink EventSink
}

// NewReporter returns a Reporter feeding sink. A nil sink logs only.
func NewReporter(sink EventSink) *Reporter { return &Reporter{sink: sink} }

// Report renders a Signal: a log line always, and an event row when the Signal
// names an event and a sink is installed. Attaching the tiers here rather than
// at the call sites is the whole point of the type — a call site names what
// happened once, and gains the other renderings without being edited.
func (r *Reporter) Report(ctx context.Context, s Signal) {
	logSignal(ctx, s)
	if r != nil && r.sink != nil && s.Event != "" {
		r.sink.Record(s)
	}
}

// logSignal writes the log tier, which is never optional.
func logSignal(ctx context.Context, s Signal) {
	lvl := s.Level
	if lvl == 0 && s.Err != nil {
		lvl = slog.LevelError
	}
	attrs := make([]any, 0, 12)
	add := func(k, v string) {
		if v != "" {
			attrs = append(attrs, k, v)
		}
	}
	// Detail is not repeated as an attribute: it is already the message.
	add("event", s.Event)
	add("library", s.Library)
	add("file_id", s.FileID)
	add("path", s.Path)
	if s.Err != nil {
		attrs = append(attrs, "err", s.Err)
	}

	// The message is what a person reads; the event name is a field, and
	// repeating it as the message ("msg=write_failed event=write_failed")
	// wastes the one part of the line a human scans.
	msg := s.Detail
	if msg == "" {
		msg = s.Event
	}
	slog.Default().Log(ctx, lvl, msg, attrs...)
}

type noopCloser struct{}

func (noopCloser) Close() error { return nil }
