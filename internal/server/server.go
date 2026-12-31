// Package server implements the tidecomb dashboard HTTP server: a JSON API
// over the media database plus the embedded frontend.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/discovery"
	"github.com/tidecomb/tidecomb-server/internal/metrics"
	"github.com/tidecomb/tidecomb-server/internal/passwords"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/similarreport"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// defaultPageSize bounds an unpaginated dashboard search so a library
// of millions of files never returns everything at once.
const defaultPageSize = 200

// Options configures a Server.
type Options struct {
	Store *db.Store
	Token string // machine/API credential; also accepted at login
	// DBPath is the resolved SQLite file path (--db-path / $TIDECOMB_DB_PATH
	// / the default), named here only so Settings > Server can stat it — the
	// store already opened it, so this is diagnostic information, not
	// configuration.
	DBPath   string
	ThumbDir string // cache directory for generated thumbnails
	// DataDir is the resolved data directory (--data-dir /
	// $TIDECOMB_DATA_DIR / the default), the writable location the
	// thumbnail cache already lives under. Named here so the server can
	// report and later provision optional components beneath it
	// (internal/setup); the thumbnail cache continues to arrive as its own
	// resolved ThumbDir rather than being derived from this.
	DataDir     string
	Static      fs.FS // built frontend (dist contents); may be nil
	Maintenance MaintenanceOptions
	// ConvertWorkers is how many photos a conversion pass encodes at once.
	// 0 means DefaultConvertWorkers.
	ConvertWorkers int
	// WhisperModel overrides where the speech-to-text model is read from
	// (--whisper-model / $TIDECOMB_WHISPER_MODEL). Empty means the model
	// installed through Settings > Setup, under DataDir. See
	// whisper.ModelPath — a deployment managing its own weights keeps
	// precedence, and a path set here that does not resolve is an error
	// rather than a silent fallback.
	WhisperModel string

	// MetricsToken authorizes GET /metrics and nothing else. Empty leaves the
	// endpoint absent unless the server is in open loopback mode.
	MetricsToken string
	// SourceURL is where this build's corresponding source can be had,
	// reported by GET /api/version. Empty means DefaultSourceURL. An operator
	// running a modified build sets it to wherever their changes are published:
	// the AGPL (section 13) requires offering the modified source to the
	// network's users, and this is the link they are offered.
	SourceURL string
	// Announce configures mDNS advertisement. See AnnounceOptions.
	Announce AnnounceOptions
	// Transcode bounds the browser/client transcode fallback. See
	// TranscodeOptions.
	Transcode TranscodeOptions
	// TrustedProxies are the peers whose X-Forwarded-For / X-Forwarded-Proto
	// are believed (--trusted-proxies). Empty: the connection's peer is the
	// client and those headers are ignored. See clientip.go.
	TrustedProxies []netip.Prefix
	// SecureCookies forces the Secure attribute on the session cookie
	// (--secure-cookies), for when every client reaches the server over
	// HTTPS but the proxy does not send X-Forwarded-Proto.
	SecureCookies bool
	// PasswordPolicy is the --password-policy floor: the weakest policy the
	// admin may choose. Empty means passwords.Default. See passwordpolicy.go.
	PasswordPolicy passwords.Policy
	// NetworkReachable is true when the server listens beyond loopback, for
	// the Settings hint that a home policy may be too weak. A hint only.
	NetworkReachable bool
}

// TranscodeOptions is what a deployment permits the transcode fallback to
// do (hlsstream.go). Every field is a **maximum**: the dashboard setting can
// narrow each of these and can never widen one, so a compose file still
// fully describes the most this server will ever spend on transcoding.
type TranscodeOptions struct {
	// Mode is the most this deployment offers: full, copy or off.
	Mode FallbackMode
	// Sessions is how many video re-encodes may run at once. 0 means
	// DefaultFallbackSessions. Stream-copy sessions are priced separately
	// — see copySessionMultiple.
	Sessions int
	// MaxWidth and MaxHeight bound a re-encoded picture. 0 means the
	// hls package's own 1080p default. The one lever measured to matter on
	// slow hardware.
	MaxWidth, MaxHeight int
}

// AnnounceOptions configures the mDNS advertisement *Server itself starts and
// stops (see announce.go), rather than a fire-and-forget call the caller
// makes once at boot — that is what lets a settings PATCH toggle it live.
//
// Available is the deployment's ceiling: whether --announce / the loopback
// heuristic permits advertising at all. Instance/Host/Port/TXT are the
// resolved values to advertise when it does — the caller derives them
// (discovery.InstanceName/HostLabel/TXT, and Port from the actual bound
// listener, not the requested address, so a :0 bind advertises what the
// kernel assigned). The stored announce_enabled setting can only narrow
// Available, never widen it — see db.SettingAnnounceEnabled.
//
// External is independent of Available: it is true when some other process
// advertises this server over mDNS on its own — the macOS app publishes
// through Apple's Bonjour API rather than this responder and always launches its child with
// --announce=false, so Available is false there even while the server is, in
// fact, discoverable. It exists purely so Settings > Server can report the
// truth ("advertised by the app that started this server") instead of
// telling a macOS user to set a flag that would start a second, conflicting
// responder — it has no effect on Server's own advertise/withdraw decision.
type AnnounceOptions struct {
	Available bool
	Instance  string
	Host      string
	Port      int
	TXT       map[string]string
	External  bool
}

// Server is the dashboard HTTP handler.
type Server struct {
	// zipMax is the largest total one download holds as a ZIP (filezip.go). A field so a test can lower it.
	zipMax int64

	store        *db.Store
	token        string
	dbPath       string
	thumbDir     string
	dataDir      string
	static       fs.FS
	hasUsers     atomic.Bool // any user accounts exist (auth required even without a token)
	loginLimiter *loginLimiter
	// checkMissingUser burns a bcrypt compare at the given cost when the
	// login username does not exist, so the miss is as slow as a wrong
	// password. A field so a test can see it ran;
	// db.CheckPasswordForMissingUser otherwise.
	checkMissingUser func(password string, cost int)
	// passwordFloor and networkReachable: see Options.
	passwordFloor    passwords.Policy
	networkReachable bool
	// trustedProxies and secureCookies: see Options and clientip.go.
	trustedProxies trustedProxies
	secureCookies  bool
	scans          *scanner // in-flight background library scans
	scanGate       scanGate // one library scan at a time, FIFO (scanjob.go)
	loudness       *loudnessRuns
	converts       *converter // the one in-flight photo conversion pass
	// installs are in-flight optional-component downloads, one per
	// component at a time. See setupjob.go.
	installs *installer
	// transcribes are in-flight speech-to-text runs — keyed per file, but
	// one at a time server-wide. See transcribejob.go.
	transcribes *transcriber
	// transcribeBatch is the one in-flight batch transcription pass over a
	// selection, deprioritized (nice.BatchLevel) relative to transcribes
	// above so the two may run at once. See transcribebatchjob.go.
	transcribeBatch *transcribeBatch
	// whisperModel is the --whisper-model override; empty uses the model
	// installed under dataDir.
	whisperModel string
	// encodeApply is the one in-flight batch pass applying a video
	// encoding profile over a selection (video cutter item stage 5). See
	// encodeapplyjob.go.
	encodeApply *encodeApplyBatch
	// fileLocks holds one mutex per file id that has been rotated or had its
	// tags edited. See lockFile.
	fileLocks sync.Map
	// qc is the vidqc quality check an encode can run after its commit —
	// the cached availability probe and the check itself, swapped for fakes
	// in tests. See qualitycheck.go.
	qc qualityChecker
	// cuts are in-flight video cut / smart cut jobs — keyed per file, but
	// (unlike transcribes) different files may cut concurrently
	// (job-queue item stage 7). See cutjob.go.
	cuts *cutter
	// similarReports holds the last similar-media report per kind, under
	// dataDir/similar. See similar.go.
	similarReports *similarreport.Store
	// similarRuns is the one in-flight similar-media run, of any kind. See
	// similarjob.go.
	similarRuns *similarRuns
	// scanAll is the one in-flight scan of several libraries in sequence.
	// See scanalljob.go.
	scanAll *scanAllRuns
	// fallbacks are the live browser transcode sessions — the HLS
	// fallback for a file a client could not direct-play (hlsstream.go).
	// Empty on every server nobody has needed one from, which is most of
	// them: direct play is untouched and remains the path every working
	// client takes.
	fallbacks *fallbacks
	// ingest serializes an upload commit's placement step against the scan
	// walk and a conversion pass. See ingestgate.go.
	ingest *ingestGate
	// tokenSeen, sessionSeen and userSeen coalesce "last seen" stamps in
	// memory, and renewing holds the credentials whose expiry is being
	// written right now. See lastseen.go.
	tokenSeen   seenMap
	sessionSeen seenMap
	userSeen    seenMap
	renewing    sync.Map
	// convertWorkers is how many files a conversion pass encodes at once;
	// 0 means DefaultConvertWorkers.
	convertWorkers int

	// hoverSem bounds concurrent hover-preview frame renders
	// (hoverpreview.go) to DefaultConvertWorkers() slots, non-blocking: a
	// full budget answers 503 rather than queuing. Without this, an
	// unvirtualized 200-tile grid page could put hundreds of ffmpeg calls
	// in flight from one mouse sweep — see the item's finding 3.
	hoverSem chan struct{}

	// keyframeSem bounds concurrent keyframe-index probes (keyframes.go) to
	// DefaultConvertWorkers() slots, non-blocking like hoverSem — but it is
	// its own channel rather than sharing hoverSem's, because the resource
	// each one budgets is different: a hover render is ffmpeg CPU/decode
	// time, while a keyframe probe is a whole-file read that can be
	// I/O-bound for minutes on end (the video cutter item's finding 3), so
	// the two should not compete for the same slots.
	keyframeSem chan struct{}
	// keyframeMu guards keyframeInFlight.
	keyframeMu sync.Mutex
	// keyframeInFlight is the set of keyframe-cache paths currently being
	// probed, so a second request for the same file while the first probe
	// is still running is told "202, still working" instead of starting a
	// redundant second ffmpeg over the same bytes.
	keyframeInFlight map[string]struct{}

	// waveSem bounds concurrent waveform-peak renders (waveform.go) to
	// DefaultConvertWorkers() slots, its own channel for the same reason
	// keyframeSem is its own rather than shared with hoverSem: the resource
	// it budgets is a whole-file audio decode that can be I/O-bound for
	// minutes on end (the enhance-subtitles item's finding 7), not the
	// short CPU burst a hover frame or a thumbnail costs.
	waveSem chan struct{}
	// renders bounds the short per-request renders that had no limit:
	// cold /thumb, /view, /full, /jpeg, subtitles, thumbnail-picker
	// previews. See rendergate.go.
	renders *renderGate
	// waveMu guards waveInFlight.
	waveMu sync.Mutex
	// waveInFlight is the set of waveform-cache paths currently being
	// rendered, so a second request for the same file (and bucket count)
	// while the first render is still running is told "202, still working"
	// instead of starting a redundant second ffmpeg over the same bytes.
	waveInFlight map[string]struct{}

	// hoverCacheBytes is the hover-preview frame cache's known total size,
	// seeded at startup by a directory walk (see newServer) and kept
	// current by every write and every sweep thereafter. It is what lets
	// the byte cap (db.SettingHoverCacheMaxBytes) be checked on the write
	// path without a directory walk per request — see hovercache.go.
	hoverCacheBytes atomic.Int64
	// hoverSweeping is true while an async cap-enforcement sweep is in
	// flight, so a burst of writes that all cross the cap at once (one
	// mouse sweep can render several frames near-simultaneously) triggers
	// one sweep rather than one per write.
	hoverSweeping atomic.Bool

	// fallbackFlagMode is what the flags permit the transcode fallback to
	// do. The mode actually in force is fallbackMode(), which narrows this
	// by the operator's stored setting and never widens it.
	fallbackFlagMode FallbackMode
	// probeFacts caches a file's display rotation and pixel format for the HLS
	// fallback (videoFacts), by path, until the file changes.
	probeFacts sync.Map

	// transcodeMaxWidth/Height bound a re-encoded picture; 0 means the hls
	// package default.
	transcodeMaxWidth, transcodeMaxHeight int

	// hostName is this machine's host name, run through the same
	// discovery.InstanceName the mDNS instance name uses, resolved once at
	// startup. It is the default GET /api/version server_name / Settings >
	// Server display name when the operator has stored no override —
	// deliberately independent of s.announce, which is empty whenever the
	// deployment ceiling forbids advertising: the display name must default
	// to the host name whether or not --announce is on.
	hostName string

	// ctx bounds every piece of work that outlives the request that
	// started it — background scans and the maintenance scheduler. It is
	// deliberately *not* a request context: a client disconnecting must
	// not cancel a scan (that is the whole point of scanjob.go), but
	// shutting the server down must, or a scan carries on writing to a
	// store that Close has already taken away.
	ctx    context.Context
	cancel context.CancelFunc
	maint  *maintenance

	// events records the Signals that name an event; reporter renders them.
	// Both are always non-nil, so no call site branches on whether recording
	// is on — the sink itself decides, per library.
	events   *eventSink
	reporter *telemetry.Reporter

	metrics      *metrics.Registry
	metricsToken string
	sourceURL    string
	// artlookup is the catalogs client for online artwork lookup. Handlers
	// reach it only through artworkLookup (artworklookup.go), which refuses
	// while a global admin has not turned the feature on.
	artlookup *artlookup.Client
	// artRefKey signs the candidate references a one-file lookup hands out
	// (artworkapply.go): random per process, so a restart retires them.
	artRefKey []byte
	// artworkWriteHook, when set (tests only), runs after each write an
	// artwork apply makes and before its guard re-reads the record, so a
	// test can change the file behind the write's back and see the guard trip.
	artworkWriteHook func(step string, t *writeTarget)
	// artworkRuns is the one artwork run at a time, a bulk lookup or an
	// Apply chosen (artworkjob.go, TC-0228 stage 5).
	artworkRuns *artworkRuns
	// artworkSources and artworkPicture, when set (tests only), replace
	// the catalogs a lookup asks and the picture download, so a test runs
	// many groups without the network or the process-wide 3 s pacing.
	artworkSources func() []artlookup.Source
	artworkPicture func(ctx context.Context, url string) (artlookup.Picture, error)

	// announce is the deployment's ceiling plus the resolved instance/host/
	// port/TXT to advertise; announceCloser is the live responder handle
	// (nil when not currently advertising); announceErr is the error from
	// the last failed discovery.Advertise call, if any (nil once advertising
	// succeeds or the operator turns it off) — see settingsView.AnnounceError
	// for why this is reported rather than left in the log alone. All three
	// are guarded by announceMu since applyAnnounce runs both at startup and
	// from a settings PATCH. See announce.go.
	announce       AnnounceOptions
	announceMu     sync.Mutex
	announceCloser io.Closer
	announceErr    error

	// gaugeDay is the day whose rollup gauge sample has already been taken, so
	// the level columns are written once a day rather than on every tick.
	gaugeDayMu sync.Mutex
	gaugeDay   string
}

// metricsEnabled reports whether GET /metrics serves.
//
// Exposing it is a deliberate act: --metrics-token, or open loopback mode for
// development. It is explicitly NOT enabled by --token, even though the admin
// token is accepted as a credential once the endpoint is on. Enabling a
// network surface as a side effect of setting an unrelated credential is the
// wrong default — most deployments set --token, and they would all have been
// publishing an inventory of someone's media collection (library ids, file
// counts, total bytes, when each drive is connected) without choosing to, with
// no way to decline short of unsetting a credential that does something else.
//
// The endpoint remains structurally incapable of appearing unauthenticated on
// a LAN: open mode requires no token AND no users, and serve already refuses to
// bind a non-loopback address in that state.
//
// A dashboard toggle to switch it off at runtime is separate and still wanted
// (see the backlog). The rule there: a setting may narrow what the flags
// permit, never widen it — so the flag stays the maximum surface and a compose
// file still fully describes what a server can expose.
func (s *Server) metricsEnabled() bool {
	return s.metricsToken != "" || s.openMode()
}

// metricsServed reports whether a scrape should be answered right now: the
// flags allow it, and the operator has not switched it off.
//
// Two checks rather than one because they answer different questions. The
// flags decide what this deployment is *able* to expose, which belongs in the
// deployment; the setting can only take that away, which is what makes it safe
// to offer in a dashboard.
func (s *Server) metricsServed(ctx context.Context) bool {
	return s.metricsEnabled() && s.store.MetricsEnabled(ctx)
}

// metricsAuthorized checks the scrape credential.
//
// A dedicated token, because the admin one is a global-admin credential:
// reusing it would make a scrape config file a key to every file on the
// server. The admin token is still accepted so existing automation needs no
// change. Prometheus sends either as a bearer token.
func (s *Server) metricsAuthorized(r *http.Request) bool {
	if s.openMode() {
		return true
	}
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return false
	}
	tok := strings.TrimPrefix(h, "Bearer ")
	if s.metricsToken != "" && tokenEqual(tok, s.metricsToken) {
		return true
	}
	return s.token != "" && tokenEqual(tok, s.token)
}

// handleMetrics serves the exposition format to an authorized scraper.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.metricsServed(r.Context()) {
		// An explicit 404 rather than falling through to the SPA catch-all,
		// which would answer a scrape with index.html and 200.
		http.NotFound(w, r)
		return
	}
	if !s.metricsAuthorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
		jsonError(w, http.StatusUnauthorized, "metrics credential required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.metrics.Handler().ServeHTTP(w, r)
}

// report renders a Signal: a log line always, and a library_events row when it
// names an event and the library has not opted out. Every failure a user could
// act on goes through here, so that naming it once is enough.
func (s *Server) report(ctx context.Context, sig telemetry.Signal) {
	s.reporter.Report(ctx, sig)
	// The third rendering. The event name is already the join key across the
	// log line and the library_events row; counting it here means a call site
	// that names what happened gets all three, and a new event name gets a
	// metric without anyone remembering to add one.
	if sig.Event != "" {
		s.metrics.Event(sig.Event, sig.Library)
	}
}

// mounted reports whether a library's base path is present. A missing path
// makes the library *offline*, a first-class runtime state rather than a
// config flag. Kept in one place so the library
// listing and the scan trigger cannot disagree about it.
func mounted(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// New builds the http.Handler for the dashboard and starts its background
// maintenance scheduler. The returned Closer stops the scheduler and
// cancels any in-flight background scan; it must be called before the
// store is closed, or a scan can outlive the database it is writing to.
func New(o Options) (http.Handler, io.Closer) {
	s, h := newServer(o)
	// Make the dummy hash now, not on the first unknown username, whose
	// login would otherwise take twice as long as any other.
	db.CheckPasswordForMissingUser("", s.loginCost(context.Background()))
	s.startMaintenance()
	return h, s
}

// Close stops background work. Safe to call more than once.
func (s *Server) Close() error {
	// Before cancelling: the flush needs a live context and a live store, and
	// this is what makes an ordinary restart — `docker stop`, which reaches tidecomb
	// as PID 1 — lose nothing at all.
	s.flushRollup(context.Background(), time.Now())
	if err := s.flushSeen(context.Background()); err != nil {
		slog.Warn("saving last-seen times", "err", err)
	}
	// Withdraw the mDNS advertisement, if any, so its goodbye packet goes
	// out before the process exits — without it clients keep offering a dead
	// server from cache for minutes. Independent of s.ctx, so this runs
	// whether or not advertising was ever on.
	s.announceMu.Lock()
	if s.announceCloser != nil {
		s.announceCloser.Close()
		s.announceCloser = nil
	}
	s.announceMu.Unlock()
	s.cancel()
	// After the cancel, which the sweep also watches: closing here as well
	// makes shutdown synchronous, so a caller that returns from Close can
	// rely on every ffmpeg being gone and every segment removed rather
	// than racing a goroutine to it.
	if s.fallbacks != nil {
		s.fallbacks.Close()
	}
	var err error
	if s.maint != nil {
		err = s.maint.Close()
	}
	// After the scheduler: a job failing on the way down still has somewhere
	// to report it.
	if s.events != nil {
		s.events.Close()
	}
	return err
}

// newServer builds the dashboard handler and hands back the Server behind
// it, so tests can observe server-side state (notably in-flight background
// scans) that no endpoint exposes directly.
//
// It deliberately does not start the scheduler: a test that builds a
// server must not acquire a ticker that fires real scans underneath it.
// New starts it; tests drive maintenance.pass directly.
func newServer(o Options) (*Server, http.Handler) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		store: o.Store, token: o.Token, dbPath: o.DBPath,
		thumbDir: o.ThumbDir, dataDir: o.DataDir,
		static:           o.Static,
		zipMax:           defaultZipMax,
		loginLimiter:     newLoginLimiter(),
		checkMissingUser: db.CheckPasswordForMissingUser,
		passwordFloor:    o.PasswordPolicy,
		networkReachable: o.NetworkReachable,
		trustedProxies:   o.TrustedProxies,
		secureCookies:    o.SecureCookies,
		scans:            newScanner(),
		converts:         newConverter(),
		installs:         newInstaller(),
		transcribes:      newTranscriber(),
		transcribeBatch:  newTranscribeBatch(),
		whisperModel:     o.WhisperModel,
		similarReports:   similarreport.NewStore(similarReportDir(o.DataDir)),
		similarRuns:      newSimilarRuns(),
		scanAll:          newScanAllRuns(),
		fallbacks:        newFallbacks(fallbackDir(o.ThumbDir), o.Transcode.Sessions),
		encodeApply:      newEncodeApplyBatch(),
		qc:               newQualityChecker(),
		cuts:             newCutter(),
		artworkRuns:      newArtworkRuns(),
		loudness:         newLoudnessRuns(),

		fallbackFlagMode:   o.Transcode.Mode,
		transcodeMaxWidth:  o.Transcode.MaxWidth,
		transcodeMaxHeight: o.Transcode.MaxHeight,
		ingest:             newIngestGate(),
		convertWorkers:     o.ConvertWorkers,
		hoverSem:           make(chan struct{}, DefaultConvertWorkers()),
		keyframeSem:        make(chan struct{}, DefaultConvertWorkers()),
		keyframeInFlight:   make(map[string]struct{}),
		waveSem:            make(chan struct{}, DefaultConvertWorkers()),
		waveInFlight:       make(map[string]struct{}),
		ctx:                ctx,
		cancel:             cancel,
	}
	s.metricsToken = o.MetricsToken
	s.sourceURL = o.SourceURL
	if s.sourceURL == "" {
		s.sourceURL = DefaultSourceURL
	}
	s.artlookup = artlookup.New(artlookup.Config{Version: APIVersion, SourceURL: s.sourceURL})
	s.artRefKey = newRefKey()
	s.metrics = metrics.New(APIVersion, runtime.Version())
	s.renders = newRenderGate(DefaultConvertWorkers(), s.metrics)
	s.metrics.SetSnapshotSource(newMetricsSource(s).snapshot)
	s.events = newEventSink(ctx, o.Store)
	s.reporter = telemetry.NewReporter(s.events)
	s.maint = newMaintenance(s, o.Maintenance)
	// Every registry reports its finished jobs to job history
	// (jobhistory.go); wired here rather than passed to each constructor so
	// a test building a registry directly gets a nil hook, not a store.
	s.scans.onDone = s.recordJob
	s.converts.onDone = s.recordJob
	s.installs.onDone = s.recordJob
	s.transcribes.onDone = s.recordJob
	s.transcribeBatch.onDone = s.recordJob
	s.encodeApply.onDone = s.recordJob
	s.cuts.onDone = s.recordJob
	s.similarRuns.onDone = s.recordJob
	s.scanAll.onDone = s.recordJob
	s.artworkRuns.onDone = s.recordJob
	s.loudness.onDone = s.recordJob
	if host, err := os.Hostname(); err == nil {
		s.hostName = discovery.InstanceName(host)
	} else {
		s.hostName = discovery.InstanceName("") // falls back to a generic name
	}
	s.seedHoverCacheBytes()
	s.announce = o.Announce
	// Applied at construction so a server that starts with advertising
	// enabled is discoverable immediately, not just after the first settings
	// PATCH. Bounded like the CountUsers read below it: a database hiccup
	// here should cost discovery, not hang startup.
	announceCtx, announceCancel := context.WithTimeout(s.ctx, 10*time.Second)
	s.applyAnnounce(announceCtx)
	announceCancel()
	countCtx, countCancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer countCancel()
	if n, err := CountUsers(countCtx, s.store); err == nil {
		s.hasUsers.Store(n > 0)
	} else {
		slog.Error("counting users", "err", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /api/version", s.handleVersion)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.Handle("GET /api/session", s.auth(s.handleSession))
	// Every sign-in on the server, and revoking one. Admin only.
	mux.Handle("GET /api/sessions/all", s.adminOnly(s.handleSessionsAll))
	mux.Handle("DELETE /api/sessions/{id}", s.adminOnly(s.handleSessionRevoke))
	// Reachable by a device token: an uploader has to resolve the library
	// id it was scoped to, and this already filters to what the caller can
	// read — which for a device token is exactly that one library.
	mux.Handle("GET /api/libraries", s.authIngest(s.handleLibraries))
	mux.Handle("POST /api/libraries", s.adminOnly(s.handleLibraryCreate))
	mux.Handle("GET /api/fs/dirs", s.adminOnly(s.handleFSDirs))
	mux.Handle("GET /api/structure/preview", s.auth(s.handleStructurePreview))
	mux.Handle("PATCH /api/libraries/{id}", s.adminOnly(s.handleLibraryUpdate))
	mux.Handle("DELETE /api/libraries/{id}", s.adminOnly(s.handleLibraryDelete))
	mux.Handle("POST /api/libraries/scan", s.auth(s.handleScanAll))
	mux.Handle("GET /api/libraries/scan", s.auth(s.handleScanAllStatus))
	mux.Handle("GET /api/libraries/damaged", s.auth(s.handleDamagedFiles))
	mux.Handle("POST /api/libraries/{id}/scan", s.auth(s.handleLibraryScan))
	mux.Handle("GET /api/libraries/{id}/scan", s.auth(s.handleLibraryScanStatus))
	mux.Handle("GET /api/libraries/{id}/activity", s.auth(s.handleLibraryActivity))
	mux.Handle("GET /api/libraries/{id}/events", s.auth(s.handleLibraryEvents))
	mux.Handle("DELETE /api/libraries/{id}/events", s.auth(s.handleLibraryEventsClear))
	mux.Handle("GET /api/libraries/{id}/trash", s.auth(s.handleTrashList))
	mux.Handle("POST /api/libraries/{id}/trash/delete", s.auth(s.handleTrashDelete))
	mux.Handle("DELETE /api/libraries/{id}/trash", s.auth(s.handleTrashEmpty))
	mux.Handle("POST /api/libraries/{id}/trash/restore", s.auth(s.handleTrashRestore))
	mux.Handle("GET /api/libraries/{id}/tree", s.auth(s.handleTree))
	mux.Handle("GET /api/libraries/{id}/points", s.auth(s.handlePoints))
	mux.Handle("GET /api/points", s.auth(s.handleGlobalPoints))
	mux.Handle("GET /api/search", s.auth(s.handleSearch))
	mux.Handle("GET /api/tools/duplicates", s.auth(s.handleDuplicates))
	mux.Handle("GET /api/tools/similar", s.auth(s.handleSimilar))
	mux.Handle("POST /api/tools/similar", s.adminOnly(s.handleSimilarStart))
	mux.Handle("POST /api/files/batch", s.auth(s.handleBatchUpdate))
	mux.Handle("POST /api/files/batch/summary", s.auth(s.handleBatchSummary))
	// Selected files as one streamed ZIP — see filezip.go. POST only: a
	// selection has too many ids for a URL, and there is deliberately no
	// "download everything" (select all, then download the selection).
	mux.Handle("POST /api/files/download/summary", s.auth(s.handleDownloadSummary))
	mux.Handle("POST /api/files/download", s.auth(s.handleDownload))
	mux.Handle("POST /api/files/organize", s.auth(s.handleOrganize))
	mux.Handle("POST /api/files/organize/summary", s.auth(s.handleOrganizeSummary))
	mux.Handle("POST /api/files/move", s.auth(s.handleMove))
	mux.Handle("POST /api/files/move/summary", s.auth(s.handleMoveSummary))
	mux.Handle("POST /api/files/setdate", s.auth(s.handleSetDate))
	mux.Handle("POST /api/files/setdate/summary", s.auth(s.handleSetDateSummary))
	mux.Handle("POST /api/files/refresh", s.auth(s.handleRefresh))
	mux.Handle("POST /api/files/refresh/summary", s.auth(s.handleRefreshSummary))
	// Validate's preview is Refresh's (which files can be touched at all);
	// only the apply step differs. See validate.go.
	mux.Handle("POST /api/files/validate", s.auth(s.handleValidate))
	mux.Handle("POST /api/files/validate/summary", s.auth(s.handleRefreshSummary))
	mux.Handle("POST /api/files/movconvert", s.auth(s.handleMovConvert))
	mux.Handle("POST /api/files/movconvert/summary", s.auth(s.handleMovConvertSummary))
	mux.Handle("POST /api/files/dedupe", s.authIngest(s.handleDedupe))
	// Resumable upload sessions. Create/append/status/abandon touch only
	// <library>/.tc-staging and are never gated on a running scan; only
	// .../complete, which places the file and indexes it, joins the
	// scan/convert exclusion. See uploadcommit.go and ingestgate.go.
	mux.Handle("POST /api/libraries/{id}/uploads", s.authIngest(s.handleUploadCreate))
	mux.Handle("GET /api/uploads/{uid}", s.authIngest(s.handleUploadStatus))
	mux.Handle("PATCH /api/uploads/{uid}", s.authIngest(s.handleUploadAppend))
	mux.Handle("POST /api/uploads/{uid}/complete", s.authIngest(s.handleUploadComplete))
	mux.Handle("DELETE /api/uploads/{uid}", s.authIngest(s.handleUploadAbandon))

	// Per-device credentials. Managing them is emphatically NOT an ingest
	// route: a device token must never be able to mint another one.
	mux.Handle("GET /api/device-tokens", s.auth(s.handleDeviceTokensList))
	mux.Handle("POST /api/device-tokens", s.auth(s.handleDeviceTokenCreate))
	mux.Handle("DELETE /api/device-tokens/{id}", s.auth(s.handleDeviceTokenDelete))
	// Every device on the server, for whoever runs it. Revocation is on the
	// route above, which already accepts a global admin for exactly this
	// case — a device that needs revoking is usually one its owner has lost.
	mux.Handle("GET /api/device-tokens/all", s.adminOnly(s.handleDeviceTokensAll))
	mux.Handle("POST /api/files/delete", s.auth(s.handleDelete))
	mux.Handle("POST /api/files/delete/summary", s.auth(s.handleDeleteSummary))
	mux.Handle("POST /api/files/convert", s.auth(s.handleConvert))
	mux.Handle("POST /api/files/convert/summary", s.auth(s.handleConvertSummary))
	mux.Handle("GET /api/files/convert", s.auth(s.handleConvertStatus))
	// The batch queue over a selection (transcribebatchjob.go) — distinct
	// from POST/GET/DELETE /api/files/{id}/transcribe below, which is the
	// interactive single-file action.
	mux.Handle("POST /api/files/transcribe", s.auth(s.handleTranscribeBatch))
	mux.Handle("POST /api/files/transcribe/summary", s.auth(s.handleTranscribeBatchSummary))
	mux.Handle("GET /api/files/transcribe", s.auth(s.handleTranscribeBatchStatus))
	mux.Handle("DELETE /api/files/transcribe", s.auth(s.handleTranscribeBatchCancel))
	// Applying an encoding profile over a selection (encodeapplyjob.go,
	// video cutter item stage 5) — same summary/start/poll/cancel shape as
	// the transcription batch above, since both are slow, serial, detached
	// passes over a selection. There is no single-file
	// POST /api/files/{id}/encode: the dashboard's single-file action
	// (like "Convert to MP4…") reaches this same endpoint with a
	// one-id selector.
	mux.Handle("POST /api/files/encode", s.auth(s.handleEncodeApply))
	mux.Handle("POST /api/files/encode/summary", s.auth(s.handleEncodeApplySummary))
	mux.Handle("GET /api/files/encode", s.auth(s.handleEncodeApplyStatus))
	mux.Handle("DELETE /api/files/encode", s.auth(s.handleEncodeApplyCancel))
	mux.Handle("GET /api/files/{id}", s.auth(s.handleFile))
	mux.Handle("PATCH /api/files/{id}", s.auth(s.handleFileUpdate))
	mux.Handle("DELETE /api/files/{id}", s.auth(s.handleFileDelete))
	mux.Handle("POST /api/files/{id}/rename", s.auth(s.handleFileRename))
	mux.Handle("PUT /api/files/{id}/chapters", s.auth(s.handleChapterUpdate))
	mux.Handle("POST /api/files/{id}/transform", s.auth(s.handleTransform))
	mux.Handle("POST /api/files/{id}/restore-metadata", s.auth(s.handleRestoreMetadata))
	mux.Handle("GET /api/files/{id}/repair", s.auth(s.handleRepairIssues))
	mux.Handle("POST /api/files/{id}/repair", s.auth(s.handleRepair))
	mux.Handle("PUT /api/files/{id}/thumbnail", s.auth(s.handleThumbnailPick))
	mux.Handle("GET /api/files/{id}/thumbnail/preview", s.auth(s.handleThumbnailPreview))
	mux.Handle("PUT /api/files/{id}/artwork", s.auth(s.handleArtworkSet))
	// Online artwork lookup for one file (TC-0228): write access, then the
	// lookup gate (409 while off). See artworkapply.go.
	mux.Handle("GET /api/files/{id}/artwork/candidates", s.auth(s.handleArtworkCandidates))
	mux.Handle("POST /api/files/{id}/artwork/apply", s.auth(s.handleArtworkApply))
	// Online artwork lookup over a selection, and the Album art page's
	// results (TC-0228 stage 5). Write access per library is checked in the
	// handlers; starting and applying also pass the lookup gate (409 while
	// off). See artworkrun.go and artworkresults.go.
	mux.Handle("POST /api/artwork/lookups/summary", s.auth(s.handleArtworkLookupSummary))
	mux.Handle("POST /api/artwork/lookups", s.auth(s.handleArtworkLookupStart))
	mux.Handle("GET /api/artwork/lookups", s.auth(s.handleArtworkLookupStatus))
	mux.Handle("DELETE /api/artwork/lookups", s.auth(s.handleArtworkLookupCancel))
	mux.Handle("GET /api/artwork/results", s.auth(s.handleArtworkResults))
	mux.Handle("GET /api/artwork/results/count", s.auth(s.handleArtworkResultsCount))
	mux.Handle("POST /api/artwork/results/apply", s.auth(s.handleArtworkResultsApply))
	mux.Handle("POST /api/artwork/results/skip", s.auth(s.handleArtworkResultsSkip))
	mux.Handle("POST /api/artwork/results/search", s.auth(s.handleArtworkResultsSearch))
	mux.Handle("DELETE /api/artwork/results", s.auth(s.handleArtworkResultsClear))
	mux.Handle("GET /api/files/{id}/keyframes", s.auth(s.handleKeyframes))
	mux.Handle("GET /api/files/{id}/waveform", s.auth(s.handleWaveform))
	mux.Handle("POST /api/files/{id}/cut", s.auth(s.handleCut))
	mux.Handle("GET /api/files/{id}/cut", s.auth(s.handleCutStatus))
	mux.Handle("POST /api/files/{id}/transcribe", s.auth(s.handleTranscribe))
	mux.Handle("GET /api/files/{id}/transcribe", s.auth(s.handleTranscribeStatus))
	mux.Handle("DELETE /api/files/{id}/transcribe", s.auth(s.handleTranscribeCancel))
	mux.Handle("GET /api/files/{id}/raw", s.auth(s.handleFileRaw))
	mux.Handle("GET /api/files/{id}/stream", s.auth(s.handleStream))
	// The transcode fallback, for a client that could not direct-play the
	// stream above. Reached only after a file has actually failed — never
	// on a user agent, never on a codec name (hlsstream.go).
	mux.Handle("GET /api/files/{id}/hls/index.m3u8", s.auth(s.handleHLSPlaylist))
	mux.Handle("GET /api/files/{id}/hls/{seg}", s.auth(s.handleHLSSegment))
	mux.Handle("GET /api/files/{id}/thumb", s.auth(s.handleThumb))
	mux.Handle("GET /api/files/{id}/view", s.auth(s.handleView))
	mux.Handle("GET /api/files/{id}/full", s.auth(s.handleFull))
	mux.Handle("GET /api/files/{id}/jpeg", s.auth(s.handleDownloadJPEG))
	// The video hover-preview slideshow: one frame of the sampled set,
	// bounded and niced independently of the /thumb path above, which has its
	// own render queue (rendergate.go).
	// See hoverpreview.go.
	mux.Handle("GET /api/files/{id}/preview/{n}", s.auth(s.handleFilePreview))
	// Stage 3's per-library "Clear hover preview cache" action
	// (hovercache.go) — auth + canWrite inside the handler, mirroring the
	// per-library trash/events actions rather than adminOnly.
	mux.Handle("DELETE /api/libraries/{id}/hoverpreview/cache", s.auth(s.handleHoverCacheClearLibrary))
	// One subtitle track, extracted as WebVTT (a player's <track src>) or
	// SRT (download-to-read) — see subtitles.go.
	mux.Handle("GET /api/files/{id}/subtitles", s.auth(s.handleSubtitles))
	// Replace one subtitle track's cues by ordinal, preserving every
	// sibling track — see subtitleedit.go.
	mux.Handle("PUT /api/files/{id}/subtitles", s.auth(s.handleSubtitleUpdate))
	// Append a new subtitle track (language + cues), preserving every
	// existing one — see subtitleedit.go.
	mux.Handle("POST /api/files/{id}/subtitles", s.auth(s.handleSubtitleAdd))
	// Permanently remove one subtitle track by ordinal (?track=N),
	// preserving every sibling track — see subtitleedit.go.
	mux.Handle("DELETE /api/files/{id}/subtitles", s.auth(s.handleSubtitleDelete))
	// Not behind s.auth: a scraper cannot hold a session cookie, and this
	// route carries its own credential check.
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.Handle("GET /api/server-info", s.adminOnly(s.handleServerInfo))
	mux.Handle("GET /api/setup", s.adminOnly(s.handleSetup))
	mux.Handle("PATCH /api/setup", s.adminOnly(s.handleSetupUpdate))
	// Any signed-in user: whether online artwork lookup is on, what it may
	// fill, and where it sends what (TC-0228). See artworklookup.go.
	mux.Handle("GET /api/integrations", s.auth(s.handleIntegrations))
	mux.Handle("POST /api/setup/{name}/install", s.adminOnly(s.handleSetupInstall))
	mux.Handle("DELETE /api/setup/{name}", s.adminOnly(s.handleSetupRemove))
	mux.Handle("GET /api/server-log", s.adminOnly(s.handleServerLog))
	mux.Handle("GET /api/settings", s.auth(s.handleSettings))
	mux.Handle("PATCH /api/settings", s.adminOnly(s.handleSettingsUpdate))
	// The Job Queue's read-only aggregate over the six job registries
	// (jobs.go, job-queue tracker item stage 3). Not admin-gated, unlike
	// server-info/setup above: a non-admin with write access on a library
	// can start an encode or transcription and must be able to see it.
	mux.Handle("GET /api/jobs", s.auth(s.handleJobs))
	// The job detail page's captured output (jobs.go, job-queue tracker item
	// stage 5) — same auth posture as the list above, refused while
	// impersonating like GET /api/server-log for the same reason.
	mux.Handle("GET /api/jobs/{id}/log", s.auth(s.handleJobLog))
	// Cancel (jobs.go, job-queue tracker item stage 6). Also not
	// admin-gated at the route: handleJobCancel applies its own
	// per-library canWrite check (or global-admin for install, which has
	// no library), the same posture GET /api/jobs already takes.
	mux.Handle("DELETE /api/jobs/{id}", s.auth(s.handleJobCancel))
	// Clear finished-job history (jobhistory.go). The literal segment wins
	// over the {id} pattern above, and no live job id can be "history" —
	// every one is "<kind>:<scope>". Same posture as cancel: per-row write
	// access is checked in the handler, not at the route.
	mux.Handle("DELETE /api/jobs/history", s.auth(s.handleJobHistoryClear))
	// A finished job's saved output (jobhistory.go; only encode keeps any).
	// {id} is job_history's integer row id, not a live "<kind>:<scope>" id.
	// Five segments to the live log route's four, so the two never compete.
	// Same posture as the live log: auth at the route, per-row write
	// access in the handler, refused while impersonating.
	mux.Handle("GET /api/jobs/history/{id}/log", s.auth(s.handleJobHistoryLog))
	// Stage 3's global "Clear hover preview cache" action (hovercache.go),
	// admin-only like every other Settings > Server action.
	mux.Handle("DELETE /api/hoverpreview/cache", s.adminOnly(s.handleHoverCacheClearGlobal))
	// Video cutter stage 4: server-level encoding profiles. Readable by any
	// authenticated caller (like settingsView), writable admin-only (like
	// every other Settings > Server action).
	mux.Handle("GET /api/encoding-profiles", s.auth(s.handleEncodingProfilesList))
	mux.Handle("POST /api/encoding-profiles", s.adminOnly(s.handleEncodingProfileCreate))
	mux.Handle("PATCH /api/encoding-profiles/{id}", s.adminOnly(s.handleEncodingProfileUpdate))
	mux.Handle("DELETE /api/encoding-profiles/{id}", s.adminOnly(s.handleEncodingProfileDelete))
	mux.Handle("GET /api/users/directory", s.auth(s.handleUserDirectory))
	mux.Handle("GET /api/users", s.adminOnly(s.handleUsersList))
	mux.Handle("POST /api/users", s.adminOnly(s.handleUserCreate))
	mux.Handle("PATCH /api/users/{id}", s.adminOnly(s.handleUserUpdate))
	mux.Handle("DELETE /api/users/{id}", s.adminOnly(s.handleUserDelete))
	mux.Handle("POST /api/users/me/password", s.auth(s.handlePassword))
	// The caller's own preferences (interface language). Registered beside
	// the admin-only PATCH /api/users/{id}: the literal "me" is the more
	// specific pattern, so it wins for exactly that path.
	mux.Handle("PATCH /api/users/me", s.auth(s.handleSelfUpdate))
	mux.Handle("GET /api/users/me/collection-layout", s.auth(s.handleCollectionLayoutGet))
	mux.Handle("PUT /api/users/me/collection-layout", s.auth(s.handleCollectionLayoutPut))
	mux.Handle("POST /api/users/{id}/impersonate", s.adminOnly(s.handleImpersonateStart))
	mux.Handle("POST /api/impersonate/stop", s.auth(s.handleImpersonateStop))
	mux.Handle("GET /api/collections", s.auth(s.handleCollectionsList))
	mux.Handle("POST /api/collections", s.auth(s.handleCollectionCreate))
	// Not scoped to any {id} -- matching happens before a collection
	// exists to add members to. Creating one and populating it are the
	// two routes above/below; see collectionimport.go.
	mux.Handle("POST /api/collections/import/match", s.auth(s.handleCollectionImportMatch))
	mux.Handle("GET /api/collections/{id}", s.auth(s.handleCollectionGet))
	mux.Handle("PATCH /api/collections/{id}", s.auth(s.handleCollectionUpdate))
	mux.Handle("DELETE /api/collections/{id}", s.auth(s.handleCollectionDelete))
	mux.Handle("POST /api/collections/{id}/freeze", s.auth(s.handleCollectionFreeze))
	mux.Handle("GET /api/collections/{id}/items", s.auth(s.handleCollectionItems))
	mux.Handle("GET /api/collections/{id}/export", s.auth(s.handleCollectionExport))
	mux.Handle("POST /api/collections/{id}/items", s.auth(s.handleCollectionItemsAdd))
	mux.Handle("DELETE /api/collections/{id}/items/{file_id}", s.auth(s.handleCollectionItemRemove))
	mux.Handle("PATCH /api/collections/{id}/items", s.auth(s.handleCollectionItemsReorder))
	mux.Handle("GET /api/collections/{id}/shares", s.auth(s.handleCollectionShares))
	mux.Handle("PUT /api/collections/{id}/shares/{user_id}", s.auth(s.handleCollectionShareSet))
	mux.Handle("DELETE /api/collections/{id}/shares/{user_id}", s.auth(s.handleCollectionShareRemove))
	mux.Handle("/", s.staticHandler())
	// The metrics wrapper goes around the mux, not inside a handler: the route
	// label is read from http.Request.Pattern, which ServeMux fills in as it
	// dispatches. See metrics.Instrument. limitBodies sits between them and
	// keeps that contract (same *Request; it sets Pattern on a refusal).
	return s, s.metrics.Instrument(securityHeaders(limitBodies(mux)))
}

// libraryInfo is a library with live stats for the dashboard.
type libraryInfo struct {
	config.Library
	Mounted   bool   `json:"mounted"`
	Writable  bool   `json:"writable"` // mount is read-write (editing possible)
	FileCount int64  `json:"file_count"`
	TotalSize int64  `json:"total_size"`
	LastScan  *int64 `json:"last_scan,omitempty"`
	// NextScan is when the scheduler will next scan this library, or nil
	// when scheduled scanning is off or the library has never scanned (in
	// which case it runs at the next opportunity). Computed rather than
	// stored: it is a pure function of last_scan and the schedule, and a
	// stored copy would go stale the moment either changed.
	NextScan *int64 `json:"next_scan,omitempty"`
	// Cached trash stats (same fields already reported per-library on
	// Settings > Server's StorageStatus) — surfaced here too so the
	// Libraries page can show a global trash total without ever walking
	// the trash at page-load time.
	TrashBytes    int64 `json:"trash_bytes"`
	TrashFiles    int64 `json:"trash_files"`
	TrashMeasured int64 `json:"trash_measured,omitempty"`
	// EffectiveSort and EffectiveSortDir are what a client opens this library
	// sorted by when the viewer has not chosen: the library's own default sort,
	// else its type's (config.DefaultSortFor). Read-only and computed, so a
	// type's default can change without touching a stored library. Advertised
	// by the library.effective_sort capability; a client without it keeps its
	// own fallback.
	EffectiveSort    string `json:"effective_sort"`
	EffectiveSortDir string `json:"effective_sort_dir"`
}

func (s *Server) handleLibraries(w http.ResponseWriter, r *http.Request) {
	stats, err := s.libraryStats(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	libs, err := s.store.ListLibraries(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	// Only when a scheduler is actually running: with maintenance disabled
	// there is no next scan to report, so the query would be pure waste on
	// a handler that runs for every dashboard load. Best-effort otherwise —
	// the listing is useful without it, so a failure costs the "next scan"
	// hint rather than the whole response.
	var runs map[string]db.JobRun
	if s.maint != nil && !s.maint.disabled {
		var err error
		if runs, err = s.store.JobRuns(r.Context()); err != nil {
			slog.Error("reading job runs for the library listing", "err", err)
			runs = nil
		}
	}
	id := caller(r)
	out := make([]libraryInfo, 0, len(libs))
	for _, lib := range libs {
		if !id.canRead(lib.ID) {
			continue
		}
		info := libraryInfo{Library: libraryForClient(lib)}
		info.EffectiveSort, info.EffectiveSortDir = lib.EffectiveSort()
		if mounted(lib.Path) {
			info.Mounted = true
			info.Writable = pathWritable(lib.Path)
		}
		if st, ok := stats[lib.ID]; ok {
			info.FileCount = st.FileCount
			info.TotalSize = st.TotalSize
			info.LastScan = st.LastScan
			info.TrashBytes = st.TrashBytes
			info.TrashFiles = st.TrashFiles
			info.TrashMeasured = st.TrashMeasured
		}
		if runs != nil {
			info.NextScan = s.maint.nextScan(lib, runs, info.LastScan)
		}
		out = append(out, info)
	}
	writeJSON(w, out)
}

// libraryStats loads all per-library stat records keyed by id.
func (s *Server) libraryStats(ctx context.Context) (map[string]db.Library, error) {
	rows, err := s.store.LibraryStats(ctx)
	if err != nil {
		return nil, err
	}
	stats := make(map[string]db.Library, len(rows))
	for _, r := range rows {
		stats[r.ID] = r
	}
	return stats, nil
}

// library loads one library definition, translating a missing row into a
// friendly not-found error.
func (s *Server) library(ctx context.Context, id string) (*config.Library, error) {
	lib, err := s.store.GetLibrary(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("no library with id %q", id)
		}
		return nil, err
	}
	return lib, nil
}

// libraryIDs returns every library id (used to scope a non-admin caller).
func (s *Server) libraryIDs(ctx context.Context) ([]string, error) {
	libs, err := s.store.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(libs))
	for _, lib := range libs {
		ids = append(ids, lib.ID)
	}
	return ids, nil
}

// searchResponse is the paginated search payload.
type searchResponse struct {
	Total   int64           `json:"total"`
	Offset  int             `json:"offset"`
	Limit   int             `json:"limit"`
	Results []search.Result `json:"results"`
	// Kinds counts the whole match per media kind, present only when the
	// request asked for it (with_kinds=1). Kinds with no matches are
	// omitted, so a client can offer per-kind actions without fetching
	// any files to find out what is there.
	Kinds map[string]int64 `json:"kinds,omitempty"`
	// Seed echoes the shuffle seed in force for sort=random, including
	// one the server picked because the request omitted it. A client
	// paging a shuffled result set must send this back, or page two
	// reshuffles and the order is lost.
	Seed int64 `json:"seed,omitempty"`
}

// newSeed picks a shuffle seed for a request that asked for a random
// order without supplying one. It selects an ordering, not a secret —
// the seed is echoed to the client and appears in URLs — so the
// non-cryptographic generator is the right one.
func newSeed() int64 { return rand.Int64() }

// filterQuery maps the shared filter URL params onto a search.Query. It
// covers only the filters — paging, sort/seed and access-control scoping
// are the caller's business, since they differ per endpoint. Sharing it
// is what keeps /search and /libraries/{id}/points filtering the same
// set: the map's dots must answer for the current result set, not for
// the whole library.
func filterQuery(v url.Values) (search.Query, error) {
	minRating, _ := strconv.Atoi(v.Get("min_rating"))
	minDuration, _ := strconv.ParseFloat(v.Get("min_duration"), 64)
	maxDuration, _ := strconv.ParseFloat(v.Get("max_duration"), 64)
	var missing []string
	if m := v.Get("missing"); m != "" {
		for _, f := range strings.Split(m, ",") {
			if f = strings.TrimSpace(f); f != "" {
				missing = append(missing, f)
			}
		}
	}
	var kinds []string
	if k := v.Get("kind"); k != "" {
		for _, s := range strings.Split(k, ",") {
			if s = strings.TrimSpace(s); s != "" {
				kinds = append(kinds, s)
			}
		}
	}
	var scope []string
	if l := v.Get("libraries"); l != "" {
		for _, id := range strings.Split(l, ",") {
			if id = strings.TrimSpace(id); id != "" {
				scope = append(scope, id)
			}
		}
	}
	// `library` and `libraries` would AND to their intersection, which is
	// never what a caller meant by sending both. Rejecting is better than
	// silently answering a third question neither of them asked.
	if len(scope) > 0 && v.Get("library") != "" {
		return search.Query{}, errors.New("library and libraries are mutually exclusive; send one")
	}
	var bbox []float64
	if b := v.Get("bbox"); b != "" {
		for _, p := range strings.Split(b, ",") {
			f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
			if err != nil {
				return search.Query{}, errors.New("bbox must be comma-separated numbers: minLon,minLat,maxLon,maxLat")
			}
			bbox = append(bbox, f)
		}
	}
	return search.Query{
		Library:         v.Get("library"),
		Scope:           scope,
		Kinds:           kinds,
		Text:            v.Get("q"),
		PathContains:    v.Get("path"),
		PathPrefix:      v.Get("path_prefix"),
		Genre:           v.Get("genre"),
		Album:           v.Get("album"),
		AlbumArtist:     v.Get("album_artist"),
		ArtistContains:  v.Get("artist"),
		CommentContains: v.Get("comment"),
		Keyword:         v.Get("keyword"),
		Codec:           v.Get("codec"),
		MinRating:       minRating,
		MinDuration:     minDuration,
		MaxDuration:     maxDuration,
		HasGPS:          v.Get("has_gps") == "true",
		HasChapters:     v.Get("has_chapters") == "true",
		HasSubtitles:    v.Get("has_subtitles") == "true",
		BBox:            bbox,
		DateFrom:        v.Get("date_from"),
		DateTo:          v.Get("date_to"),
		Missing:         missing,
	}, nil
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = defaultPageSize
	}
	query, err := filterQuery(q)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A shuffled search is ordered by a hash of (file id, seed), so the
	// seed is what makes paging coherent: the same seed continues an
	// order, a new one restarts it. A caller that wants a shuffle but
	// has no seed yet gets one picked here and echoed back, rather than
	// silently sharing one fixed order with every other caller.
	sort := q.Get("sort")
	var seed int64
	if sort == search.SortRandom {
		if raw := q.Get("seed"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				jsonError(w, http.StatusBadRequest, "seed must be an integer")
				return
			}
			seed = v
		} else {
			seed = newSeed()
		}
	}
	// Scope the search to what the caller may see: a requested library
	// needs read access; an unscoped search is constrained to the
	// caller's libraries.
	id := caller(r)
	var libraries []string
	if lib := q.Get("library"); lib != "" {
		if !id.canRead(lib) {
			jsonError(w, http.StatusForbidden, "no access to this library")
			return
		}
	} else if !id.admin {
		all, err := s.libraryIDs(r.Context())
		if err != nil {
			s.internalError(w, err)
			return
		}
		libraries = id.libraryIDs(all)
		if len(libraries) == 0 {
			writeJSON(w, searchResponse{Offset: offset, Limit: limit, Results: []search.Result{}})
			return
		}
	}
	query.Libraries = libraries
	query.Sort = sort
	query.Desc = q.Get("order") == "desc"
	query.Seed = seed
	query.Limit = limit
	query.Offset = offset
	query.WithKinds = q.Get("with_kinds") == "1"
	results, totals, err := search.Run(r.Context(), s.store, query)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if results == nil {
		results = []search.Result{}
	}
	writeJSON(w, searchResponse{
		Total:   totals.Total,
		Offset:  offset,
		Limit:   limit,
		Results: results,
		Kinds:   totals.Kinds,
		Seed:    seed,
	})
}

// fileByID loads one file record, or writes an error response and
// returns nil. A file in a library the caller cannot read is reported
// as not found (no existence leak via id probing).
func (s *Server) fileByID(w http.ResponseWriter, r *http.Request) *search.Result {
	results, _, err := search.Run(r.Context(), s.store, search.Query{ID: r.PathValue("id")})
	if err != nil {
		jsonError(w, http.StatusBadRequest, "invalid file id")
		return nil
	}
	if len(results) == 0 || !caller(r).canRead(results[0].Library) {
		jsonError(w, http.StatusNotFound, "file not found")
		return nil
	}
	return &results[0]
}

// fileKind returns a file's own media kind. Per-file behavior —
// thumbnailing, editability, chapters, which player renders it — keys off
// this rather than the library type, since a mixed library holds several
// kinds at once. It falls back to the library type for records stored
// before per-file kinds were written (and yields "mixed", which matches no
// kind and so denies kind-gated actions, if even that is unavailable).
func fileKind(rec *search.Result, lib *config.Library) config.MediaType {
	if k := config.NormalizeType(config.MediaType(rec.Type)); k != "" {
		return k
	}
	if lib == nil {
		return ""
	}
	return config.NormalizeType(lib.Type)
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	if f := s.fileByID(w, r); f != nil {
		writeJSON(w, f)
	}
}

// handleFileRaw returns the full stored document (every persisted field,
// not the curated Result projection) for transparency and metadata
// editing. fileByID enforces the invalid-id / not-found / no-access
// gate. The document is returned verbatim (schemaless — new scan fields
// appear automatically) with a legacy "_id" alias for the UI.
func (s *Server) handleFileRaw(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	raw, err := s.store.GetFileDoc(r.Context(), f.ID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		s.internalError(w, err)
		return
	}
	m["_id"] = f.ID // legacy alias alongside "id"
	writeJSON(w, m)
}

// staticHandler serves the embedded frontend with an SPA fallback to
// index.html for client-side routes.
func (s *Server) staticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.static == nil {
			http.Error(w, "frontend not built: run `task build:web` and rebuild tidecomb", http.StatusNotFound)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(s.static, p); err != nil {
			p = "index.html" // SPA fallback
		}
		if _, err := fs.Stat(s.static, "index.html"); err != nil {
			http.Error(w, "frontend not built: run `task build:web` and rebuild tidecomb", http.StatusNotFound)
			return
		}
		if p == "index.html" {
			setPageCSP(w) // the document only; never assets or media
		}
		http.ServeFileFS(w, r, s.static, p)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// writeJSONPretty is writeJSON with indentation, for the rare response
// meant to be opened and read by a person rather than only decoded by a
// client — a collection export today. The size cost (whitespace, roughly
// proportional to document size) is deliberately accepted there since it
// is a deliberate, infrequent download, not steady-state API traffic; do
// not switch writeJSON itself to indent, or every response pays it.
func writeJSONPretty(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) internalError(w http.ResponseWriter, err error) {
	slog.Error("internal error", "err", err)
	jsonError(w, http.StatusInternalServerError, "internal error")
}
