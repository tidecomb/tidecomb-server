package db

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
)

// Setting keys. Values are stored as text; each accessor below owns the
// encoding and the default for its own key, so no caller parses a raw value.
const (
	// SettingAlwaysCopyTagWrites is "1" to make every tag write go through a
	// copy, including edits that cannot move a byte of media. Unset means off.
	//
	// There is deliberately no setting for the protection itself. Copying only
	// when an edit would resize the file is unconditional: deciding costs 27
	// microseconds regardless of file size, so switching it off would save
	// nothing measurable and could cost a video.
	SettingAlwaysCopyTagWrites = "always_copy_tag_writes"

	// SettingPasswordPolicy is the admin's password policy (home, standard
	// or exposed; see internal/passwords), empty when never chosen. It can
	// only tighten: the policy in force is the stricter of this and the
	// --password-policy flag, so a deployment file states the least a server
	// will accept. The mirror image of the narrow-only settings below, and
	// for the same reason: the flag is the bound an operator can rely on.
	SettingPasswordPolicy = "password_policy"

	// SettingLogLevel overrides the --log-level flag at runtime. Empty means
	// "use the flag".
	//
	// It is the one setting that is deliberately both a flag and a stored
	// value. The flag is the deployment's declared default, which is what a
	// compose file or a launch argument should own; the setting is the knob an
	// admin turns during an incident, and requiring a restart to raise the log
	// level of the server you are diagnosing is precisely wrong.
	SettingLogLevel = "log_level"

	// SettingMetricsEnabled is "0" to stop serving /metrics even though a
	// credential is configured.
	//
	// It can only ever narrow what the flags permit — there is no value that
	// turns the endpoint on. That asymmetry is what makes it safe to put a
	// network surface in the dashboard at all: the flags stay the maximum
	// surface, so a compose file still fully describes what a server can
	// expose, and an admin who needs the scrape stopped right now does not
	// have to edit a deployment and restart.
	SettingMetricsEnabled = "metrics_enabled"

	// SettingThumbCacheBytes, SettingThumbCacheFiles and
	// SettingThumbCacheMeasured cache the thumbnail/render cache's size, as
	// measured by the thumb_evict job's last prune. Server-wide (the cache is
	// one directory, not per-library) so these live in the generic settings
	// table rather than a libraries column, the same way trash size lives on
	// the libraries table because trash is per-library.
	SettingThumbCacheBytes    = "thumb_cache_bytes"
	SettingThumbCacheFiles    = "thumb_cache_files"
	SettingThumbCacheMeasured = "thumb_cache_measured"

	// SettingAnnounceEnabled is "0" to stop advertising this server over
	// mDNS even though the deployment (--announce flag / loopback heuristic)
	// allows it.
	//
	// Mirrors SettingMetricsEnabled: it can only narrow what the flag
	// permits, never widen it, so --announce (and the container/macOS app's
	// own --announce=false) stays the deployment's ceiling and a compose
	// file still fully describes whether this server can be discovered at
	// all. The setting only lets an operator go quiet on a network where
	// they would rather not announce, without editing a deployment and
	// restarting.
	SettingAnnounceEnabled = "announce_enabled"

	// SettingBackfillDateFromMtime is "1" to have the scan metadata phase
	// write a date tag — derived from the file's own modification time,
	// via internal/dateset — into any file it extracts that has no date
	// tag at all. Unset means off.
	//
	// Off by default, unlike most narrow-only settings on this list: this
	// one is not a bug fix or an escape hatch, it is a new automatic
	// mutation of files a scan never used to touch. A user scanning a
	// library for the first time should not be surprised that scanning
	// wrote to their files, so it stays an explicit opt-in.
	SettingBackfillDateFromMtime = "backfill_date_from_mtime"

	// SettingHomeScreen is what a client's "All libraries" home shows before
	// any search: one of HomeScreens. Unset means HomeScreenNewest. A
	// display preference only — it changes no query the server answers.
	SettingHomeScreen = "home_screen"

	// SettingLanguage is the server's language: a BCP 47 tag, one of
	// Languages. Unset means LanguageDefault ("en"). It is the default
	// interface language (TC-0220, multi-language support): a client uses an
	// account's own language (User.Language) first, then its own locale when
	// a translation exists, then this, then English. It also supplies a
	// default where the server needs a language of its own (the subtitle
	// editor's new-track language).
	SettingLanguage = "language"

	// SettingServerID is an opaque id this server mints for itself once, on
	// first read, and never regenerates. It is never shown to a user, never
	// part of a URL, and authorizes nothing — it exists only so a client
	// juggling several servers has something to key per-server state on that
	// isn't the address, which changes for ordinary reasons (DHCP, moving the
	// machine). See ServerID.
	SettingServerID = "server_id"

	// SettingServerName is the operator-settable display name returned
	// alongside SettingServerID. Unset means "use the host name" (see
	// ServerName) — unlike every other setting in this file, the built-in
	// default is not a fixed value but the deployment's own host name, so
	// resolving it needs a caller-supplied fallback rather than living
	// entirely in this package.
	SettingServerName = "server_name"

	// SettingTranscodeFallback narrows how much of the transcode fallback
	// this server offers: "off", "copy" or "full". Unset means the
	// --transcode-fallback flag stands unnarrowed.
	//
	// ⚠️ Stored as the operator's *ceiling*, not as the effective value.
	// Like SettingMetricsEnabled it can only reduce what the flags permit,
	// never grant something they do not — so a server started with
	// --transcode-fallback=copy stays at copy however this row reads. The
	// server resolves the two; this package only remembers the choice.
	SettingTranscodeFallback = "transcode_fallback"

	// SettingHoverCacheMaxBytes is the operator's byte ceiling for the video
	// hover-preview slideshow's frame cache ("hover" kind,
	// internal/thumbcache), enforced continuously as frames are written and
	// by the weekly thumb_evict job alike. Unset or unparsable means
	// DefaultHoverCacheMaxBytes. Server-wide, like SettingThumbCache*: the
	// cache is one directory, not per-library, even though frame width and
	// count are per-library settings.
	SettingHoverCacheMaxBytes = "hover_cache_max_bytes"

	// SettingHoverCacheBytes, SettingHoverCacheFiles and
	// SettingHoverCacheMeasured are HoverCacheStats' storage — the hover
	// frame cache's own size, reported separately from
	// SettingThumbCacheBytes so the feature's cost is visible rather than
	// folded into the combined thumbnail-cache total (a hover frame is
	// already counted there too; this is an additional breakout, not a
	// replacement).
	SettingHoverCacheBytes    = "hover_cache_bytes"
	SettingHoverCacheFiles    = "hover_cache_files"
	SettingHoverCacheMeasured = "hover_cache_measured"

	// SettingSetupDownloadsEnabled is "1" to permit the server to fetch an
	// optional component (internal/setup) over the network. Unset means off,
	// and off is the shipped state: a fresh install makes no outbound
	// connection at all, and it takes a deliberate admin act — not the mere
	// presence of a component in the registry — to change that.
	//
	// Unlike SettingMetricsEnabled and SettingAnnounceEnabled this has no
	// flag ceiling narrowing it. Those two switch off a surface the
	// deployment already chose to expose; this one is the choice itself, and
	// its default is the safe direction, so a second off switch above it
	// would gate nothing that is not already gated.
	SettingSetupDownloadsEnabled = "setup_downloads_enabled"

	// SettingDefaultEncodingProfile is the id of the encoding_profiles row
	// stage 5's apply action offers as its pre-selected choice. Unset means
	// no default — a caller must pick one explicitly, the same
	// nothing-happens-by-accident stance SettingBackfillDateFromMtime
	// takes for a different kind of automatic file mutation. Stored as an
	// id rather than a name so renaming a profile never breaks the
	// pointer.
	SettingDefaultEncodingProfile = "default_encoding_profile"

	// SettingEncodingProfilesSeeded is "1" once seedEncodingProfilesOnce has
	// written the encode UI overhaul's four built-in encoding profiles and
	// pointed SettingDefaultEncodingProfile at one of them. A one-time
	// marker rather than a row-count check: those four profiles are
	// ordinary and user-editable/deletable, so "the table is empty" cannot
	// be trusted to mean "never seeded" — it would just as well mean "the
	// user deleted all four on purpose", and resurrecting them on the next
	// restart would defeat that.
	SettingEncodingProfilesSeeded = "encoding_profiles_seeded"

	// SettingJobHistoryEnabled is "0" to stop keeping finished-job history
	// (job_history). Unset means on. Turning it off also purges what was
	// kept, the same "off means no history" rule libraries.diagnostics and
	// usage_stats follow.
	//
	// SettingJobHistoryDays is how many days a finished job is kept. Unset
	// or unparsable means DefaultJobHistoryDays. One server-wide value, not
	// per user: nothing in this schema stores per-user preferences, and the
	// table itself is shared.
	SettingJobHistoryEnabled = "job_history_enabled"
	SettingJobHistoryDays    = "job_history_days"
)

// Job history retention bounds. The default week covers "what did last
// night's batch encode say" with room to spare; the cap keeps an admin's
// typo from turning a recency view into an archive nothing ever trims.
const (
	DefaultJobHistoryDays = 7
	MaxJobHistoryDays     = 365
)

// Setting returns the stored value for key, or "" when it has never been set.
// An unset key is not an error: every setting has a built-in default, and the
// absence of a row is how that default is expressed.
func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return v, nil
}

// SetSetting stores a value for key, replacing any previous one.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// AlwaysCopyTagWrites reports whether every tag write should be routed through
// a copy rather than only the writes that would resize the file.
//
// Defaults to false, and stays false if the setting cannot be read: the
// standard path already protects media data, so a database hiccup should not
// silently make every edit copy a multi-gigabyte video.
func (s *Store) AlwaysCopyTagWrites(ctx context.Context) bool {
	v, err := s.Setting(ctx, SettingAlwaysCopyTagWrites)
	if err != nil {
		return false
	}
	return v == "1"
}

// SetAlwaysCopyTagWrites stores the operator's choice for AlwaysCopyTagWrites.
func (s *Store) SetAlwaysCopyTagWrites(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return s.SetSetting(ctx, SettingAlwaysCopyTagWrites, v)
}

// SetupDownloadsEnabled reports whether the operator has permitted the
// server to download optional components.
//
// Defaults to false, and stays false if the setting cannot be read: this is
// one of the two switches (with ArtworkLookupEnabled) that decide whether
// this server ever opens an outbound connection, so a database hiccup must
// fail towards silence. The opposite
// default is what AnnounceEnabled uses, and for the opposite reason —
// losing discoverability is an inconvenience, fetching unbidden is a broken
// promise.
func (s *Store) SetupDownloadsEnabled(ctx context.Context) bool {
	v, err := s.Setting(ctx, SettingSetupDownloadsEnabled)
	if err != nil {
		return false
	}
	return v == "1"
}

// SetSetupDownloadsEnabled stores the operator's choice for
// SetupDownloadsEnabled. Writing "0" rather than deleting the row so that
// "an admin turned this off" and "nobody has ever touched it" are the same
// state to every reader — this switch has exactly one safe default and no
// caller should have to distinguish the two ways of arriving at it.
func (s *Store) SetSetupDownloadsEnabled(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return s.SetSetting(ctx, SettingSetupDownloadsEnabled, v)
}

// BackfillDateFromMtime reports whether the scan metadata phase should
// write a date tag derived from mtime into a file that has none.
//
// Defaults to false, and stays false if the setting cannot be read: a
// database hiccup should not silently start writing to files a scan never
// used to touch.
func (s *Store) BackfillDateFromMtime(ctx context.Context) bool {
	v, err := s.Setting(ctx, SettingBackfillDateFromMtime)
	if err != nil {
		return false
	}
	return v == "1"
}

// SetBackfillDateFromMtime stores the operator's choice for
// BackfillDateFromMtime.
func (s *Store) SetBackfillDateFromMtime(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return s.SetSetting(ctx, SettingBackfillDateFromMtime, v)
}

// Home screen values (SettingHomeScreen). Newest is the default: a first
// visit should show the library, not an empty page waiting for a search.
const (
	HomeScreenNewest = "newest" // every readable file, newest capture date first
	HomeScreenBlank  = "blank"  // nothing until the user searches or picks a library
)

// HomeScreens are the accepted SettingHomeScreen values.
var HomeScreens = []string{HomeScreenNewest, HomeScreenBlank}

// HomeScreen returns the stored home-screen choice, HomeScreenNewest when
// it is unset, unreadable or not one of HomeScreens.
func (s *Store) HomeScreen(ctx context.Context) string {
	v, err := s.Setting(ctx, SettingHomeScreen)
	if err != nil || !slices.Contains(HomeScreens, v) {
		return HomeScreenNewest
	}
	return v
}

// SetHomeScreen stores the home-screen choice. The caller validates it
// against HomeScreens.
func (s *Store) SetHomeScreen(ctx context.Context, v string) error {
	return s.SetSetting(ctx, SettingHomeScreen, v)
}

// LanguageDefault is SettingLanguage's built-in value.
const LanguageDefault = "en"

// Languages are the accepted SettingLanguage and User.Language values: the
// languages the interface is available in, or being translated into. Add one
// only alongside its translation. Spanish is the first, the development and
// test language (TC-0220 D5); until its strings exist, choosing it still
// shows English.
var Languages = []string{LanguageDefault, "es"}

// ValidUserLanguage reports whether v may be stored as User.Language: Auto
// ("") or one of Languages.
func ValidUserLanguage(v string) bool {
	return v == "" || slices.Contains(Languages, v)
}

// Language returns the server's language, LanguageDefault when it is
// unset, unreadable or not one of Languages.
func (s *Store) Language(ctx context.Context) string {
	v, err := s.Setting(ctx, SettingLanguage)
	if err != nil || !slices.Contains(Languages, v) {
		return LanguageDefault
	}
	return v
}

// SetLanguage stores the server's language. The caller validates it
// against Languages.
func (s *Store) SetLanguage(ctx context.Context, v string) error {
	return s.SetSetting(ctx, SettingLanguage, v)
}

// LogLevel returns the stored log-level override, or "" when none is set and
// the flag should stand. The value is not validated here — the caller parses
// it, and a stored typo must degrade to the flag rather than to silence.
func (s *Store) LogLevel(ctx context.Context) (string, error) {
	return s.Setting(ctx, SettingLogLevel)
}

// SetLogLevel stores the override; "" clears it.
func (s *Store) SetLogLevel(ctx context.Context, level string) error {
	return s.SetSetting(ctx, SettingLogLevel, level)
}

// DefaultEncodingProfile returns the id of the profile stage 5's apply
// action should pre-select, or "" when none is set. Not validated to
// still exist here — the server layer resolves it against
// ListEncodingProfiles and treats a dangling id the same as unset, since a
// profile can be deleted out from under this pointer at any time (see
// handleEncodingProfileDelete).
func (s *Store) DefaultEncodingProfile(ctx context.Context) (string, error) {
	return s.Setting(ctx, SettingDefaultEncodingProfile)
}

// SetDefaultEncodingProfile stores the default profile id; "" clears it.
func (s *Store) SetDefaultEncodingProfile(ctx context.Context, id string) error {
	return s.SetSetting(ctx, SettingDefaultEncodingProfile, id)
}

// MetricsEnabled reports whether the operator has switched /metrics off.
//
// Defaults to true — the flags decide whether the endpoint exists at all, and
// this only takes it away — and stays true if the setting cannot be read,
// because a database hiccup should not silently stop a monitoring system that
// was working a minute ago.
func (s *Store) MetricsEnabled(ctx context.Context) bool {
	v, err := s.Setting(ctx, SettingMetricsEnabled)
	if err != nil {
		return true
	}
	return v != "0"
}

// SetMetricsEnabled stores the operator's choice for MetricsEnabled.
func (s *Store) SetMetricsEnabled(ctx context.Context, on bool) error {
	v := "1"
	if !on {
		v = "0"
	}
	return s.SetSetting(ctx, SettingMetricsEnabled, v)
}

// AnnounceEnabled reports whether the operator has switched mDNS
// advertisement off.
//
// Defaults to true — the flag/loopback heuristic decides whether advertising
// is possible at all, and this only takes it away — and stays true if the
// setting cannot be read, because a database hiccup should not silently stop
// a server from being discoverable that was discoverable a minute ago.
func (s *Store) AnnounceEnabled(ctx context.Context) bool {
	v, err := s.Setting(ctx, SettingAnnounceEnabled)
	if err != nil {
		return true
	}
	return v != "0"
}

// SetAnnounceEnabled stores the operator's choice for AnnounceEnabled.
func (s *Store) SetAnnounceEnabled(ctx context.Context, on bool) error {
	v := "1"
	if !on {
		v = "0"
	}
	return s.SetSetting(ctx, SettingAnnounceEnabled, v)
}

// ThumbCacheStats returns the thumbnail cache's size as of the last
// thumb_evict run. Defaults to all-zero — meaning "never measured" is
// indistinguishable from "empty" until the job has run once, same as an
// unset trash_measured column reads as "never scanned".
func (s *Store) ThumbCacheStats(ctx context.Context) (bytes, files, measured int64) {
	for key, dst := range map[string]*int64{
		SettingThumbCacheBytes:    &bytes,
		SettingThumbCacheFiles:    &files,
		SettingThumbCacheMeasured: &measured,
	} {
		v, err := s.Setting(ctx, key)
		if err != nil || v == "" {
			continue
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*dst = n
		}
	}
	return bytes, files, measured
}

// SetThumbCacheStats stores the thumbnail cache's measured size.
func (s *Store) SetThumbCacheStats(ctx context.Context, bytes, files, measured int64) error {
	if err := s.SetSetting(ctx, SettingThumbCacheBytes, strconv.FormatInt(bytes, 10)); err != nil {
		return err
	}
	if err := s.SetSetting(ctx, SettingThumbCacheFiles, strconv.FormatInt(files, 10)); err != nil {
		return err
	}
	return s.SetSetting(ctx, SettingThumbCacheMeasured, strconv.FormatInt(measured, 10))
}

// DefaultHoverCacheMaxBytes is the built-in ceiling for the hover-preview
// frame cache when the operator has never set one. Sized against a
// measured 6,939-video library fully warmed at the default 320 px width
// (~312 MB): generous headroom for a library that size, while still
// bounding a 100k-video one — which would otherwise reach roughly 4.5 GB —
// to a low multiple of gigabytes.
const DefaultHoverCacheMaxBytes int64 = 2 << 30 // 2 GiB

// HoverCacheMaxBytes returns the operator's byte ceiling for the
// hover-preview frame cache, or DefaultHoverCacheMaxBytes when unset,
// unparsable, or non-positive — a hand-edited or corrupt row must fail
// towards the safe built-in ceiling, not towards no cap at all.
func (s *Store) HoverCacheMaxBytes(ctx context.Context) int64 {
	v, err := s.Setting(ctx, SettingHoverCacheMaxBytes)
	if err != nil || v == "" {
		return DefaultHoverCacheMaxBytes
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return DefaultHoverCacheMaxBytes
	}
	return n
}

// SetHoverCacheMaxBytes stores the operator's byte ceiling. n <= 0 clears
// the override and returns to DefaultHoverCacheMaxBytes.
func (s *Store) SetHoverCacheMaxBytes(ctx context.Context, n int64) error {
	if n <= 0 {
		return s.SetSetting(ctx, SettingHoverCacheMaxBytes, "")
	}
	return s.SetSetting(ctx, SettingHoverCacheMaxBytes, strconv.FormatInt(n, 10))
}

// HoverCacheStats returns the hover-preview frame cache's size as of the
// last measurement — either the weekly thumb_evict job or a live cap
// sweep, whichever ran more recently. Defaults to all-zero, the same
// "never measured" convention as ThumbCacheStats.
func (s *Store) HoverCacheStats(ctx context.Context) (bytes, files, measured int64) {
	for key, dst := range map[string]*int64{
		SettingHoverCacheBytes:    &bytes,
		SettingHoverCacheFiles:    &files,
		SettingHoverCacheMeasured: &measured,
	} {
		v, err := s.Setting(ctx, key)
		if err != nil || v == "" {
			continue
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*dst = n
		}
	}
	return bytes, files, measured
}

// SetHoverCacheStats stores the hover-preview frame cache's measured size.
func (s *Store) SetHoverCacheStats(ctx context.Context, bytes, files, measured int64) error {
	if err := s.SetSetting(ctx, SettingHoverCacheBytes, strconv.FormatInt(bytes, 10)); err != nil {
		return err
	}
	if err := s.SetSetting(ctx, SettingHoverCacheFiles, strconv.FormatInt(files, 10)); err != nil {
		return err
	}
	return s.SetSetting(ctx, SettingHoverCacheMeasured, strconv.FormatInt(measured, 10))
}

// ServerID returns this server's opaque identity, minting and storing one on
// the first call if none exists yet. It never changes afterwards: settings is
// control-plane state, untouched by a PRAGMA user_version bump, so an id
// minted today is still there after every future reshape and every restart.
//
// Minting is race-safe under SQLite's single writer without a check-then-set:
// the insert is unconditional and ON CONFLICT DO NOTHING, so a concurrent
// caller's insert is a no-op against whichever row landed first, and the
// final SELECT always reads the id that won rather than the one this call
// tried to write.
func (s *Store) ServerID(ctx context.Context) (string, error) {
	id, err := s.Setting(ctx, SettingServerID)
	if err != nil {
		return "", err
	}
	if id != "" {
		return id, nil
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO NOTHING`, SettingServerID, NewID()); err != nil {
		return "", err
	}
	return s.Setting(ctx, SettingServerID)
}

// ServerName returns the operator's stored override for this server's
// display name, or "" when none is set. Unlike the other settings in this
// file, the built-in default when unset is not a fixed value here — it is
// the deployment's own host name, which this package cannot see, so the
// caller (internal/server) applies that fallback the same way it applies
// LogLevel's "" == "use the flag".
func (s *Store) ServerName(ctx context.Context) (string, error) {
	return s.Setting(ctx, SettingServerName)
}

// SetServerName stores the operator's override for ServerName; "" clears it
// and returns display to the host-name default.
func (s *Store) SetServerName(ctx context.Context, name string) error {
	return s.SetSetting(ctx, SettingServerName, name)
}

// TranscodeFallback returns the operator's stored transcode ceiling, or ""
// when they have not narrowed anything.
//
// Deliberately a string rather than a typed mode: the type lives in
// internal/server with the admission logic that uses it, and this package
// cannot import that one. An unrecognized value reads as unset, so a row
// hand-edited to nonsense loses the narrowing rather than silently
// disabling playback.
func (s *Store) TranscodeFallback(ctx context.Context) string {
	v, err := s.Setting(ctx, SettingTranscodeFallback)
	if err != nil {
		return ""
	}
	switch v {
	case "off", "copy", "full":
		return v
	}
	return ""
}

// SetTranscodeFallback stores the operator's transcode ceiling. An empty
// value clears the narrowing.
func (s *Store) SetTranscodeFallback(ctx context.Context, mode string) error {
	return s.SetSetting(ctx, SettingTranscodeFallback, mode)
}

// JobHistoryRetention reports whether finished jobs are kept, and for how
// many days.
//
// Defaults to on, and stays on if the setting cannot be read: history is a
// convenience that costs one small row per finished job, so a database
// hiccup should not silently stop recording it.
func (s *Store) JobHistoryRetention(ctx context.Context) (enabled bool, days int) {
	days = DefaultJobHistoryDays
	if v, err := s.Setting(ctx, SettingJobHistoryDays); err == nil && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= MaxJobHistoryDays {
			days = n
		}
	}
	v, err := s.Setting(ctx, SettingJobHistoryEnabled)
	return err != nil || v != "0", days
}

// SetJobHistoryEnabled stores the operator's choice for JobHistoryRetention's
// enabled half.
func (s *Store) SetJobHistoryEnabled(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return s.SetSetting(ctx, SettingJobHistoryEnabled, v)
}

// SetJobHistoryDays stores the retention in days. The caller validates the
// range (1..MaxJobHistoryDays); an out-of-range stored value reads back as
// the default rather than as itself.
func (s *Store) SetJobHistoryDays(ctx context.Context, days int) error {
	return s.SetSetting(ctx, SettingJobHistoryDays, strconv.Itoa(days))
}

// PasswordPolicy is the stored password policy name, "" when none was
// chosen. Unlike most settings here, a read error is returned rather than
// defaulted: the callers set passwords, and quietly applying a weaker policy
// because the database hiccuped is the wrong way to fail.
func (s *Store) PasswordPolicy(ctx context.Context) (string, error) {
	return s.Setting(ctx, SettingPasswordPolicy)
}

// SetPasswordPolicy stores the admin's password policy; "" clears it.
// The caller validates the name.
func (s *Store) SetPasswordPolicy(ctx context.Context, policy string) error {
	if policy == "" {
		_, err := s.db.ExecContext(ctx, "DELETE FROM settings WHERE key = ?", SettingPasswordPolicy)
		return err
	}
	return s.SetSetting(ctx, SettingPasswordPolicy, policy)
}
