// Package similar finds perceptually similar media — resized, re-encoded or
// re-formatted copies of one original — by driving the czkawka_cli binary.
//
// It is the complement to the exact-duplicate finder built on csig
// (internal/scan/csig.go, search.Duplicates): csig groups byte-identical
// files as a pure index query with zero file reads, but a photo exported at
// another size, a video re-encoded at a lower bitrate, or a song ripped twice
// differ in every byte and in length, so no content signature can ever group
// them. Catching those needs perceptual hashing over decoded pixels and
// sampled frames, which is what czkawka does.
//
// czkawka is a separate MIT-licensed Rust program (the CLI frontend of
// github.com/qarmin/czkawka; its GUI siblings Krokiet and Cedinia are GPL and
// are not used here). It is exec'd, not linked — the same arrangement we
// already have with ffmpeg, exiftool and kid3-cli, and the arrangement our
// pure-Go CGO-free build requires.
//
// This package does no database work and knows nothing about libraries: it
// takes directories and returns groups of absolute filesystem paths. Mapping
// those back to library-relative paths and record ids is the caller's job.
package similar

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// Binary is the czkawka executable name, looked up on PATH like every other
// external tool we drive. There is deliberately no configurable path.
const Binary = "czkawka_cli"

// Exclusion globs applied to every run. czkawka walks the filesystem itself
// and, unlike our scan walk (internal/scan), has no rule about dot
// directories, so without these it happily indexes each library's own
// .tc-trash/ and offers already-deleted files as similarity matches. The
// second glob generalizes that to any dot directory, which is exactly the set
// our index refuses to hold — a path we could never map back to a record id
// anyway. Verified against czkawka 12.0.1: these do not match ordinary
// library paths.
//
// ⚠️ czkawka matches -E against the full path, not the part below -d, so
// the dot-directory glob also matches a library whose own base sits under a
// dot directory (~/.local/media, a /mnt/.snapshots path) and excludes all of
// it. Args drops that glob when any Dirs entry has a dot component; the
// dot directories inside are then walked, but their files are not indexed,
// so Resolve drops them as unindexed rather than offering them.
const (
	trashGlob  = "*/.tc-trash/*"
	dotDirGlob = "*/.*/*"
)

// exitCodeFound is czkawka's "success, and matches were found" status. It is
// not an error, and is the single sharpest edge in this integration: a plain
// cmd.Run() reads it as failure, so every successful scan that actually found
// something would look broken. Run passes -W (--ignore-error-code-on-found)
// so this never reaches us, and treats it as success if it somehow does.
const exitCodeFound = 11

// maxToolMessage bounds how much of czkawka's stderr we fold into an error.
const maxToolMessage = 400

// Kinds, in our vocabulary. czkawka names two of the three differently, which
// subcommand translates; callers pass the file kind they already have
// (doc.type / config.MediaType), never czkawka's name.
const (
	KindPhoto = "photo"
	KindVideo = "video"
	KindAudio = "audio"
)

// ErrUnsupportedKind is returned for a kind with no czkawka equivalent —
// notably "mixed", which is a library type, not a file kind.
var ErrUnsupportedKind = errors.New("similar: unsupported kind")

// ErrNotInstalled is returned by Run when czkawka_cli is not on PATH. It is a
// sentinel so callers can report "tool not installed" as a state rather than
// a failure, the way the HEIC path treats a missing heif-convert.
var ErrNotInstalled = errors.New("similar: " + Binary + " not found on PATH")

// subcommand maps one of our file kinds to czkawka's subcommand name.
// czkawka calls photos "image" and audio "music"; only video agrees.
func subcommand(kind string) (string, bool) {
	switch kind {
	case KindPhoto:
		return "image", true
	case KindVideo:
		return "video", true
	case KindAudio:
		return "music", true
	}
	return "", false
}

// Options configures one scan. The zero value of each tuning field means
// "czkawka's default" — we deliberately do not restate its defaults here, so
// an upstream change in what counts as a sensible tolerance reaches us.
type Options struct {
	// Kind is the media kind to compare: photo, video or audio.
	Kind string
	// Dirs are absolute directories to scan. Several may be passed in one
	// run, which is how a scan spans libraries and finds cross-library
	// matches — the thing the whole feature is for.
	Dirs []string
	// Exclude are extra globs matched against the full path, in addition to
	// the trash and dot-directory globs always applied.
	Exclude []string
	// MinSize/MaxSize bound the files considered, in bytes.
	MinSize, MaxSize int64
	// Threads is the worker count; 0 means all available cores.
	Threads int

	// MaxDifference is the perceptual distance tolerance for photos (0-40;
	// czkawka's default is 5). Higher is more permissive.
	MaxDifference int
	// HashSize is the perceptual hash resolution for photos: 8, 16, 32 or 64.
	HashSize int
	// HashAlg is the photo hash algorithm (Gradient, Mean, Blockhash,
	// VertGradient, DoubleGradient, Median).
	HashAlg string
	// IgnoreSameSize and IgnoreSameResolution drop groups whose members
	// agree on size or on dimensions — those are already exact-duplicate
	// territory, which csig covers for free.
	IgnoreSameSize, IgnoreSameResolution bool

	// Tolerance is the frame-difference threshold for video (0-20;
	// czkawka's default is 10).
	Tolerance int
	// ScanDuration is how many seconds of each video are sampled.
	ScanDuration int

	// MusicSimilarity is the comma-separated list of tag fields that must
	// agree for audio, e.g. "track_title,track_artist".
	MusicSimilarity string
	// ApproximateComparison tolerates minor tag variations.
	ApproximateComparison bool

	// Progress, when non-nil, receives czkawka's own progress reporting —
	// pass os.Stderr. It is deliberately an *os.File rather than an
	// io.Writer: os/exec hands a *os.File to the child as a file
	// descriptor, and czkawka's progress bar draws only when that
	// descriptor is a terminal. Any other writer becomes a pipe, the bar
	// silently disables itself, and a scan that runs for hours reports
	// nothing at all.
	//
	// Leave it nil for non-interactive callers (the server), which get the
	// output captured for diagnostics instead.
	Progress *os.File
}

// Available reports whether czkawka_cli can be found on PATH.
func Available() bool {
	_, err := exec.LookPath(Binary)
	return err == nil
}

// Args builds the full czkawka_cli argument vector for a scan writing its
// JSON to out. It is a pure function of its inputs — no exec, no filesystem —
// so the exact command line is unit-testable, the way search.BuildWhere is.
func Args(o Options, out string) ([]string, error) {
	sub, ok := subcommand(o.Kind)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedKind, o.Kind)
	}
	if len(o.Dirs) == 0 {
		return nil, errors.New("similar: no directories to scan")
	}
	if out == "" {
		return nil, errors.New("similar: no output file")
	}

	args := []string{sub}
	for _, d := range o.Dirs {
		args = append(args, "-d", d)
	}
	// -E takes exactly one value per flag despite what the tool's own
	// examples suggest; passing several after one -E is a usage error.
	excludes := []string{trashGlob}
	if !anyUnderDotDir(o.Dirs) {
		excludes = append(excludes, dotDirGlob)
	}
	for _, g := range append(excludes, o.Exclude...) {
		args = append(args, "-E", g)
	}

	// -C writes compact JSON, which is the only output we parse, and -N
	// suppresses the human-readable dump of the same results.
	//
	// -M is deliberately NOT passed. It silences czkawka's messages,
	// warnings and critical errors — which are the only account of why a
	// run went wrong, and which it writes to stdout, not stderr. Silencing
	// them leaves nothing but an exit status to report. -N keeps stdout
	// bounded on its own, since the result list is the only bulky thing on it.
	//
	// -W normalizes the "found something" exit code to 0; see exitCodeFound.
	args = append(args, "-C", out, "-N", "-W")

	if o.Threads > 0 {
		args = append(args, "-T", strconv.Itoa(o.Threads))
	}
	if o.MinSize > 0 {
		args = append(args, "-m", strconv.FormatInt(o.MinSize, 10))
	}
	if o.MaxSize > 0 {
		args = append(args, "-i", strconv.FormatInt(o.MaxSize, 10))
	}

	switch o.Kind {
	case KindPhoto:
		if o.MaxDifference > 0 {
			args = append(args, "-s", strconv.Itoa(o.MaxDifference))
		}
		if o.HashSize > 0 {
			args = append(args, "-c", strconv.Itoa(o.HashSize))
		}
		if o.HashAlg != "" {
			args = append(args, "-g", o.HashAlg)
		}
		if o.IgnoreSameSize {
			args = append(args, "-J")
		}
		if o.IgnoreSameResolution {
			args = append(args, "-Z")
		}
	case KindVideo:
		if o.Tolerance > 0 {
			args = append(args, "-t", strconv.Itoa(o.Tolerance))
		}
		if o.ScanDuration > 0 {
			args = append(args, "-A", strconv.Itoa(o.ScanDuration))
		}
		if o.IgnoreSameSize {
			args = append(args, "-J")
		}
		if o.IgnoreSameResolution {
			args = append(args, "-Z")
		}
	case KindAudio:
		if o.MusicSimilarity != "" {
			args = append(args, "-z", o.MusicSimilarity)
		}
		if o.ApproximateComparison {
			args = append(args, "-a")
		}
	}
	return args, nil
}

// anyUnderDotDir reports whether any directory has a dot-named component,
// which dotDirGlob would match for every file beneath it. Lexical only: Args
// stays a pure function with no filesystem access.
func anyUnderDotDir(dirs []string) bool {
	for _, d := range dirs {
		for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(d)), "/") {
			if strings.HasPrefix(part, ".") && part != "." && part != ".." {
				return true
			}
		}
	}
	return false
}

// Run executes one scan and returns the groups it found. A nil result with a
// nil error means the scan completed and found nothing.
//
// cacheDir is where czkawka keeps its perceptual-hash cache; passing a stable
// directory (our data dir) is what makes the second scan of a library
// dramatically cheaper than the first, since unchanged files keep their
// hashes. Pass "" to leave the tool's own default in place.
func Run(ctx context.Context, o Options, cacheDir string) ([]Group, error) {
	if !Available() {
		return nil, ErrNotInstalled
	}
	// czkawka writes JSON to a file rather than stdout, so we need somewhere
	// to put it. It is an intermediate, never a durable artifact: for video
	// each entry carries its full visual signature (tens of KiB per file),
	// which we drop on parse.
	tmp, err := os.CreateTemp("", "tc-similar-*.json")
	if err != nil {
		return nil, fmt.Errorf("similar: temp file: %w", err)
	}
	out := tmp.Name()
	tmp.Close()
	defer os.Remove(out)

	args, err := Args(o, out)
	if err != nil {
		return nil, err
	}

	// CommandContext, not Command: a scan over a real library runs for
	// minutes and has to be interruptible at shutdown, the same reason
	// internal/remux uses it.
	cmd := nice.CommandContext(ctx, Binary, args...)
	if cacheDir != "" {
		cmd.Env = append(os.Environ(),
			"CZKAWKA_CACHE_PATH="+cacheDir,
			// The CLI stores no config, but point it at a writable path
			// anyway so it never reaches for $HOME in a container.
			"CZKAWKA_CONFIG_PATH="+filepath.Join(cacheDir, "config"),
		)
	}
	// czkawka splits its output the opposite way round from most tools:
	// messages, warnings and critical errors go to STDOUT, while STDERR
	// carries only the progress bar. So stdout is what we capture for
	// diagnostics, and stderr is what a terminal has to own for the bar to
	// render.
	var toolOut bytes.Buffer
	cmd.Stdout = &toolOut
	if o.Progress != nil {
		cmd.Stderr = o.Progress
	} else {
		// Same writer for both: os/exec then serializes the two streams
		// onto one goroutine, so sharing the buffer is safe.
		cmd.Stderr = &toolOut
	}

	if err := cmd.Run(); err != nil {
		// Cancellation is the caller's own doing, not a tool failure.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != exitCodeFound {
			return nil, fmt.Errorf("%s %s: %s", Binary, o.Kind, toolMessage(toolOut.String(), err))
		}
		// exit 11 with -W should be unreachable, but it means success.
	}
	// A failure to start at all — an unreadable directory, say — is
	// reported as a CRITICAL ERROR and still exits 0. Without this check it
	// would read as a successful scan that happened to find nothing.
	if msg := criticalError(toolOut.String()); msg != "" {
		return nil, fmt.Errorf("%s %s: %s", Binary, o.Kind, msg)
	}

	groups, err := parseFile(out, o.Kind)
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// toolMessage renders czkawka's own complaint, falling back to the bare exit
// error when it said nothing. A tool that fails silently leaves the user with
// "exit status 1" and no explanation, which is why -M is not passed.
func toolMessage(output string, err error) string {
	msg := strings.TrimSpace(stripBanners(output))
	if msg == "" {
		return err.Error()
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > maxToolMessage {
		msg = msg[:maxToolMessage] + "…"
	}
	return msg
}

// criticalError returns the body of czkawka's CRITICAL ERROR section, or ""
// when there is none. czkawka frames each kind of message in a banner of
// dashes:
//
//	------------------------------CRITICAL ERROR---------------------------
//	Cannot start scan, because all included paths do not exist
//	--------------------------END OF CRITICAL ERROR------------------------
func criticalError(output string) string {
	const marker = "CRITICAL ERROR"
	var body []string
	inside := false
	for _, ln := range strings.Split(output, "\n") {
		banner := isBanner(ln)
		switch {
		case banner && strings.Contains(ln, "END OF "+marker):
			inside = false
		case banner && strings.Contains(ln, marker):
			inside = true
		case inside && !banner:
			if t := strings.TrimSpace(ln); t != "" {
				body = append(body, t)
			}
		}
	}
	return strings.Join(body, "; ")
}

// stripBanners drops czkawka's dashed section rules, keeping the text.
func stripBanners(output string) string {
	var keep []string
	for _, ln := range strings.Split(output, "\n") {
		if !isBanner(ln) {
			keep = append(keep, ln)
		}
	}
	return strings.Join(keep, "\n")
}

func isBanner(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "---")
}
