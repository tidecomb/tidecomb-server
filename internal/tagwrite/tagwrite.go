// Package tagwrite writes descriptive metadata back into MP4-container
// media files (video and m4a/m4b audio) by shelling out to kid3-cli.
//
// It is the write-side counterpart to internal/mp4tags (which reads the
// same atoms). kid3-cli edits the metadata atoms (moov.udta.meta.ilst)
// in place — but only once the file has padding beside them to absorb the
// edit. TagLib leaves ~1 KB of it behind the first time it writes a file;
// before that (and whenever an edit outgrows it) it shifts every byte after
// the tags instead, so the "one-field change on a multi-hundred-MB video is
// near-instant" property holds for every write except the first. Which write
// gets which treatment is measurable — see TagPadding and WriteSafe, and do
// not assume a tag edit costs the size of the tag. exiftool was
// evaluated first but its -overwrite_original copies the whole file to a
// temp and renames, which is seconds-to-minutes on large files and slow
// filesystems (e.g. exFAT). A native Go writer was rejected as too
// risky (moov box-size propagation + stco/co64 offset fixups). kid3-cli
// (TagLib) is the same tool the libraries were originally tagged with,
// including the 'rate' star-rating atom, so writes round-trip through
// internal/mp4tags exactly. kid3-cli is silent and exits 0 on success;
// it exits non-zero (or prints a message) on failure — with one known
// carve-out, see qtLocaleWarning below.
//
// catalog_number (a freeform `----` atom) is intentionally not editable here
// yet.
//
// The two catalog ids (Fields.MusicBrainzReleaseGroupID, ITunesCollectionID;
// TC-0228) are written to mp3, m4a/m4b and flac only, each under the kid3
// frame name internal/catalogid picks per format: the same name does not give
// the same key everywhere (flac turns Picard's name into a spaced Vorbis key),
// and TestCatalogIDRoundTrip pins what lands. A value is validated before any
// exec (ErrCatalogID). Writing a new key into a flac makes TagLib re-spell its
// other Vorbis keys in upper case; values are unchanged, and Vorbis keys are
// case-insensitive.
package tagwrite

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/catalogid"
	"github.com/tidecomb/tidecomb-server/internal/fsattr"
	"github.com/tidecomb/tidecomb-server/internal/keywords"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
)

// Fields is the set of editable tags. A nil pointer means "leave this
// tag unchanged"; a non-nil pointer means "write this value", where an
// empty string clears (removes) the tag. Rating is 0-5 stars, with 0
// clearing the rating; a nil Rating leaves it unchanged.
type Fields struct {
	Title       *string
	Artist      *string
	Album       *string
	AlbumArtist *string
	Genre       *string
	Comment     *string
	Date        *string
	Track       *string
	Rating      *int
	Keywords    *[]string // nil = leave unchanged; non-nil = replace the whole list (empty = clear)

	// Catalog ids (TC-0228), each in its own conventional tag for the
	// file's format (see internal/catalogid, which owns the names and the
	// per-format kid3 frame). mp3, m4a/m4b and flac only; a value must be
	// a lowercase UUID / 1-15 digits, or "" to remove the tag. Anything
	// else is refused with ErrCatalogID before kid3 runs.
	MusicBrainzReleaseGroupID *string
	ITunesCollectionID        *string
}

// ErrCatalogID reports a catalog id this package refused to write: an
// invalid value, or a format the id tags were not measured on.
var ErrCatalogID = errors.New("catalog id not written")

// Empty reports whether f requests no changes at all, so a caller can tell
// "nothing to write" from "write nothing". It mirrors photowrite.Fields.Empty,
// and exists for the same reason: a bulk edit over a mixed selection narrows
// the patch per kind, and a file left with no applicable fields must be
// reported as skipped rather than counted as updated.
func (f Fields) Empty() bool {
	return f.Title == nil && f.Artist == nil && f.Album == nil && f.AlbumArtist == nil &&
		f.Genre == nil && f.Comment == nil && f.Date == nil && f.Track == nil &&
		f.Rating == nil && f.Keywords == nil &&
		f.MusicBrainzReleaseGroupID == nil && f.ITunesCollectionID == nil
}

// catalogIDs pairs each requested id with its record field name.
func (f Fields) catalogIDs() [][2]string {
	var out [][2]string
	if f.MusicBrainzReleaseGroupID != nil {
		out = append(out, [2]string{catalogid.FieldMusicBrainzReleaseGroup, *f.MusicBrainzReleaseGroupID})
	}
	if f.ITunesCollectionID != nil {
		out = append(out, [2]string{catalogid.FieldITunesCollection, *f.ITunesCollectionID})
	}
	return out
}

// checkCatalogIDs refuses an id write before anything touches the file: an
// id for a format whose key mapping was not measured, or a value that is
// neither empty (remove) nor a valid id. The value goes inside kid3's
// command string, so this is also what keeps it to [0-9a-f-].
func (f Fields) checkCatalogIDs(path string) error {
	ids := f.catalogIDs()
	if len(ids) == 0 {
		return nil
	}
	if !catalogid.Supported(path) {
		return fmt.Errorf("%w: %s files do not carry catalog ids here", ErrCatalogID, filepath.Ext(path))
	}
	for _, id := range ids {
		if id[1] != "" && !catalogid.Valid(id[0], id[1]) {
			return fmt.Errorf("%w: %s %q is not a valid id", ErrCatalogID, id[0], id[1])
		}
	}
	return nil
}

// starPercent is the per-star value of the 'rate' atom's percent scale
// (5 stars = 100), matching the Kid3/MediaMonkey convention that
// internal/scan.ratingStars reads back.
const starPercent = 20

// Available reports whether kid3-cli can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("kid3-cli")
	return err == nil
}

// textFrame pairs one requested text edit with the kid3 frame name it is
// written to and the mp4tags.Tags field it reads back from. Keeping the
// three together is what stops the write and verify sides from drifting
// apart — both derive from Fields.textFrames.
type textFrame struct {
	frame string
	want  string
	got   func(*mp4tags.Tags) string
}

// textFrames returns the text edits requested in f, in the order commands
// writes them. path picks the catalog ids' frame names, which differ by
// format (catalogid.Frame); the other frames are the same everywhere. Track and Rating are deliberately absent: both are written
// but neither round-trips readably (track is a binary 'trkn' atom, rating
// is not a text field), so neither can verify a write. See verify.
func (f Fields) textFrames(path string) []textFrame {
	var out []textFrame
	add := func(frame string, v *string, got func(*mp4tags.Tags) string) {
		if v != nil {
			out = append(out, textFrame{frame: frame, want: *v, got: got})
		}
	}
	add("title", f.Title, func(t *mp4tags.Tags) string { return t.Title })
	add("artist", f.Artist, func(t *mp4tags.Tags) string { return t.Artist })
	add("album", f.Album, func(t *mp4tags.Tags) string { return t.Album })
	add("album artist", f.AlbumArtist, func(t *mp4tags.Tags) string { return t.AlbumArtist })
	add("genre", f.Genre, func(t *mp4tags.Tags) string { return t.Genre })
	add("comment", f.Comment, func(t *mp4tags.Tags) string { return t.Comment })
	add("date", f.Date, func(t *mp4tags.Tags) string { return t.Date })
	if f.Keywords != nil {
		// kid3's "keywords" frame is a comma-separated string; it round-trips
		// readably (mp4tags reads the atom back), so it verifies like the
		// other text frames. Join with the same separator scan splits on.
		joined := keywords.Join(*f.Keywords)
		out = append(out, textFrame{frame: "keywords", want: joined,
			got: func(t *mp4tags.Tags) string { return t.Keywords }})
	}
	// Catalog ids: freeform atoms in MP4, read back by their upper-cased
	// name (mp4tags keys Freeform that way); TXXX / Vorbis keys elsewhere,
	// read back by kid3 under the same frame name. An unsupported format
	// yields no frame; checkCatalogIDs has refused it before this runs.
	format := catalogid.FormatOf(path)
	for _, id := range f.catalogIDs() {
		frame := catalogid.Frame(format, id[0])
		if frame == "" {
			continue
		}
		key := strings.ToUpper(frame)
		out = append(out, textFrame{frame: frame, want: id[1],
			got: func(t *mp4tags.Tags) string { return t.Freeform[key] }})
	}
	return out
}

// commands builds the kid3-cli "set" command strings for the requested
// edits. Returns nil when no field is set, so callers can skip the exec.
func (f Fields) commands(path string) []string {
	var cmds []string
	for _, tf := range f.textFrames(path) {
		cmds = append(cmds, setCmd(tf.frame, tf.want))
	}
	if f.Track != nil {
		cmds = append(cmds, setCmd("track number", *f.Track))
	}
	if f.Rating != nil {
		// 0 (or negative) -> empty value clears the atom; otherwise
		// stars -> percent, written as the atom's string value.
		val := ""
		if *f.Rating > 0 {
			val = strconv.Itoa(*f.Rating * starPercent)
		}
		cmds = append(cmds, setCmd("rating", val))
	}
	return cmds
}

// setCmd renders a `set "<frame>" "<value>"` command for kid3-cli. The
// value is double-quoted with backslash and double-quote escaped, per
// kid3-cli's command tokenizer (spaces, apostrophes, & pass through).
func setCmd(frame, value string) string {
	return fmt.Sprintf(`set "%s" "%s"`, frame, escapeArg(value))
}

// getCmd renders a `get "<frame>"` command for kid3-cli. The frame is
// quoted for the same reason setCmd quotes it: several frame names contain
// a space ("album artist", "track number").
func getCmd(frame string) string {
	return fmt.Sprintf(`get "%s"`, escapeArg(frame))
}

// escapeArg escapes a value for kid3-cli's command tokenizer.
func escapeArg(v string) string {
	esc := strings.ReplaceAll(v, `\`, `\\`)
	return strings.ReplaceAll(esc, `"`, `\"`)
}

// Write applies the edits in f to the file at path, editing the metadata
// atoms in place. It is a no-op (nil error) when f requests no changes.
// kid3-cli is silent on success, so any output — or a non-zero exit — is
// treated as failure and wrapped (except the benign Qt locale warning
// stripped by isRealFailure).
func Write(path string, f Fields) error {
	if err := f.checkCatalogIDs(path); err != nil {
		return err
	}
	cmds := f.commands(path)
	if len(cmds) == 0 {
		return nil
	}
	if err := runKid3(path, cmds); err != nil {
		return err
	}
	return verify(path, f)
}

// Protection selects how hard a write works to leave the original file intact.
type Protection int

const (
	// WhenResizing copies only when the edit would rewrite the file whole.
	// This is the standard behaviour and is not optional: the check that
	// picks between the two paths costs 27 microseconds and does not scale
	// with the file, so there is no saving to be had by skipping it and
	// nothing to weigh against losing a video.
	WhenResizing Protection = iota

	// Always copies on every write, including edits that fit the padding and
	// therefore cannot move a byte of media. It exists for storage that is
	// actively misbehaving — the residual exposure it closes is a torn ~1 KB
	// overwrite of the tag region, which damages tags rather than media and
	// is repaired by writing the tags again. It costs a full copy per edit
	// (1.70s vs 285ms on a 1.26 GB video), so it is a troubleshooting
	// setting, not a safer default.
	Always
)

// WriteSafe writes the same tags as Write, but never leaves the original file
// damaged if the write does not complete.
//
// Write edits the file itself, which is safe only while TagLib is overwriting
// bytes that already exist. When the tags outgrow the padding beside them it
// shifts everything after the insertion point and lengthens the file instead —
// rewriting the whole file to store a star rating — and an interruption there
// (a USB enclosure dropping off the bus mid-write, 2026-08-15) leaves a moov
// whose sample tables are perfect and media data that ends early.
//
// So under WhenResizing the cost is spent exactly where the risk is. A file
// whose padding can absorb the edit is written directly: TagLib cannot move
// anything, so there is nothing to protect against, and this stays the instant
// path that makes re-rating a library bearable. A file that would be rewritten
// goes through a copy and an atomic rename, which costs one extra pass over an
// operation that was already rewriting every byte — and only until the file has
// padding, since TagLib leaves ~1 KB of it behind on the first write. In
// practice that is once per file, ever.
func WriteSafe(path string, f Fields, p Protection) (Route, error) {
	if err := f.checkCatalogIDs(path); err != nil {
		return "", err
	}
	if len(f.commands(path)) == 0 {
		return RouteInPlace, nil
	}
	if p == WhenResizing && fitsInPlace(path, f) {
		return RouteInPlace, Write(path, f)
	}
	return RouteCopy, writeViaCopy(path, f)
}

// Route is which path a write took.
//
// Returned rather than re-derived by the caller: asking fitsInPlace a second
// time would read the file's padding again and could disagree with what the
// write actually did, and a measurement that occasionally lies about which
// path it measured is worse than no measurement.
type Route string

const (
	RouteInPlace Route = "in_place" // overwrote the existing tag region; no media moved
	RouteCopy    Route = "copy"     // copied, tagged the copy, renamed it into place
)

// Bounds on how far an edit can grow the tag region. Both are deliberately
// generous: over-estimating costs one unnecessary copy, under-estimating
// hands a whole-file rewrite to the unprotected path, and only one of those
// can lose a video. atomOverhead covers an ilst atom that does not exist yet
// (its header, its 'data' box header, and that box's type/locale words) with
// room to spare for a freeform '----' atom's mean/name boxes; margin absorbs
// whatever else kid3 writes unasked, such as its encoder tag.
const (
	atomOverhead = 64
	growthMargin = 256
)

// growthBound returns an upper bound on the bytes this edit could add to the
// tag region, assuming every field is being written for the first time. The
// frame name is counted too: for the catalog ids it becomes a freeform
// atom's name box, longer than atomOverhead's allowance on its own.
func growthBound(path string, f Fields) int64 {
	bound := int64(growthMargin)
	for _, tf := range f.textFrames(path) {
		bound += int64(len(tf.want)+len(tf.frame)) + atomOverhead
	}
	if f.Track != nil {
		bound += atomOverhead
	}
	if f.Rating != nil {
		bound += atomOverhead
	}
	return bound
}

// fitsInPlace reports whether the file's existing padding can absorb the edit,
// making a direct write incapable of moving any media data.
//
// Non-MP4 files (mp3, Vorbis, Matroska — kid3 writes far more formats than
// this package can measure) always answer false: an unmeasurable file is
// treated as one that would be rewritten, because the alternative is to guess
// in the direction that loses data.
func fitsInPlace(path string, f Fields) bool {
	if !mp4tags.IsContainer(path) {
		return false
	}
	padding, err := mp4tags.TagPadding(path)
	if err != nil {
		return false
	}
	return padding >= growthBound(path, f)
}

// tempPrefix names the work file a protected write copies into. It is
// dot-prefixed so the scan walk never indexes it, and it is registered in
// remux.TempPrefixes so the scheduler's temp_sweep collects one the process
// died before removing — a temp here is as large as the media file it copies,
// so an unswept one is not a rounding error. TestTempPrefixIsSwept keeps the
// two in step.
const tempPrefix = ".tctag-"

// tagCopy is the tagging step of the protected path, indirected through a var
// so a test can stand in the failure this design exists for. A drive vanishing
// mid-write is not reproducible in a test suite; a function that truncates the
// copy and claims success is exactly what that looks like from here.
var tagCopy = Write

// writeViaCopy tags a copy of the file and renames it over the original.
//
// Mirrors internal/remux, for the same reasons: the temp sits beside the
// destination so the commit is a rename within one filesystem and therefore
// atomic, it is dot-prefixed so the scan walk never indexes it if the process
// dies first, and it keeps the real extension because TagLib picks its writer
// by name — a temp called ".tctag-123" would be edited by nothing at all.
func writeViaCopy(path string, f Fields) error {
	return writeViaCopyStep(path, func(tmp string) error { return tagCopy(tmp, f) })
}

// writeViaCopyStep is writeViaCopy with the edit as a function: it runs on the
// copy, and the copy replaces the original only if it returns nil and the copy
// is still whole. Tag edits and artwork share it, so there is one place that
// owns "the original survives whatever happened to the copy".
func writeViaCopyStep(path string, step func(tmp string) error) error {
	dir := filepath.Dir(path)

	// Captured before, applied after the rename: the temp is created 0600
	// with a fresh mtime, so without this an edit would make a video private
	// to the server user and destroy its modification date.
	restoreAttrs, _ := fsattr.PreserveTo(path, path)

	tmp, err := os.CreateTemp(dir, tempPrefix+"*"+filepath.Ext(path))
	if err != nil {
		return fmt.Errorf("tag write failed: creating temp copy: %w", err)
	}
	tmpName := tmp.Name()
	tmp.Close()

	committed := false
	defer func() {
		if !committed {
			os.Remove(tmpName)
		}
	}()

	if err := copyFile(path, tmpName); err != nil {
		return fmt.Errorf("tag write failed: copying %s: %w", filepath.Base(path), err)
	}
	// The copy carries the tags, the round-trip verify and the truncation
	// check with it — everything Write does, done where failure is harmless.
	if err := step(tmpName); err != nil {
		return err
	}
	// Checked again here, and not only inside the write: this is the last
	// moment before a damaged file would replace a good one, and the whole
	// point of this path is that the original survives whatever happened to
	// the copy. Costs a few header reads.
	if err := checkIntact(tmpName); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("tag write failed: replacing original: %w", err)
	}
	committed = true
	restoreAttrs()
	return nil
}

// copyFile copies src's contents onto an existing dst, syncing before it
// returns. The sync is the point: without it the rename can commit while the
// copy's bytes are still only in the page cache, which turns a crash into
// exactly the truncated file this whole path exists to prevent.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ApplyRaw sets the given frames (frame name -> raw value) in place via
// kid3-cli, without the round-trip verify or the star->percent rating
// conversion Write applies. It exists for tagnormalize to restore a hybrid
// file's authoritative tag values (read from its named ilst atoms) after an
// ffmpeg remux, which may re-derive them from the QuickTime keys table and
// always drops the star-rating atom. The "rating" frame's value is therefore
// the raw percent (e.g. "80"), matching what the atom holds and the scanner
// reads back. Empty-valued frames are skipped.
func ApplyRaw(path string, frames [][2]string) error {
	var cmds []string
	for _, fr := range frames {
		if fr[1] == "" {
			continue
		}
		cmds = append(cmds, setCmd(fr[0], fr[1]))
	}
	if len(cmds) == 0 {
		return nil
	}
	return runKid3(path, cmds)
}

// qtLocaleWarning matches the benign Qt startup warning kid3-cli prints to
// stderr when the process environment has no UTF-8 locale set (e.g. LANG
// unset in a minimal container — see the Dockerfile's LANG/LC_ALL). Qt
// auto-corrects to a UTF-8 locale regardless and the edit still completes
// and exits 0, so this text alone must not be mistaken for a write failure.
// Qt wraps this message to a fixed column width in its own text (observed
// mid-sentence, not just between sentences), so every space between words
// below is \s+ rather than a literal space.
var qtLocaleWarning = regexp.MustCompile(
	`Detected\s+locale\s+"[^"]*"\s+with\s+character\s+encoding\s+"[^"]*",\s+which\s+is\s+not\s+UTF-8\.\s*` +
		`Qt\s+depends\s+on\s+a\s+UTF-8\s+locale,\s+and\s+has\s+switched\s+to\s+"[^"]*"\s+instead\.\s*` +
		`If\s+this\s+causes\s+problems,\s+reconfigure\s+your\s+locale\.\s*` +
		`See\s+the\s+locale\(1\)\s+manual\s+for\s+more\s+information\.`,
)

// stripBenignWarnings removes the known-benign Qt locale warning from
// kid3-cli's trimmed combined output, returning whatever text remains. What
// remains (if anything) is the real signal: kid3-cli is silent and exits 0
// on success; it exits non-zero (or prints a message on a zero exit, e.g. a
// missing file) on failure, so any remaining text — regardless of exit
// code — indicates a genuine failure.
func stripBenignWarnings(msg string) string {
	return strings.TrimSpace(qtLocaleWarning.ReplaceAllString(msg, ""))
}

// qtWriteExts are the QuickTime container extensions TagLib/kid3 resolves to
// its (read-only) MOV handler: a tag write against one is a silent no-op even
// though the bytes are an MP4-compatible container mp4tags reads and edits
// fine. TagLib picks the writer purely by extension, so presenting the file
// under an MP4 extension (mp4AliasFor) makes its MP4 writer run instead. See
// TC-0001.
var qtWriteExts = map[string]bool{".mov": true, ".qt": true}

// mp4AliasFor returns a sibling path with an MP4 extension when path uses a
// QuickTime extension kid3 cannot author (else "", false). The alias sits in
// the same directory so the rename to and from it is atomic on one filesystem.
func mp4AliasFor(path string) (string, bool) {
	if qtWriteExts[strings.ToLower(filepath.Ext(path))] {
		return path + ".tctag.mp4", true
	}
	return "", false
}

// runKid3 executes kid3-cli with the given "set" commands against path.
//
// It is the single choke point for every kid3 invocation that writes.
// TagLib edits the same inode in place, which never disturbs permission
// bits, so the fsattr.Preserve call here is a defensive no-op rather than a
// load-bearing restore; mtime is deliberately left to advance (see
// internal/fsattr) rather than preserved, so a metadata-only edit is not
// invisible to a backup/sync tool keying change detection off it.
//
// "In place" means the same inode, NOT untouched media data: TagLib only
// overwrites the tags where the file has padding to absorb them, and
// otherwise shifts everything after the insertion point and lengthens the
// file. An iPhone MP4 carries an 8-byte 'free' box, so adding a star rating
// rewrites every byte of its mdat — 7.9 MB for a 17-second clip, and
// proportionally more for a feature-length video. Which is why the integrity
// check below is not paranoia: a rewrite that does not fully land damages the
// media, not just the tags.
//
// QuickTime-extension files (.mov) are edited under a temporary MP4-extension
// name: kid3 has no MOV writer and no-ops otherwise, but edits the atoms in
// place (same inode), so renaming the file to a `.mp4` sibling, editing, and
// renaming back leaves the bytes tagged and the original name intact. Rename
// (not a hardlink) is used so it also works on filesystems without hardlinks
// such as exFAT removable drives.
func runKid3(path string, cmds []string) error {
	if alias, ok := mp4AliasFor(path); ok {
		if err := os.Rename(path, alias); err != nil {
			return fmt.Errorf("kid3-cli write failed: aliasing %s for edit: %w",
				filepath.Ext(path), err)
		}
		orig := path
		defer func() { _ = os.Rename(alias, orig) }()
		path = alias
	}

	// Before the edit, in the same invocation: see id3.go.
	carry, err := NeedsID3v1Carry(path)
	if err != nil {
		return err
	}
	if carry {
		cmds = append([]string{carryID3v1}, cmds...)
	}

	args := make([]string, 0, len(cmds)*2+1)
	for _, c := range cmds {
		args = append(args, "-c", c)
	}
	args = append(args, path)

	// Measured before the write, so afterwards we can tell "this write broke
	// the file" from "the file arrived broken". Refusing is the useful answer:
	// tags cannot restore missing media data, so writing them would produce a
	// tagged broken file and a misleading error.
	if err := checkIntactBefore(path); err != nil {
		return err
	}

	restore, _ := fsattr.Preserve(path)
	defer restore()

	out, err := exec.Command("kid3-cli", args...).CombinedOutput()
	msg := stripBenignWarnings(string(out))
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("kid3-cli write failed: %s", msg)
	}
	if msg != "" {
		return fmt.Errorf("kid3-cli write failed: %s", msg)
	}
	return checkIntact(path)
}

// ErrIncomplete reports that the file was ALREADY short before this write —
// its box chain overran the end of the file when we opened it.
//
// Distinct from ErrTorn, and the distinction is the point. Without the
// pre-check, editing a file that some interrupted copy truncated years ago
// would run the write, find the file short afterwards, and report a torn
// write: it would blame the user's drive for damage that predates the edit,
// and fire an alert that is supposed to mean "your storage is losing writes
// right now". The check that makes ErrTorn trustworthy is this one.
var ErrIncomplete = errors.New("this file is already incomplete")

// ErrTorn reports that a write left the file shorter than its own box chain
// declares — media data lost, not just tags.
//
// Exported so the caller can tell it apart from an ordinary write failure: the
// two need different words for the user (one says "try again", the other says
// "restore from a backup") and they are different events. Everything else from
// this package is a failure that changed nothing.
var ErrTorn = errors.New("the tag write did not complete")

// checkIntact confirms the write left a whole file behind.
//
// kid3 exiting 0 says the tag edit was issued, not that the bytes it moved
// all landed: a rating write on an exFAT volume (2026-08-15) grew the moov by
// 987 bytes, shifted the mdat to match, and then never extended the file, so
// the media ended 987 bytes early. Nothing downstream could see it — the
// round-trip verify below re-reads the tags, which were perfect, and a
// rating-only edit skips that check entirely — so the server reported success
// and re-indexed a file whose last seconds no longer decode.
//
// Only MP4 containers are checked: the box chain is what makes the shortfall
// measurable, and the other formats kid3 writes (mp3, Vorbis, Matroska) carry
// no equivalent declaration. A file that cannot be re-opened is reported as
// written — the write may well have succeeded, and the caller finding out
// from a failed read is worse than not checking.
func checkIntactBefore(path string) error {
	if !mp4tags.IsContainer(path) {
		return nil
	}
	missing, err := mp4tags.MissingBytes(path)
	if err != nil || missing == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s ends %d bytes before its own index says it should, "+
		"so part of the media is already missing — restore it from a backup; "+
		"tagging cannot bring the missing data back",
		ErrIncomplete, filepath.Base(path), missing)
}

func checkIntact(path string) error {
	if !mp4tags.IsContainer(path) {
		return nil
	}
	missing, err := mp4tags.MissingBytes(path)
	if err != nil || missing == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s now ends %d bytes early and its media data is "+
		"damaged — restore this file from a backup (check the filesystem: this "+
		"is what a torn write looks like)",
		ErrTorn, filepath.Base(path), missing)
}

// errWriteNoEffect is returned when a write was issued without error but
// none of the requested text fields can be read back afterwards.
var errWriteNoEffect = fmt.Errorf(
	"metadata write did not take effect — the file's tag format may not be writable by kid3")

// verify re-reads the file and confirms the edit actually landed. kid3-cli
// exits 0 with no output even when it silently writes nothing — notably on
// QuickTime keys-format files, whose ilst TagLib cannot author (see
// TC-0001). Without this check a
// no-op would be reported to the caller as success.
//
// The re-read is dispatched on the container, because kid3 writes far more
// formats than internal/mp4tags reads. Using the ilst parser unconditionally
// made every successful non-MP4 write (mp3/flac/ogg/mkv) report as a failure:
// ParseFile is deliberately tolerant of malformed boxes, so on an mp3 it
// returns empty tags and a nil error rather than refusing, and every field
// then compared against "". See TC-0008.
//
// To avoid false failures from per-atom quirks (e.g. a known genre stored as
// the numeric 'gnre' atom, which mp4tags doesn't surface), either path
// requires only that at least one of the requested, readable text fields
// round-trips; zero landing means the write did not take effect.
func verify(path string, f Fields) error {
	frames := f.textFrames(path)
	if len(frames) == 0 {
		return nil // only rating/track requested — neither is verifiable
	}
	if mp4tags.IsContainer(path) {
		return verifyILST(path, frames)
	}
	return verifyKid3(path, frames)
}

// verifyILST confirms an MP4-container write via the native ilst parser.
func verifyILST(path string, frames []textFrame) error {
	t, err := mp4tags.ParseFile(path)
	if err != nil {
		return nil // cannot re-read; don't reject a write that may have succeeded
	}
	for _, tf := range frames {
		if tf.got(t) == tf.want {
			return nil
		}
	}
	return errWriteNoEffect
}

// verifyKid3 confirms a non-MP4 write by reading the tags back through
// kid3-cli, the same tool that wrote them — ID3, Vorbis comments and
// Matroska tags all round-trip through it, and internal/mp4tags reads none
// of them.
//
// Fields are read one per exec and the first match wins, because kid3-cli
// emits *no line at all* for an absent tag: several "get" commands in one
// invocation cannot be mapped back onto the fields that produced them. The
// short-circuit means the common case still costs a single exec, and only
// the genuine-failure path pays for one per field.
func verifyKid3(path string, frames []textFrame) error {
	for _, tf := range frames {
		got, err := readTag(path, tf.frame)
		if err != nil {
			// Same precedent as the ilst path: an unreadable file is not
			// evidence that the write failed.
			return nil
		}
		if got == tf.want {
			return nil
		}
	}
	return errWriteNoEffect
}

// ReadRating reads a file's raw star-rating value via kid3-cli, returning
// the empty string when it has none.
//
// The value is raw and format-specific — the ID3 POPM byte, the Vorbis or
// Matroska RATING string, the ASF WM/SharedUserRating — deliberately not
// normalized to stars, so a caller re-applying it with ApplyRaw round-trips
// exactly what the source held.
//
// This costs a process per call and so must not be used from the scan's
// metadata phase, which has native parsers (internal/mp4tags, internal/id3)
// precisely to avoid that. It exists for one-file-at-a-time operations that
// already spawn ffmpeg, where the breadth of formats kid3 reads is worth
// more than the process.
func ReadRating(path string) (string, error) {
	v, err := readTag(path, "rating")
	if err != nil {
		return "", err
	}
	// kid3 spells "no rating" as an empty value in some formats and as the
	// spec's "unknown" 0 in others.
	if v == "0" {
		return "", nil
	}
	return v, nil
}

// readTag reads a single frame's value back via kid3-cli, returning the
// empty string when the tag is absent.
//
// It deliberately does not go through runKid3, for two reasons: runKid3
// wraps the exec in fsattr.Preserve, which is a write-side concern a read
// must not incur, and it merges stderr into stdout — which would splice the
// Qt locale warning into the returned tag value. Stderr is captured
// separately here and passed through the same stripBenignWarnings carve-out.
func readTag(path, frame string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("kid3-cli", "-c", getCmd(frame), path)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	msg := stripBenignWarnings(stderr.String())
	if runErr != nil {
		if msg == "" {
			msg = runErr.Error()
		}
		return "", fmt.Errorf("kid3-cli read failed: %s", msg)
	}
	if msg != "" {
		return "", fmt.Errorf("kid3-cli read failed: %s", msg)
	}
	// kid3-cli terminates the value with a newline; a tag's own trailing
	// whitespace is left intact so it can be compared byte-for-byte.
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

// coverExts are the containers WriteCover is measured on (TC-0187): mp3
// (ID3 APIC), m4a/m4b (MP4 covr) and flac (PICTURE block). kid3 writes more,
// and they are refused rather than written unmeasured: ogg/opus carry a
// base64 block inside a Vorbis comment, wav an ID3 chunk, wma its own frame.
var coverExts = map[string]bool{".mp3": true, ".m4a": true, ".m4b": true, ".flac": true}

// CoverSupported reports whether WriteCover may write path's artwork, by
// extension, because it must answer before the file is opened.
func CoverSupported(path string) bool {
	return coverExts[strings.ToLower(filepath.Ext(path))]
}

// WriteCover embeds the image at imagePath as path's artwork, replacing the
// file's only picture or adding one to a file that has none.
//
// **It is the caller's job to refuse a file with several pictures.** kid3's
// `set picture` is not type-aware: it removes the FIRST picture frame, whatever
// its type, and appends the new one last, typed "front". Measured 2026-11-14 on
// kid3-cli 3.10.1 for mp3, m4a and flac: with [back, front] it replaced the
// back cover and left two front covers; with [other, front, back] it replaced
// "other". With zero or one picture it does exactly the right thing, and tags,
// ID3 version (2.3 stays 2.3) and the audio stream (md5 of the decoded audio)
// are untouched.
//
// **Always the protected route** (a copy, tagged, renamed over the original):
// a picture is far larger than any tag padding, so the write rewrites the file
// whole, which is exactly the case WriteSafe exists for. verify, when not nil,
// runs on the tagged copy BEFORE it replaces the original, so a write that did
// not take effect (kid3 exits 0 and prints nothing even when it wrote nothing)
// fails without touching the file.
//
// imagePath must be a file the server itself created: it goes inside kid3's
// command string, so a quote, backslash or newline in it is refused.
func WriteCover(path, imagePath string, verify func(tmp string) error) (Route, error) {
	return WriteCovers(path, []string{imagePath}, verify)
}

// WriteCovers is WriteCover for a file with several pictures: given exactly as
// many images as the file has pictures, they replace them all, in order. Each
// `set picture` removes the first and appends its own last, so the number of
// pictures never grows past the one a file without any gets.
func WriteCovers(path string, imagePaths []string, verify func(tmp string) error) (Route, error) {
	var cmds []string
	for _, p := range imagePaths {
		if strings.ContainsAny(p, "'\\\"\n\r") {
			return "", fmt.Errorf("kid3-cli write failed: unusable image path")
		}
		cmds = append(cmds, fmt.Sprintf("set picture:'%s' ''", p))
	}
	err := writeViaCopyStep(path, func(tmp string) error {
		if err := runKid3(tmp, cmds); err != nil {
			return err
		}
		if verify != nil {
			return verify(tmp)
		}
		return nil
	})
	return RouteCopy, err
}
