package server

import (
	"context"
	"net/http"
)

// APIVersion is the tidecomb API contract version. Bump it on a
// backward-incompatible API change; clients read it from GET /api/version to
// decide whether they can talk to this server.
const APIVersion = "0.1.0"

// capabilities advertises optional server features so a client can
// feature-gate its UI (e.g. hide premium sync/upload when the server can't
// back it). A capability is listed only when the feature exists today; future
// features (offline download, upload) are simply absent until implemented, and
// their arrival is additive.
var capabilities = []string{
	"search",        // full-text + faceted search
	"stream",        // range/direct-play byte streaming
	"thumbnails",    // thumb + view JPEG renders
	"tree",          // lazy folder navigation
	"tags.edit",     // in-place descriptive-tag editing (video/audio)
	"chapters.edit", // video chapter editing
	"batch.edit",    // bulk tag operations
	"users",         // account management
	"collections",   // user-owned media groups (playlists/albums) + sharing
	// A collection may be typed "mixed" and hold video, photo and audio
	// together (a camera roll). Advertised separately because clients that
	// parse Collection.type as a closed three-value enum predate it.
	"collections.mixed",
	// Seeded random ordering on /api/search (sort=random&seed=), plus the
	// with_kinds count map. Clients that shuffle their own offline cache
	// do not need this; it exists for shuffling a set that only the
	// server can enumerate.
	"search.random",
	// Delete a file to its library's trash (<library>/.tc-trash/), or
	// unlink it with permanent: POST /api/files/delete[/summary] and
	// DELETE /api/files/{id}. Purges the index row and collection
	// membership. Managing what lands there is trash.manage, advertised
	// separately because a client can offer deleting without it.
	"files.delete",
	// Inspect and reclaim a library's trash: GET /api/libraries/{id}/trash,
	// POST .../trash/delete, DELETE .../trash. Library-admin only, and
	// refused on an offline library. These two actions destroy permanently;
	// putting files back is trash.restore, advertised separately.
	"trash.manage",
	// Put trashed files back where they were deleted from:
	// POST /api/libraries/{id}/trash/restore. A taken name gets a numeric
	// suffix. The file gets a new record, so collection membership does not
	// come back.
	"trash.restore",
	// Ask which content signatures a library already holds, before
	// uploading: POST /api/files/dedupe. Advertised separately from
	// files.upload because it is useful on its own — it is also what makes
	// an incremental backup cheap.
	"files.dedupe",
	// Put bytes into a library: POST /api/libraries/{id}/uploads, then
	// PATCH /api/uploads/{uid} with Content-Range, then
	// POST /api/uploads/{uid}/complete. The commit is what this capability
	// promises — a session that can be filled but never committed is a dead
	// end, which is why this was withheld until placement and indexing
	// existed.
	//
	// It says nothing about *where* in the library a file lands: that is
	// the library's own placement policy, reported per library, and a
	// client may name a dest_dir when it has one.
	"files.upload",
	// Per-device credentials: POST /api/device-tokens mints one, scoped to
	// a single library and to uploading only. A client feature-detects this
	// before offering background backup, because without it the only
	// credentials available are a person's session cookie and a
	// global-admin static token — neither of which a background uploader
	// can safely hold.
	"auth.device_tokens",
	// Set a capture location: the `gps` field on PATCH /api/files/{id} and
	// POST /api/files/batch, latitude first in decimal degrees. Advertised
	// separately from tags.edit because it is the one editable field whose
	// applicable kinds differ from the rest, and because a client offering a
	// location control needs to know before it offers it.
	//
	// ⚠️ Photos and video since 2026-08-27; photo-only before that. Audio is
	// still rejected — an .m4a could hold the atoms, but a capture location
	// on a music file is not a fact about anything.
	"tags.gps",
	// A per-collection maximum audio bitrate a device sync downsizes to:
	// `sync_max_bitrate` on Collection/CollectionCreate/CollectionPatch
	// ("96k"|"128k"|"160k"|"192k", empty = no cap), audio collections only.
	// Advertised separately from "collections" because an older server
	// silently ignores the field on write (unknown JSON keys are not an
	// error) and never reports it back — a client would otherwise believe
	// its cap took effect when it never reached storage.
	"collections.sync_max_bitrate",
	// A per-collection policy for a device sync downloading a file its
	// platform cannot decode: `sync_transcode_video` on
	// Collection/CollectionCreate/CollectionPatch ("transcode"|"skip"|
	// "original", empty = "transcode"), video and mixed collections only.
	// Advertised for the same reason as sync_max_bitrate above: an older
	// server silently ignores the field on write, and a client would
	// otherwise believe its choice took effect when it never reached
	// storage.
	"collections.sync_transcode_video",
	// A per-collection default view: `default_view` on
	// Collection/CollectionCreate/CollectionPatch ("list"|"table"|"grid",
	// empty = the type default), valid on every collection type. Advertised
	// for the same reason as sync_max_bitrate and sync_transcode_video
	// above: an older server silently ignores the field on write, and a
	// client would otherwise believe its choice took effect when it never
	// reached storage.
	"collections.default_view",
	// A per-collection ordered list-view column selection: `columns` on
	// Collection/CollectionCreate/CollectionPatch, mirroring a library's
	// own `columns` field down to the validator (config.ValidColumnKeys).
	// Advertised for the same reason as default_view above: an older
	// server silently ignores the field on write, and a client would
	// otherwise believe its choice took effect when it never reached
	// storage.
	"collections.columns",
	// The caller's own arrangement of their collections list (groups, order,
	// hidden): GET/PUT /api/users/me/collection-layout. The dashboard's; the
	// native apps keep theirs on the device (TC-0230).
	"collections.layout",
	// A video's keyframe (IDR) timestamp index: GET
	// /api/files/{id}/keyframes -> {"times": [...]}, ascending seconds.
	// 200 once cached, 202 while a probe is running, 404 for a file with
	// no video stream. Feeds the video cutter's prev/next-keyframe
	// navigation — a lossless (-c copy) cut can only begin on one of
	// these. Advertised so a client can hide that navigation entirely on
	// an older server rather than calling an endpoint that 404s forever.
	"video.keyframes",
	// A lossless (-c copy) video trim: POST /api/files/{id}/cut, body
	// {start, end, save_as_new}. "Save cut" (save_as_new false) replaces
	// the file in place and retires the original to the library's trash;
	// save_as_new true writes a second file and record, leaving the
	// original untouched. 422 when start does not land on a keyframe —
	// pointing the client at video.keyframes to choose one — and 409 when
	// a scan or conversion is running in the library. Advertised
	// separately so a client can hide the "Cut Video" action entirely on
	// an older server rather than calling an endpoint that 404s forever.
	"video.cut",
	// Server-level video encoding profiles: GET/POST /api/encoding-profiles,
	// PATCH/DELETE /api/encoding-profiles/{id}, admin-only to write. Each
	// profile names an h265 recipe (quality, AAC audio bitrate) a client can
	// offer as a re-encode choice; applying one to a file is a separate
	// capability, advertised once stage 5 exists. Advertised now so a client
	// can hide profile management on an older server rather than calling
	// endpoints that 404 forever.
	"video.encoding_profiles",
	// Applying an encoding profile to a selection: POST /api/files/encode,
	// body {selector, profile_id, quality?, audio_bitrate?} (the last two
	// override the profile's own stored defaults for this run only). 202
	// with a detached job, polled at GET /api/files/encode and stoppable
	// with DELETE — the same summary/start/poll/cancel shape as
	// files/transcribe. No single-file route: the dashboard's single-file
	// action reaches this endpoint with a one-id selector, the same way
	// "Convert to MP4…" already does for POST /api/files/movconvert.
	// Advertised separately from video.encoding_profiles so a client can
	// offer profile management without offering "apply" on a server new
	// enough to define profiles but not yet to run one.
	"video.encoding_apply",
	// Frame-exact ("smart") cutting: POST /api/files/{id}/cut gains
	// {smart, profile_id, quality?, audio_bitrate?} — Start and End need
	// not land on a keyframe (video.cut's own 422 gate is skipped
	// entirely), at the cost of re-encoding the slivers outside the
	// nearest keyframes with the named profile's quality/audio bitrate
	// (never its codec, which always follows the source instead). 503
	// when ffmpeg/ffprobe is unavailable, 400/404 for a missing or invalid
	// profile_id, 422 when the result cannot be verified (refused rather
	// than committed — see internal/smartcut's own doc comment). No new
	// route: this is the existing video.cut endpoint with a new opt-in
	// field, advertised separately so a client can offer the plain cutter
	// without a "smart cut" choice on a server too old to have it.
	"video.smart_cut",
	// Replace one subtitle track's cues: PUT /api/files/{id}/subtitles,
	// body {track, language?, cues: [{start, end, text}], replace_foreign?}.
	// Targets a track by ordinal (subwrite.WriteTrack) and preserves every
	// sibling subtitle stream, unlike the transcribe path's own
	// drop-everything write. Editing a track this server did not write
	// requires replace_foreign — otherwise refused exactly as
	// files/transcribe already refuses one, 409 naming the track. Video
	// and audio only, never photo. Advertised separately from
	// video.encoding_apply/video.smart_cut so a client can hide the
	// subtitle editor entirely on an older server rather than calling an
	// endpoint that 404s forever.
	"subtitles.edit",
	// Permanently remove one subtitle track: DELETE
	// /api/files/{id}/subtitles?track=N. Remuxes it out via
	// subwrite.DeleteTrack, preserving every sibling stream — unlike
	// subtitles.edit's replace-in-place semantics, this drops the
	// stream outright and, when it was the file's only one, leaves the
	// file with no subtitles at all. No replace_foreign-style gate:
	// deleting overwrites no one's transcript content, so the editor's
	// own irreversible-action confirm dialog is the only consent step.
	// Advertised separately from subtitles.edit so a client can offer
	// the editor without a delete button on a server too old to have
	// this route.
	"subtitles.delete",
	// Start a new subtitle track: POST /api/files/{id}/subtitles with
	// {language, cues}. Appended last via subwrite.AddTrack, marked as
	// this server's (so editing it needs no foreign confirm), every
	// existing track kept. 400 for an empty cue list or a non-MP4
	// container. Advertised separately from subtitles.edit so a client can
	// hide "Add track" on a server too old to have this route.
	"subtitles.add",
	// A media file's audio waveform, as a peak-amplitude envelope:
	// GET /api/files/{id}/waveform[?buckets=N] -> {"peaks": "<base64>"}.
	// 200 once cached, 202 while a render is running, 404 for a file with
	// no audio stream, 503 when the render budget is full — the same
	// 202-while-working shape as video.keyframes, for the same reason: a
	// waveform render is a whole-file audio decode that can run into
	// minutes over the maintainer's SMB shares (the enhance-subtitles
	// item's finding 7). Feeds the subtitle editor's and the video
	// cutter's waveform lane. Advertised separately so a client can leave
	// the lane empty on an older server rather than polling an endpoint
	// that 404s forever.
	"waveform",
	// POST/GET /api/files/{id}/cut accepts an audio file (m4a): a lossless
	// trim with no keyframe check and no smart cut (TC-0249). Advertised
	// separately from video.cut so a client offers "Cut audio" only on a
	// server that has the audio branch.
	"audio.cut",
	// GET /api/libraries reports effective_sort and effective_sort_dir for each
	// library: the sort it opens in when the viewer has not chosen one (the
	// library's default_sort, else its type's: date for video, photo and mixed,
	// mtime for audio, newest first). A client with it stops keeping its own
	// per-type table (TC-0142).
	"library.effective_sort",
	// Finished-job history on the Job Queue: GET /api/jobs gains
	// "history" (finished jobs within the retention window, newest first)
	// and "history_days" (0 = history off), and DELETE /api/jobs/history
	// clears what the caller may manage. Persisted, so it survives a
	// restart. Advertised so a client can offer "Remove finished" only on
	// a server that has something to remove.
	"jobs.history",
	// Scan several libraries one after another as one job: POST
	// /api/libraries/scan takes {mode, libraries} (omitted = every library
	// the caller can write) and GET reports the run and each library's
	// outcome. It shows on the Job Queue as "scanall:global", cancellable
	// (stop after the current library). Advertised so a client offers
	// "Scan all" only where it exists.
	"scan.all",
	// A vidqc quality check inside an encode: POST /api/files/encode (and
	// /summary) takes quality_check "default" | "quick" for a single-file
	// selection (422 otherwise), and runs it after the file commits, in
	// the same job. The report is the job's saved output (GET
	// /api/jobs/history/{id}/log); the summary carries only its level,
	// status and time. This says the API exists, not that libvmaf is
	// installed — /summary's quality_check_available answers that, and a
	// start on a server without it is 503 before the job begins.
	"video.encode_quality_check",
	// The similar-media report: GET /api/tools/similar?kind=photo|video|audio
	// returns the last run's groups of perceptually similar files (resized,
	// re-encoded or converted copies — what the exact-duplicate tool cannot
	// see), resolved against the index now and filtered to the caller's
	// readable libraries, with gone/hidden counts. 200 with empty groups and
	// no created_at when no run has produced a report. This says the API
	// exists; the response's "available" says whether this server can run
	// a scan.
	"tools.similar",
	// Validate a selection: POST /api/files/validate[/summary] runs the
	// library verify tier ("Check files for damage") over chosen files —
	// re-reading the ones whose content changed, checking the rest for
	// truncation — rather than a whole library.
	"files.validate",
	// POST /api/files/{id}/restore-metadata writes the tags (and, when the
	// length still matches, the chapters) the index holds for a file back
	// into it — for a file replaced by one an outside tool stripped. Only
	// useful before anything re-reads the replaced file, since a re-read
	// replaces the indexed tags with the file's.
	"files.restore_metadata",
	// GET/POST /api/files/{id}/repair: list, then fix, known structural
	// problems in a media file without re-encoding it (docs/user/repair.md)
	// — so far an edit list that plays the same media more than once. The
	// fix is made on a copy and renamed over the original. Advertised so a
	// client can hide "Repair file…" on an older server.
	"files.repair",
	// Online artwork lookup (TC-0228): the server has the feature, not that
	// it is on. Whether a global admin turned it on, which fields it may
	// fill, and which hosts it reaches are on GET /api/integrations (any
	// signed-in user), never here: this endpoint is unauthenticated. The
	// lookup routes themselves arrive in later stages and answer 409 while
	// the feature is off. Advertised now so a client can show the feature's
	// explanation (and Settings › Setup its switch) only on a server that
	// has it.
	"artwork.lookup",
	// POST /api/files/{id}/transform {"rotate": 90|-90|180} rotates a JPEG,
	// HEIC or PNG photo or an MP4, M4V or MOV video by its orientation flag,
	// without re-encoding it.
	"files.transform",
	// An audio file carries "loudness" once a job after a scan has measured it:
	// {status, integrated_lufs, true_peak_dbtp}, for a client's volume leveling
	// (TC-0266). Advertised so a client offers the setting only on a server that
	// will ever send the numbers.
	"audio.loudness",
	// `volume_leveling` on Collection/CollectionCreate/CollectionPatch, audio
	// collections only and on by default. Advertised because an older server
	// ignores the field on write and never reports it: there, a missing value
	// is not "off" and a client uses its own setting.
	"collections.volume_leveling",
	// `volume_leveling_level` ("off", "normal" or "stronger") beside that
	// boolean, in the same three places. Advertised because an older server
	// ignores it on write, so "stronger" would be lost without an error.
	"collections.volume_leveling_level",
}

// versionInfo is the GET /api/version handshake payload.
type versionInfo struct {
	Service      string   `json:"service"`
	APIVersion   string   `json:"api_version"`
	Capabilities []string `json:"capabilities"`

	// ServerID is an opaque id this server mints for itself once and never
	// changes. It authorizes nothing and is never shown to a user or put in
	// a URL — it is only the key a client juggling several servers files
	// per-server state under, in place of an address that can change (DHCP,
	// the machine moving networks). See db.SettingServerID.
	ServerID string `json:"server_id"`

	// ServerName is the operator's display name, defaulting to this host's
	// name (the same discovery.InstanceName the mDNS instance name comes
	// from) when no override is stored. Two machines can share a host name,
	// so this is a label for a switcher UI, not an identity — ServerID is.
	ServerName string `json:"server_name"`

	// License and SourceURL exist for the AGPL (section 13): anyone using a
	// modified server over a network must be offered its source, and this
	// endpoint is the one place every user and every client can already
	// reach without signing in. /api/server-info would not do: it is
	// admin-only, so most users would never see it. SourceURL is the
	// operator's to point at their own fork (Options.SourceURL).
	License   string `json:"license"`
	SourceURL string `json:"source_url"`
}

// License is the SPDX identifier the server is distributed under.
const License = "AGPL-3.0-or-later"

// DefaultSourceURL is the upstream repository, used unless the operator
// overrides it with --source-url.
const DefaultSourceURL = "https://github.com/tidecomb/tidecomb-server"

// handleVersion is an unauthenticated handshake endpoint: it lets a client
// confirm it is talking to a tidecomb server, learn the API contract
// version, and feature-detect optional capabilities before (or without)
// logging in. Like /healthz it is safe to expose unauthenticated — it now
// also reveals server_id (an opaque value that authorizes nothing) and
// server_name (which defaults to the host name already broadcast in the
// clear over mDNS when advertising is on — see discovery.InstanceName).
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	id, err := s.store.ServerID(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, versionInfo{
		Service:      "tidecomb",
		APIVersion:   APIVersion,
		Capabilities: capabilities,
		ServerID:     id,
		ServerName:   s.serverName(r.Context()),
		License:      License,
		SourceURL:    s.sourceURL,
	})
}

// serverName resolves the effective display name: the operator's stored
// override, or this host's name when none is set. Read failures fall back to
// the host name rather than surfacing an error — a settings-table hiccup
// should not break the unauthenticated handshake every client (and every
// reachability probe) calls.
func (s *Server) serverName(ctx context.Context) string {
	if name, err := s.store.ServerName(ctx); err == nil && name != "" {
		return name
	}
	return s.hostName
}
