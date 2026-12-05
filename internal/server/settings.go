package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/passwords"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/tagwrite"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// settingsView is the server-wide settings document.
//
// One object rather than a key/value API: these are few, unrelated, and read
// as a group by the settings page, and a typed field per setting is what lets
// the handler apply each one's own default instead of making the client know
// what an absent row means.
//
// Two halves (TC-0182 finding 9): the fields every signed-in client reads
// (the Libraries page, the Encode dialog, the Apple Encode sheet) and the
// operational ones (log path, metrics and mDNS state and error text, live
// transcode load, cache budget) that only the admin's Server page shows.
// The operational half is an embedded pointer, so an admin gets one flat
// document exactly as before and a non-admin gets the same document with
// those keys absent, not zeroed: a false "announce_active" would be a lie.
type settingsView struct {
	PublicSettings
	*OperationalSettings
}

// PublicSettings is the part of settingsView any signed-in caller may read.
type PublicSettings struct {
	// AlwaysCopyTagWrites routes every tag write through a copy, rather than
	// only the writes that would resize the file. Off by default — see
	// tagwrite.Always for why this is a troubleshooting setting rather than a
	// safer default.
	AlwaysCopyTagWrites bool `json:"always_copy_tag_writes"`

	// BackfillDateFromMtime has the scan metadata phase write a date tag
	// derived from mtime into a file that has none. Off by default — see
	// db.SettingBackfillDateFromMtime for why this is not a narrow-only
	// setting like metrics_enabled and announce_enabled (OperationalSettings).
	BackfillDateFromMtime bool `json:"backfill_date_from_mtime"`

	// ServerName is the effective display name — the operator's stored
	// override, or this host's name (discovery.InstanceName) when none is
	// set — so this field is never empty. Writable, unlike almost everything
	// else on this page: see handleSettingsUpdate.
	ServerName string `json:"server_name"`

	// DefaultEncodingProfile is the id of the encoding_profiles row stage
	// 5's apply action pre-selects, empty when none is set. The profiles
	// themselves are listed at GET /api/encoding-profiles, not repeated
	// here — this is only the pointer, the "at most a default-profile
	// pointer" settingsView was allowed to grow for this feature (a list
	// of named records is exactly what settingsView's own doc argues
	// against holding).
	DefaultEncodingProfile string `json:"default_encoding_profile"`

	// JobHistoryEnabled/JobHistoryDays are finished-job history's retention
	// (jobhistory.go): whether the Job Queue keeps finished jobs at all, and
	// for how many days. One server-wide value, admin-set here; the Job Queue
	// page and the Apple client only display it.
	JobHistoryEnabled bool `json:"job_history_enabled"`
	JobHistoryDays    int  `json:"job_history_days"`

	// PasswordPolicy is the policy in force (home, standard or exposed; see
	// internal/passwords), and PasswordMinLength its minimum, so a form that
	// sets a password can say what it needs before the server refuses one.
	// Public because every account can change its own password.
	PasswordPolicy    string `json:"password_policy"`
	PasswordMinLength int    `json:"password_min_length"`

	// HomeScreen is what the "All libraries" home shows before any search:
	// "newest" (every readable file, newest capture date first) or "blank"
	// (a search prompt). Public because every user's home reads it.
	HomeScreen string `json:"home_screen"`

	// Language is the server's language, a BCP 47 tag (db.SettingLanguage),
	// never empty. Public because a client needs it to default anything
	// language-bearing — today the subtitle editor's new-track language.
	Language string `json:"language"`

	// Languages is db.Languages: every value Language and an account's
	// language (besides Auto) may take. The one list; clients read it here
	// rather than keeping a copy that could drift (TC-0220).
	Languages []string `json:"languages"`
}

// OperationalSettings is the admin-only part of settingsView: how this
// deployment runs (where its logs go, what it advertises and why that
// failed, what the transcoder is doing right now), not anything a viewer
// needs to use the library.
type OperationalSettings struct {
	// LogLevel is the runtime override for --log-level, empty when the flag
	// stands. LogLevelEffective is what is actually in force, so the UI can
	// show the flag's value without having to know what it was.
	LogLevel          string `json:"log_level"`
	LogLevelEffective string `json:"log_level_effective"`

	// LogFile is where logs are being written, empty for stderr only. Read-only
	// — it is a deployment concern, not a preference — and surfaced because
	// "where are the logs" otherwise has a different answer on every platform.
	LogFile string `json:"log_file"`

	// MetricsEnabled is the operator's switch, which can only turn /metrics
	// off. MetricsAvailable reports whether the flags allow it at all, so a
	// client can explain a disabled endpoint without guessing which of the two
	// is responsible.
	MetricsEnabled   bool `json:"metrics_enabled"`
	MetricsAvailable bool `json:"metrics_available"`

	// AnnounceEnabled is the operator's switch, which can only turn mDNS
	// advertisement off. AnnounceAvailable reports whether --announce (and
	// the loopback heuristic) allow it at all, mirroring the
	// MetricsEnabled/MetricsAvailable pair for the same reason: a client
	// needs to tell "the flag forbids this" from "the operator turned it
	// off" apart without guessing.
	AnnounceEnabled   bool `json:"announce_enabled"`
	AnnounceAvailable bool `json:"announce_available"`

	// AnnounceExternal is true when some other process advertises this
	// server over mDNS on its own — the macOS app, via Apple's Bonjour API —
	// so a client can tell "nothing is advertising this server" apart from
	// "this server's own responder is off because something else handles
	// it". See AnnounceOptions.
	AnnounceExternal bool `json:"announce_external"`

	// AnnounceActive reports whether this server's own responder is
	// actually running right now — distinct from AnnounceEnabled &&
	// AnnounceAvailable, which say only that it is *permitted* to run.
	// discovery.Advertise can still fail (a firewall, or another process
	// already holding UDP 5353 — untested, but a plausible failure mode on
	// Windows, which has no --announce=false wrapper of its own the way
	// macOS does), and without this a client would have no way to tell
	// "advertising" from "tried and silently failed" apart from the log.
	// AnnounceError carries that failure's message, empty otherwise.
	AnnounceActive bool   `json:"announce_active"`
	AnnounceError  string `json:"announce_error,omitempty"`

	// Transcode reports the fallback's policy and what it is costing right
	// now. Grouped rather than flattened because the four numbers only mean
	// anything together: a cap without a live count says nothing about
	// whether it binds.
	Transcode transcodeSettings `json:"transcode"`

	// HoverCacheMaxBytes is the operator's byte ceiling for the video
	// hover-preview slideshow's frame cache (db.SettingHoverCacheMaxBytes),
	// reported here because it is a server-wide preference like everything
	// else on this page; how much of it is actually in use is reported
	// separately, on server-info (serverInfo.HoverCache), since that is a
	// measurement rather than a preference.
	HoverCacheMaxBytes int64 `json:"hover_cache_max_bytes"`

	// PasswordPolicyFloor is --password-policy, the weakest policy the admin
	// may choose; PasswordPolicyStored is the admin's own choice, empty when
	// following the flag. The policy in force (PublicSettings.PasswordPolicy)
	// is the stricter of the two: the transcode Mode/Available/Stored idiom,
	// with the flag as a floor instead of a ceiling.
	PasswordPolicyFloor  string `json:"password_policy_floor"`
	PasswordPolicyStored string `json:"password_policy_stored"`
	// NetworkReachable is true when the server listens beyond loopback, so
	// the Server page can suggest a stricter policy than home. A hint, never
	// a gate.
	NetworkReachable bool `json:"network_reachable"`
}

// transcodeSettings is the transcode fallback's policy and current load.
//
// Mode/Available follow the MetricsEnabled/MetricsAvailable idiom for the
// same reason: a client has to tell "the flags forbid this" from "the
// operator turned it down" apart without guessing which. Here Available is
// the flag's ceiling rather than a boolean, since the flag has three
// positions and the dashboard may only move down from it.
type transcodeSettings struct {
	// Mode is what is actually in force, after the operator's narrowing.
	Mode string `json:"mode"`
	// Available is the most the flags permit — the ceiling the dashboard
	// cannot exceed.
	Available string `json:"available"`
	// Stored is the operator's own choice, empty when they have not
	// narrowed anything, so the UI can show "following the flag" rather
	// than pretending they picked the flag's value.
	Stored string `json:"stored"`
	// Ready is false when ffmpeg is missing or the server has no cache
	// directory, in which case no mode does anything.
	Ready bool `json:"ready"`

	// Sessions is the concurrent video re-encode cap, and Encoding/Copying
	// are how many sessions of each class are running right now. Copying is
	// bounded far more generously — a remux costs about what direct play
	// costs — so it is reported against its own limit.
	Sessions  int `json:"sessions"`
	CopyLimit int `json:"copy_limit"`
	Encoding  int `json:"encoding"`
	Copying   int `json:"copying"`
	MaxHeight int `json:"max_height"`
}

// settingsPatch is the PATCH body: a nil field is left unchanged, matching
// the tagPatch convention so partial updates work the same way everywhere.
type settingsPatch struct {
	AlwaysCopyTagWrites   *bool   `json:"always_copy_tag_writes"`
	LogLevel              *string `json:"log_level"`
	MetricsEnabled        *bool   `json:"metrics_enabled"`
	AnnounceEnabled       *bool   `json:"announce_enabled"`
	BackfillDateFromMtime *bool   `json:"backfill_date_from_mtime"`
	ServerName            *string `json:"server_name"`
	// TranscodeMode narrows the fallback: "off", "copy", "full", or "" to
	// stop narrowing and follow the flag again. It can never widen past
	// --transcode-fallback; the server resolves the two on every request.
	TranscodeMode *string `json:"transcode_mode"`
	// HoverCacheMaxBytes sets db.SettingHoverCacheMaxBytes; 0 or negative
	// clears the override and returns to DefaultHoverCacheMaxBytes.
	HoverCacheMaxBytes *int64 `json:"hover_cache_max_bytes"`
	// DefaultEncodingProfile sets db.SettingDefaultEncodingProfile; "" clears
	// it. A non-empty value must name a profile that actually exists — an
	// id typo here would otherwise silently mean "no default" everywhere
	// that reads it, which is a worse failure than refusing the write.
	DefaultEncodingProfile *string `json:"default_encoding_profile"`
	// JobHistoryEnabled false also purges what was kept, and a shorter
	// JobHistoryDays trims to it — both immediately, not at the next
	// maintenance hour. JobHistoryDays must be 1..db.MaxJobHistoryDays.
	JobHistoryEnabled *bool `json:"job_history_enabled"`
	JobHistoryDays    *int  `json:"job_history_days"`
	// PasswordPolicy sets the admin's password policy: home, standard or
	// exposed, or "" to follow --password-policy again. A policy weaker than
	// the flag is refused rather than stored, since it could never apply.
	// Existing passwords and sessions are untouched; new passwords must
	// meet it, and each account's hash moves to its cost at the next login.
	PasswordPolicy *string `json:"password_policy"`
	// HomeScreen sets db.SettingHomeScreen: one of db.HomeScreens.
	HomeScreen *string `json:"home_screen"`
	// Language sets db.SettingLanguage: one of db.Languages.
	Language *string `json:"language"`
}

// protection resolves the tag-write protection for this request. Every write
// is protected against a torn whole-file rewrite; the setting only decides
// whether the writes that cannot move media are copied too.
func (s *Server) protection(r *http.Request) tagwrite.Protection {
	if s.store.AlwaysCopyTagWrites(r.Context()) {
		return tagwrite.Always
	}
	return tagwrite.WhenResizing
}

// handleSettings returns the current server-wide settings. Any signed-in
// caller gets PublicSettings (the Libraries page shows how tag writes and
// date backfill behave, and the Encode dialog pre-selects the default
// profile); only an admin also gets OperationalSettings. Changing any of
// it is admin-only. An impersonating admin sees what the user would.
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.settingsDoc(r.Context(), caller(r).admin)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, v)
}

// settingsDoc builds the settings document, with the operational half only
// when admin is true.
func (s *Server) settingsDoc(ctx context.Context, admin bool) (settingsView, error) {
	defaultProfile, err := s.store.DefaultEncodingProfile(ctx)
	if err != nil {
		return settingsView{}, err
	}
	historyEnabled, historyDays := s.store.JobHistoryRetention(ctx)
	policy, err := s.passwordPolicy(ctx)
	if err != nil {
		return settingsView{}, err
	}
	v := settingsView{PublicSettings: PublicSettings{
		AlwaysCopyTagWrites:    s.store.AlwaysCopyTagWrites(ctx),
		BackfillDateFromMtime:  s.store.BackfillDateFromMtime(ctx),
		ServerName:             s.serverName(ctx),
		DefaultEncodingProfile: defaultProfile,
		JobHistoryEnabled:      historyEnabled,
		JobHistoryDays:         historyDays,
		PasswordPolicy:         string(policy),
		PasswordMinLength:      policy.MinLength(),
		HomeScreen:             s.store.HomeScreen(ctx),
		Language:               s.store.Language(ctx),
		Languages:              db.Languages,
	}}
	if !admin {
		return v, nil
	}
	stored, err := s.store.LogLevel(ctx)
	if err != nil {
		return settingsView{}, err
	}
	active, announceErr := s.announceStatus()
	storedPolicy, err := s.store.PasswordPolicy(ctx)
	if err != nil {
		return settingsView{}, err
	}
	v.OperationalSettings = &OperationalSettings{
		LogLevel:           stored,
		LogLevelEffective:  telemetry.Level().String(),
		LogFile:            telemetry.LogFile(),
		MetricsEnabled:     s.store.MetricsEnabled(ctx),
		MetricsAvailable:   s.metricsEnabled(),
		AnnounceEnabled:    s.store.AnnounceEnabled(ctx),
		AnnounceAvailable:  s.announce.Available,
		AnnounceExternal:   s.announce.External,
		AnnounceActive:     active,
		AnnounceError:      announceErr,
		Transcode:          s.transcodeSettings(ctx),
		HoverCacheMaxBytes: s.store.HoverCacheMaxBytes(ctx),

		PasswordPolicyFloor:  string(passwords.Stricter(s.passwordFloor, passwords.Default)),
		PasswordPolicyStored: storedPolicy,
		NetworkReachable:     s.networkReachable,
	}
	return v, nil
}

// handleSettingsUpdate applies a partial settings update and returns the
// full resulting document, so a client never has to re-fetch to know what it
// now holds.
func (s *Server) handleSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	var patch settingsPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// Validated before anything is stored, so a bad value cannot leave the
	// patch half-applied.
	if patch.JobHistoryDays != nil && (*patch.JobHistoryDays < 1 || *patch.JobHistoryDays > db.MaxJobHistoryDays) {
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("job_history_days must be between 1 and %d", db.MaxJobHistoryDays))
		return
	}
	if patch.HomeScreen != nil && !slices.Contains(db.HomeScreens, *patch.HomeScreen) {
		jsonError(w, http.StatusBadRequest, "home_screen must be one of: "+strings.Join(db.HomeScreens, ", "))
		return
	}
	if patch.Language != nil && !slices.Contains(db.Languages, *patch.Language) {
		jsonError(w, http.StatusBadRequest, "language must be one of: "+strings.Join(db.Languages, ", "))
		return
	}
	var newPolicy string
	if patch.PasswordPolicy != nil && *patch.PasswordPolicy != "" {
		p, err := passwords.Parse(*patch.PasswordPolicy)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		if floor := passwords.Stricter(s.passwordFloor, passwords.Default); !p.AtLeast(floor) {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf(
				"password policy %s is weaker than this server's minimum, %s (--password-policy)", p, floor))
			return
		}
		newPolicy = string(p)
	}
	if patch.PasswordPolicy != nil {
		if err := s.store.SetPasswordPolicy(r.Context(), newPolicy); err != nil {
			s.internalError(w, err)
			return
		}
		// Make the unknown-user dummy hash for the new cost now, so the
		// first miss under it does not take twice as long as a real login.
		db.CheckPasswordForMissingUser("", s.loginCost(r.Context()))
	}
	if patch.HomeScreen != nil {
		if err := s.store.SetHomeScreen(r.Context(), *patch.HomeScreen); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.Language != nil {
		if err := s.store.SetLanguage(r.Context(), *patch.Language); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.AlwaysCopyTagWrites != nil {
		if err := s.store.SetAlwaysCopyTagWrites(r.Context(), *patch.AlwaysCopyTagWrites); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.LogLevel != nil {
		// Validated before it is stored, so a typo cannot persist as a value
		// that silently degrades to the flag on every future start.
		lvl, err := telemetry.ParseLevel(*patch.LogLevel)
		if err != nil && *patch.LogLevel != "" {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.store.SetLogLevel(r.Context(), *patch.LogLevel); err != nil {
			s.internalError(w, err)
			return
		}
		// Applied immediately — the point of this setting is not needing a
		// restart — and clearing it returns to the level the flag asked for.
		if *patch.LogLevel == "" {
			telemetry.ResetLevel()
		} else {
			telemetry.SetLevel(lvl)
		}
	}
	if patch.TranscodeMode != nil {
		// Validated before it is stored, like LogLevel: a stored value the
		// server cannot parse would silently stop narrowing, which is the
		// failure direction that spends CPU rather than saving it.
		if *patch.TranscodeMode != "" {
			if _, err := ParseFallbackMode(*patch.TranscodeMode); err != nil {
				jsonError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if err := s.store.SetTranscodeFallback(r.Context(), *patch.TranscodeMode); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.MetricsEnabled != nil {
		if err := s.store.SetMetricsEnabled(r.Context(), *patch.MetricsEnabled); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.AnnounceEnabled != nil {
		if err := s.store.SetAnnounceEnabled(r.Context(), *patch.AnnounceEnabled); err != nil {
			s.internalError(w, err)
			return
		}
		// Applied immediately, mirroring log_level: the --announce ceiling
		// stays fixed, but the operator's choice to go quiet (or resume)
		// takes effect without a restart.
		s.applyAnnounce(r.Context())
	}
	if patch.BackfillDateFromMtime != nil {
		if err := s.store.SetBackfillDateFromMtime(r.Context(), *patch.BackfillDateFromMtime); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.ServerName != nil {
		if err := s.store.SetServerName(r.Context(), *patch.ServerName); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.HoverCacheMaxBytes != nil {
		if err := s.store.SetHoverCacheMaxBytes(r.Context(), *patch.HoverCacheMaxBytes); err != nil {
			s.internalError(w, err)
			return
		}
		// The write path only ever grows the counter down to a lower cap the
		// next time it crosses it; applying the new cap now, rather than
		// waiting for the next hover write or the weekly job, is the same
		// "no restart needed" promise every other setting on this page makes.
		s.maybeEnforceHoverCap(0)
	}
	if patch.DefaultEncodingProfile != nil {
		id := *patch.DefaultEncodingProfile
		// Validated against the actual table before it is stored, like
		// TranscodeMode: a stored id nothing resolves to would silently
		// read back as "no default" everywhere else, which is a worse
		// failure than refusing the write.
		if id != "" {
			if _, err := s.store.GetEncodingProfile(r.Context(), id); err != nil {
				jsonError(w, http.StatusBadRequest, "unknown encoding profile id")
				return
			}
		}
		if err := s.store.SetDefaultEncodingProfile(r.Context(), id); err != nil {
			s.internalError(w, err)
			return
		}
	}
	if patch.JobHistoryEnabled != nil || patch.JobHistoryDays != nil {
		if patch.JobHistoryEnabled != nil {
			if err := s.store.SetJobHistoryEnabled(r.Context(), *patch.JobHistoryEnabled); err != nil {
				s.internalError(w, err)
				return
			}
		}
		if patch.JobHistoryDays != nil {
			if err := s.store.SetJobHistoryDays(r.Context(), *patch.JobHistoryDays); err != nil {
				s.internalError(w, err)
				return
			}
		}
		// Applied now, like HoverCacheMaxBytes: turning history off means
		// no history, not "no history after 3am".
		if _, err := s.pruneJobHistory(r.Context(), time.Now()); err != nil {
			s.internalError(w, err)
			return
		}
	}
	s.handleSettings(w, r)
}

// transcodeSettings gathers the fallback's policy and live load.
func (s *Server) transcodeSettings(ctx context.Context) transcodeSettings {
	sessions := s.fallbacks.limit()
	enc, cp := s.fallbacks.counts()
	// Through Ceiling rather than reading the field, so an unset flag
	// reports the package default instead of 0.
	_, h := hls.Options{
		MaxWidth: s.transcodeMaxWidth, MaxHeight: s.transcodeMaxHeight,
	}.Ceiling()
	return transcodeSettings{
		Mode:      s.fallbackMode(ctx).String(),
		Available: s.fallbackFlagMode.String(),
		Stored:    s.store.TranscodeFallback(ctx),
		// Both are required: a mode of "full" on a server with no ffmpeg
		// describes a policy nobody can use, and saying so here is cheaper
		// than every client rediscovering it from a 501.
		Ready:     remux.Available() && s.fallbacks.dir != "",
		Sessions:  sessions,
		CopyLimit: sessions * copySessionMultiple,
		Encoding:  enc,
		Copying:   cp,
		MaxHeight: h,
	}
}
