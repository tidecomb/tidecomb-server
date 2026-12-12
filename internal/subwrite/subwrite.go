// Package subwrite writes a transcript into an MP4-container file as a
// mov_text (3GPP Timed Text) track, by remuxing with ffmpeg.
//
// It is the storage half of speech-to-text; internal/whisper is the engine
// half, and the two do not import each other. This one knows nothing about
// how a transcript was produced, which is what would let a user-supplied
// SRT take the same path later.
//
// The transcript lives in the file rather than in the database on purpose:
// the metadata is the product, the index is disposable, and hours of
// compute must not be destroyed by a rescan. It is the same argument that
// puts ratings and titles in the file.
//
// # This rewrites the whole file
//
// mov_text is a track, so adding one is a full remux — a multi-gigabyte
// file is copied. It is a stream copy, never a re-encode, so it is
// I/O-bound rather than CPU-bound, but the cost is real and it is why
// transcription is a deliberate user action and never something a scan
// does. size, mtime and csig all change, so the caller MUST re-state and
// re-extract the record in the same operation — see reindexConverted in
// internal/scan/convert.go for the precedent.
package subwrite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/mp4tags"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
)

// HandlerName is written into the track's mov 'hdlr' box, and is how this
// server recognises its own work.
//
// This answers the "how is a track recognised as ours" question directly:
// ffmpeg's default for a subtitle track is "SubtitleHandler", so anything
// carrying that — or any other value — was not written here and is treated
// as the user's own data. Verified to round-trip through the mov muxer and
// back out of ffprobe.
//
// ⚠️ Changing this string orphans every track already written: an existing
// transcript would start reading as a foreign one, and re-transcribing
// would refuse rather than replace. It changed once, in the rename
// (TC-0181), and the maintainer's existing tracks were re-saved under it.
// Recognise ownership through IsOurs.
const HandlerName = "Tidecomb transcript"

// IsOurs reports whether a track's handler name marks it as written here.
func IsOurs(handler string) bool {
	return handler == HandlerName
}

// UnknownLanguage is mov's code for "not stated". It is what an
// unrecognised or absent language becomes, and it is also what ffmpeg
// itself writes by default.
const UnknownLanguage = "und"

var (
	// ErrUnsupportedContainer: mov_text is an MP4-family construct. The
	// error names tidecomb convert, because for an .avi or .mkv that is the
	// honest next step rather than a limitation to shrug at.
	ErrUnsupportedContainer = errors.New("subwrite: only MP4-family files can carry a transcript")

	// ErrForeignSubtitles: the file already has a subtitle track this
	// server did not write. A user's subtitles are their data; refusing is
	// the whole point, and there is deliberately no force flag here.
	ErrForeignSubtitles = errors.New("subwrite: this file already has a subtitle track that was not written here")

	// ErrNoCues: nothing to write. Muxing an empty track rewrites a
	// possibly enormous file to add nothing, and would make a failed
	// transcription look like a successful one.
	ErrNoCues = errors.New("subwrite: no cues to write")

	// ErrTrackNotFound: WriteTrack was asked to replace a subtitle track
	// ordinal the file does not have. Distinct from ErrForeignSubtitles —
	// this is a bad request, not a refusal to touch someone's data.
	ErrTrackNotFound = errors.New("subwrite: no subtitle track at that index")
)

// mp4Exts are the containers that can carry a mov_text track.
//
// ⚠️ Deliberately the same set as internal/scan's own mp4Exts, kept as a
// second copy rather than shared because importing internal/scan here
// would invert the dependency (scan is the pipeline; this is a leaf
// writer). TestMP4ExtsMatchScan in internal/scan asserts the two agree, so
// a divergence is a build failure rather than a silent bug.
var mp4Exts = map[string]bool{
	".m4a": true, ".m4b": true, ".m4v": true, ".mov": true, ".mp4": true,
}

// movLang maps the ISO 639-1 codes whisper reports onto the three-letter
// codes the mov muxer stores.
//
// ⚠️ This is not cosmetic. ffmpeg **silently drops** a two-letter language
// tag — passing "en" produces a track with no language at all, with no
// warning and no error — so without this every transcript would lose its
// language. Verified empirically, not assumed.
//
// Generated from whisper.cpp's own g_lang table (100 languages) joined
// against the Library of Congress ISO 639-2 registry, preferring the
// terminological code. Three needed hand-resolution: "haw" and "yue" are
// already three-letter in whisper and pass through unchanged, and "jw" is
// whisper's deprecated spelling of Javanese, whose current code is "jv".
var movLang = map[string]string{
	"af":  "afr", // afrikaans
	"am":  "amh", // amharic
	"ar":  "ara", // arabic
	"as":  "asm", // assamese
	"az":  "aze", // azerbaijani
	"ba":  "bak", // bashkir
	"be":  "bel", // belarusian
	"bg":  "bul", // bulgarian
	"bn":  "ben", // bengali
	"bo":  "bod", // tibetan
	"br":  "bre", // breton
	"bs":  "bos", // bosnian
	"ca":  "cat", // catalan
	"cs":  "ces", // czech
	"cy":  "cym", // welsh
	"da":  "dan", // danish
	"de":  "deu", // german
	"el":  "ell", // greek
	"en":  "eng", // english
	"es":  "spa", // spanish
	"et":  "est", // estonian
	"eu":  "eus", // basque
	"fa":  "fas", // persian
	"fi":  "fin", // finnish
	"fo":  "fao", // faroese
	"fr":  "fra", // french
	"gl":  "glg", // galician
	"gu":  "guj", // gujarati
	"ha":  "hau", // hausa
	"haw": "haw", // hawaiian
	"he":  "heb", // hebrew
	"hi":  "hin", // hindi
	"hr":  "hrv", // croatian
	"ht":  "hat", // haitian creole
	"hu":  "hun", // hungarian
	"hy":  "hye", // armenian
	"id":  "ind", // indonesian
	"is":  "isl", // icelandic
	"it":  "ita", // italian
	"ja":  "jpn", // japanese
	"jw":  "jav", // javanese
	"ka":  "kat", // georgian
	"kk":  "kaz", // kazakh
	"km":  "khm", // khmer
	"kn":  "kan", // kannada
	"ko":  "kor", // korean
	"la":  "lat", // latin
	"lb":  "ltz", // luxembourgish
	"ln":  "lin", // lingala
	"lo":  "lao", // lao
	"lt":  "lit", // lithuanian
	"lv":  "lav", // latvian
	"mg":  "mlg", // malagasy
	"mi":  "mri", // maori
	"mk":  "mkd", // macedonian
	"ml":  "mal", // malayalam
	"mn":  "mon", // mongolian
	"mr":  "mar", // marathi
	"ms":  "msa", // malay
	"mt":  "mlt", // maltese
	"my":  "mya", // myanmar
	"ne":  "nep", // nepali
	"nl":  "nld", // dutch
	"nn":  "nno", // nynorsk
	"no":  "nor", // norwegian
	"oc":  "oci", // occitan
	"pa":  "pan", // punjabi
	"pl":  "pol", // polish
	"ps":  "pus", // pashto
	"pt":  "por", // portuguese
	"ro":  "ron", // romanian
	"ru":  "rus", // russian
	"sa":  "san", // sanskrit
	"sd":  "snd", // sindhi
	"si":  "sin", // sinhala
	"sk":  "slk", // slovak
	"sl":  "slv", // slovenian
	"sn":  "sna", // shona
	"so":  "som", // somali
	"sq":  "sqi", // albanian
	"sr":  "srp", // serbian
	"su":  "sun", // sundanese
	"sv":  "swe", // swedish
	"sw":  "swa", // swahili
	"ta":  "tam", // tamil
	"te":  "tel", // telugu
	"tg":  "tgk", // tajik
	"th":  "tha", // thai
	"tk":  "tuk", // turkmen
	"tl":  "tgl", // tagalog
	"tr":  "tur", // turkish
	"tt":  "tat", // tatar
	"uk":  "ukr", // ukrainian
	"ur":  "urd", // urdu
	"uz":  "uzb", // uzbek
	"vi":  "vie", // vietnamese
	"yi":  "yid", // yiddish
	"yo":  "yor", // yoruba
	"yue": "yue", // cantonese
	"zh":  "zho", // chinese
}

// MovLanguage converts a language code into what the mov muxer will
// actually store, or UnknownLanguage when it cannot.
//
// A three-letter code is passed through: ffmpeg stores any three-letter
// string, and both whisper ("haw", "yue") and an operator's explicit
// setting can legitimately supply one.
func MovLanguage(code string) string {
	c := strings.ToLower(strings.TrimSpace(code))
	if c == "" {
		return UnknownLanguage
	}
	if m, ok := movLang[c]; ok {
		return m
	}
	if len(c) == 3 {
		return c
	}
	return UnknownLanguage
}

// Cue is one transcript segment.
//
// Deliberately a separate type from whisper.Cue rather than a shared one:
// the engine and the storage must not depend on each other, and the two
// are structurally identical so a caller converts with a plain
// subwrite.Cue(c) rather than field by field.
type Cue struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

// Options configures one write.
type Options struct {
	// Language is the transcript's language, as whisper reports it ("en")
	// or as a three-letter code. Empty becomes UnknownLanguage.
	Language string
}

// preserveRating returns a remux Fixup that re-applies src's star rating,
// or nil when there is nothing to carry.
//
// ⚠️ This is not optional politeness, and it is deliberately NOT something
// the caller passes in. ffmpeg's mov muxer drops the 'rate' atom, so a
// transcript would silently cost the user their rating — and an API where
// forgetting an argument destroys data is the wrong API. This package
// reads the rating itself, so the invariant cannot be violated by a
// caller. It is the same trap internal/chapterwrite works around and the
// reason remux.Spec has a Fixup hook at all.
//
// The raw atom value is round-tripped rather than normalised to stars,
// matching restoreRating in internal/scan/convert.go: whatever scale the
// file used comes back exactly as it was. The native ilst parser is enough
// here because this package only ever handles MP4 containers, so no kid3
// process is spawned to read.
func preserveRating(src string) func(string) error {
	if !tagwrite.Available() {
		return nil
	}
	tags, err := mp4tags.ParseFile(src)
	if err != nil || tags.Rating == "" {
		return nil // unreadable or absent: nothing to carry
	}
	raw := tags.Rating
	return func(tmp string) error {
		if err := tagwrite.ApplyRaw(tmp, [][2]string{{"rating", raw}}); err != nil {
			return fmt.Errorf("restoring rating after muxing a transcript: %w", err)
		}
		return nil
	}
}

// Available reports whether the muxer this package needs is present.
func Available() bool { return remux.Available() }

// Supported reports whether path is a container that can carry a
// transcript.
func Supported(path string) bool {
	return mp4Exts[strings.ToLower(filepath.Ext(path))]
}

// Write muxes cues into the file at path as a mov_text track.
//
// It refuses rather than damages: a non-MP4 container, a subtitle track
// this server did not write, or an empty transcript all return before
// anything is touched. An existing track that *this* server wrote is
// replaced, which is what makes re-transcription work.
//
// The write goes through internal/remux, so it is a temp file beside the
// destination and an atomic rename: the original is untouched unless the
// whole operation succeeds.
func Write(ctx context.Context, path string, cues []Cue, opt Options) error {
	if !Supported(path) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(path))
	}
	if len(cues) == 0 {
		return ErrNoCues
	}

	// Rendered before the file is even probed: cues that are all blank are
	// an empty transcript, and finding that out cheaply beats paying for an
	// ffprobe first. It also means every refusal happens before anything is
	// touched.
	doc := RenderSRT(cues)
	if doc == "" {
		return ErrNoCues
	}

	ours, err := inspect(path)
	if err != nil {
		return err
	}

	srt, err := writeTemp(filepath.Dir(path), doc)
	if err != nil {
		return err
	}
	defer os.Remove(srt)

	lang := MovLanguage(opt.Language)

	// -map 0 keeps every existing stream (video, audio, cover art);
	// -map -0:s drops any subtitle track already there, which by this
	// point can only be one we wrote ourselves — inspect refused
	// otherwise — so re-transcribing replaces rather than accumulating a
	// second track. -map 1 adds the new one. -c copy never re-encodes;
	// -c:s mov_text converts the SRT into the MP4-native timed-text form.
	// -movflags +faststart moves moov to the front so the browser can seek
	// over HTTP range requests, the same reason chapterwrite passes it.
	args := []string{
		"-map", "0",
	}
	if ours {
		args = append(args, "-map", "-0:s")
	}
	args = append(args,
		"-map", "1",
		"-map_metadata", "0",
		"-c", "copy",
		"-c:s", "mov_text",
		"-metadata:s:s:0", "handler_name="+HandlerName,
		"-metadata:s:s:0", "language="+lang,
		"-movflags", "+faststart",
	)

	return remux.Run(ctx, remux.Spec{
		Src:    path,
		Label:  "transcript",
		Prefix: "subout",
		Inputs: []string{srt},
		Args:   args,
		Fixup:  preserveRating(path),
	})
}

// EditOptions configures a targeted track replacement (WriteTrack).
type EditOptions struct {
	// Language overrides the track's language — whisper-style two-letter
	// ("en") or a three-letter mov code, converted the same way Write's
	// own Options.Language is. Empty preserves whatever language the track
	// already carried, rather than resetting it to UnknownLanguage: an
	// editor session correcting cue text has no reason to touch the
	// language field at all.
	Language string
	// AllowForeign permits replacing a track this server did not write.
	// Only an explicit, once-per-session confirm in the editor should ever
	// set this — see ErrForeignSubtitles. False reproduces the existing
	// refusal exactly, so every caller that does not opt in is unaffected
	// by WriteTrack existing at all.
	AllowForeign bool
}

// WriteTrack replaces exactly the subtitle track at ordinal track — 0-based
// among the file's subtitle streams, matching ffmpeg's own "-map 0:s:N"
// and db.SubtitleTrack.Index — leaving every other stream untouched:
// video, audio, cover art, and every sibling subtitle track, whichever
// language or origin they carry.
//
// This is the fix for finding 2: Write's own "-map -0:s" drops *every*
// subtitle stream before adding one back, which is safe today only because
// inspect refuses outright the moment any foreign track is present. Once a
// caller may explicitly opt into editing a foreign track (AllowForeign),
// that all-or-nothing drop would silently destroy every sibling language
// track the moment one of them is edited. WriteTrack drops only the
// stream being replaced ("-map -0:s:N") and re-derives the new track's
// real output stream index instead of hard-coding s:s:0.
//
// The replaced track's handler_name is preserved exactly as it was: a
// track this server wrote stays marked as ours, and a user's own track
// stays marked as theirs (whatever ffmpeg or their tool of choice wrote),
// so a later re-transcribe still refuses it correctly. That is not
// optional politeness — ErrForeignSubtitles is the only thing protecting
// a user's hand-corrected subtitles from being silently claimed.
func WriteTrack(ctx context.Context, path string, track int, cues []Cue, opt EditOptions) error {
	if !Supported(path) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(path))
	}
	if len(cues) == 0 {
		return ErrNoCues
	}
	doc := RenderSRT(cues)
	if doc == "" {
		return ErrNoCues
	}

	tech, err := mediainfo.Probe(path)
	if err != nil {
		return fmt.Errorf("subwrite: inspecting %s: %w", filepath.Base(path), err)
	}
	if track < 0 || track >= len(tech.Subtitles) {
		return fmt.Errorf("%w: %d (file has %d subtitle track(s))", ErrTrackNotFound, track, len(tech.Subtitles))
	}
	existing := tech.Subtitles[track]
	if !IsOurs(existing.Handler) && !opt.AllowForeign {
		return fmt.Errorf("%w (track %d, %s)", ErrForeignSubtitles, track, existing.Codec)
	}

	srt, err := writeTemp(filepath.Dir(path), doc)
	if err != nil {
		return err
	}
	defer os.Remove(srt)

	lang := existing.Language
	if opt.Language != "" {
		lang = MovLanguage(opt.Language)
	}

	// Exactly one subtitle stream is dropped ("-map -0:s:track") and
	// exactly one is added ("-map 1"), so the new stream always lands at
	// the same position the dropped one vacates in the *count* of
	// subtitle streams: one less than the file had, i.e. len-1. It does
	// not matter which ordinal was replaced — ffmpeg appends "-map 1"
	// after every stream the "-map 0 -map -0:s:N" pair keeps, in their
	// original relative order, so the new track is always last among
	// subtitle streams.
	outIdx := len(tech.Subtitles) - 1

	args := []string{
		"-map", "0",
		"-map", fmt.Sprintf("-0:s:%d", track),
		"-map", "1",
		"-map_metadata", "0",
		"-c", "copy",
		"-c:s", "mov_text",
		"-movflags", "+faststart",
	}
	// handler_name/language are set only when there is a value to carry —
	// an untouched foreign track whose tool wrote no handler at all (rare,
	// but existing.Handler can be "") is left for ffmpeg's own default
	// rather than being given a marker it never had.
	if existing.Handler != "" {
		args = append(args, fmt.Sprintf("-metadata:s:s:%d", outIdx), "handler_name="+existing.Handler)
	}
	if lang != "" {
		args = append(args, fmt.Sprintf("-metadata:s:s:%d", outIdx), "language="+lang)
	}

	return remux.Run(ctx, remux.Spec{
		Src:    path,
		Label:  "subtitle edit",
		Prefix: "subedit",
		Inputs: []string{srt},
		Args:   args,
		Fixup:  preserveRating(path),
	})
}

// DeleteTrack permanently removes the subtitle stream at ordinal track —
// 0-based among the file's subtitle streams, same addressing as
// WriteTrack/db.SubtitleTrack.Index — leaving every other stream (video,
// audio, cover art, every sibling subtitle track) untouched. If track was
// the file's only subtitle stream, the file is left with none.
//
// Unlike WriteTrack, this does not gate on ErrForeignSubtitles: deleting a
// track destroys no one's transcript content the way overwriting one
// would — there is nothing here to silently claim or corrupt — and the
// caller (the subtitle editor) requires its own explicit, irreversible-
// action confirm dialog before ever calling this. That confirm is the
// deliberate-consent step; a second one here would be redundant, not
// safer.
func DeleteTrack(ctx context.Context, path string, track int) error {
	if !Supported(path) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(path))
	}

	tech, err := mediainfo.Probe(path)
	if err != nil {
		return fmt.Errorf("subwrite: inspecting %s: %w", filepath.Base(path), err)
	}
	if track < 0 || track >= len(tech.Subtitles) {
		return fmt.Errorf("%w: %d (file has %d subtitle track(s))", ErrTrackNotFound, track, len(tech.Subtitles))
	}

	// -map 0 keeps every stream, -map -0:s:{track} drops exactly the one
	// being deleted (never the blanket -map -0:s Write uses, for the same
	// sibling-track reason WriteTrack itself documents). No stream is
	// added back, so unlike Write/WriteTrack there is no -c:s mov_text:
	// every remaining stream, subtitle or otherwise, is a plain stream
	// copy.
	args := []string{
		"-map", "0",
		"-map", fmt.Sprintf("-0:s:%d", track),
		"-map_metadata", "0",
		"-c", "copy",
		"-movflags", "+faststart",
	}

	return remux.Run(ctx, remux.Spec{
		Src:    path,
		Label:  "subtitle delete",
		Prefix: "subdel",
		Args:   args,
		Fixup:  preserveRating(path),
	})
}

// AddTrack appends cues to the file at path as a new subtitle track, last
// among its subtitle streams, keeping every existing stream — video,
// audio, cover art and every subtitle track, ours or foreign — exactly as
// it was. It is how a track is started by hand (the subtitle editor's Add
// track), as opposed to Write, which replaces the transcript.
//
// A track written by hand is marked as ours (HandlerName). An imported one
// (a subtitle file the user supplied) is not: it is their data, so Write
// refuses to replace it and WriteTrack needs AllowForeign, as for any
// foreign track. Either way it carries lang, through
// MovLanguage, so empty or unknown becomes UnknownLanguage. There is no
// free-text track name: in MP4 the only per-track name is handler_name,
// and that is this package's ownership marker. A user-named track would
// read as foreign from then on.
//
// No foreign-track gate: nothing existing is overwritten. The refusals are
// Write's: a non-MP4 container and an empty cue list, both before anything
// is touched (an empty mov_text stream is not worth a whole-file remux).
func AddTrack(ctx context.Context, path string, cues []Cue, lang string, imported bool) error {
	if !Supported(path) {
		return fmt.Errorf("%w: %s — convert it to .mp4 first (tidecomb convert)",
			ErrUnsupportedContainer, filepath.Ext(path))
	}
	if len(cues) == 0 {
		return ErrNoCues
	}
	doc := RenderSRT(cues)
	if doc == "" {
		return ErrNoCues
	}

	tech, err := mediainfo.Probe(path)
	if err != nil {
		return fmt.Errorf("subwrite: inspecting %s: %w", filepath.Base(path), err)
	}

	srt, err := writeTemp(filepath.Dir(path), doc)
	if err != nil {
		return err
	}
	defer os.Remove(srt)

	// "-map 1" comes after every stream "-map 0" keeps, so the new track's
	// output subtitle index is the number of subtitle streams already
	// there. Existing subtitle streams are stream-copied ("-c copy"), never
	// re-encoded: only the new one is converted from SRT, so a bitmap
	// sibling (which has no text encoder) passes through untouched.
	outIdx := len(tech.Subtitles)
	args := []string{
		"-map", "0",
		"-map", "1",
		"-map_metadata", "0",
		"-c", "copy",
		fmt.Sprintf("-c:s:%d", outIdx), "mov_text",
		fmt.Sprintf("-metadata:s:s:%d", outIdx), "language=" + MovLanguage(lang),
		"-movflags", "+faststart",
	}
	if !imported {
		args = append(args, fmt.Sprintf("-metadata:s:s:%d", outIdx), "handler_name="+HandlerName)
	}

	return remux.Run(ctx, remux.Spec{
		Src:    path,
		Label:  "subtitle add",
		Prefix: "subadd",
		Inputs: []string{srt},
		Args:   args,
		Fixup:  preserveRating(path),
	})
}

// inspect reports whether the file already carries a transcript this
// server wrote, and refuses when it carries anyone else's subtitles.
//
// A file with no subtitle track at all is the ordinary first-transcription
// case and returns false with no error.
func inspect(path string) (ours bool, err error) {
	tech, err := mediainfo.Probe(path)
	if err != nil {
		return false, fmt.Errorf("subwrite: inspecting %s: %w", filepath.Base(path), err)
	}
	for _, s := range tech.Subtitles {
		if !IsOurs(s.Handler) {
			return false, fmt.Errorf("%w (track %d, %s)", ErrForeignSubtitles, s.Index, s.Codec)
		}
		ours = true
	}
	return ours, nil
}

// RenderSRT renders cues as an SRT document, or "" when nothing in them is
// renderable. Exported for internal/smartcut, which rewrites a cut's
// subtitle tracks through the same rules (ParseSRT is its other half).
//
// SRT rather than handing ffmpeg mov_text directly: ffmpeg's subtitle
// encoder reads SRT and converts, and SRT is the one timed-text format
// every tool agrees on.
func RenderSRT(cues []Cue) string {
	sorted := append([]Cue(nil), cues...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })

	var b strings.Builder
	n := 0
	for _, c := range sorted {
		text := cleanText(c.Text)
		if text == "" {
			continue
		}
		end := c.End
		// A zero-length or reversed cue is not renderable. Rather than
		// dropping it — the words were said — give it a minimum span so
		// the text survives.
		if end <= c.Start {
			end = c.Start + minCue
		}
		n++
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", n, srtTime(c.Start), srtTime(end), text)
	}
	if n == 0 {
		return ""
	}
	return b.String()
}

// ParseSRT reads an SRT document — as ffmpeg writes one ("-c:s srt -f
// srt") — back into cues, in document order. The counter line is optional
// and a timing line's trailing position hints are ignored; a block with no
// valid timing line is skipped rather than failing the whole document, so
// one malformed cue never costs the rest.
func ParseSRT(doc string) []Cue {
	var cues []Cue
	blocks := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n\n")
	for _, block := range blocks {
		lines := strings.Split(strings.Trim(block, "\n"), "\n")
		for i, l := range lines {
			start, end, ok := parseSRTTiming(l)
			if !ok {
				continue
			}
			cues = append(cues, Cue{Start: start, End: end, Text: strings.Join(lines[i+1:], "\n")})
			break
		}
	}
	return cues
}

// parseSRTTiming reads "00:01:02,345 --> 00:01:04,000" (a period accepted
// for the comma), ignoring anything after the end time.
func parseSRTTiming(line string) (start, end time.Duration, ok bool) {
	a, b, found := strings.Cut(line, "-->")
	if !found {
		return 0, 0, false
	}
	fields := strings.Fields(b)
	if len(fields) == 0 {
		return 0, 0, false
	}
	start, ok1 := parseSRTTime(strings.TrimSpace(a))
	end, ok2 := parseSRTTime(fields[0])
	return start, end, ok1 && ok2
}

func parseSRTTime(s string) (time.Duration, bool) {
	var h, m, sec, ms int
	if n, err := fmt.Sscanf(strings.Replace(s, ",", ".", 1), "%d:%d:%d.%d", &h, &m, &sec, &ms); err != nil || n != 4 {
		return 0, false
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute +
		time.Duration(sec)*time.Second + time.Duration(ms)*time.Millisecond, true
}

// writeTemp puts the SRT document beside the destination and returns its
// path. Beside it for the same reason the remux temp is — one filesystem —
// and dot-prefixed so the scan walk never indexes an orphan if the process
// dies first.
func writeTemp(dir, doc string) (string, error) {
	f, err := os.CreateTemp(dir, ".subsrt-*.srt")
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(doc); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// minCue is the span given to a cue whose end is not after its start.
const minCue = 100 * time.Millisecond

// cleanText makes one cue's text safe for SRT.
//
// A blank line terminates a cue in SRT, so an embedded one would split a
// cue in half and shift every subsequent index — silent corruption rather
// than an error. "-->" inside text can likewise be mistaken for a timing
// line by strict parsers.
func cleanText(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	kept := lines[:0]
	for _, l := range lines {
		l = strings.TrimSpace(strings.ReplaceAll(l, "-->", "->"))
		if l != "" {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}

// srtTime formats an offset as SRT's "HH:MM:SS,mmm". The separator is a
// comma, not a period — that is SRT, and WebVTT is the one that uses a
// period.
func srtTime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d,%03d",
		ms/3600000, (ms/60000)%60, (ms/1000)%60, ms%1000)
}
