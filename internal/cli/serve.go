package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/discovery"
	"github.com/tidecomb/tidecomb-server/internal/nice"
	"github.com/tidecomb/tidecomb-server/internal/passwords"
	"github.com/tidecomb/tidecomb-server/internal/server"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
	"github.com/tidecomb/tidecomb-server/web"
)

var (
	serveAddr                string
	serveToken               string
	serveDataDir             string
	serveAnnounce            bool
	serveAnnouncedExternally bool
	serveMaintenanceHour     int
	serveNoMaintenance       bool
	serveConvertWorkers      int
	serveTranscodeFallback   string
	serveTranscodeSessions   int
	serveTranscodeMaxHeight  int
	serveNice                int
	serveLogLevel            string
	serveMetricsToken        string
	serveSourceURL           string
	serveWhisperModel        string
	serveLogFile             string
	serveTrustedProxies      string
	serveSecureCookies       bool
	servePasswordPolicy      string
)

// shutdownGrace bounds how long in-flight requests get to finish once a signal
// arrives. Media streams can be long-lived, so this deliberately does not wait
// for them — a client that loses a stream reconnects with a Range request.
const shutdownGrace = 5 * time.Second

// Connection timeouts (TC-0182 finding 4). Variables only so a test can
// shorten them.
//
// There is deliberately no ReadTimeout and no WriteTimeout: both bound the
// whole request or response, and a media stream or a multi-gigabyte upload
// chunk legitimately runs for minutes. ReadHeaderTimeout covers the
// slow-header connection that holds a goroutine without ever sending a
// request; IdleTimeout reclaims keep-alive connections nobody is using.
var (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
)

// newHTTPServer is the one place the listening server is configured.
func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Serve the web dashboard and JSON API",
	Long: `Start the dashboard HTTP server. Browsers sign in with a username and
password (user accounts live in the database and are managed from the
dashboard's Admin page); scripts send the static API token as an
Authorization: Bearer header ($TIDECOMB_TOKEN / --token). With no token and
no user accounts, auth is disabled — allowed only on loopback
addresses.

When the users collection is empty, an initial admin account is seeded
from $TIDECOMB_ADMIN_USER / $TIDECOMB_ADMIN_PASSWORD.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if serveToken == "" {
			serveToken = os.Getenv("TIDECOMB_TOKEN")
		}

		// Logging is configured before anything else can log, and before the
		// store is opened so that a failure opening it is itself reported
		// properly. A bad level is a hard error here — unlike an environment
		// typo elsewhere — because silently running at a level the operator
		// did not ask for is how an incident goes unrecorded.
		lvl, err := telemetry.ParseLevel(serveLogLevel)
		if err != nil {
			return err
		}
		// Validated here rather than at the first failed playback: a typo in
		// a compose file should stop the server, not quietly serve a
		// different policy than the operator wrote.
		tcMode, err := server.ParseFallbackMode(serveTranscodeFallback)
		if err != nil {
			return err
		}
		trusted, secureCookies, err := proxyOptions(cmd)
		if err != nil {
			return err
		}
		passwordFloor, err := passwordFloorOption()
		if err != nil {
			return err
		}
		transcodeW, transcodeH, err := transcodeCeiling(serveTranscodeMaxHeight)
		if err != nil {
			return err
		}
		transcode := server.TranscodeOptions{
			Mode:      tcMode,
			Sessions:  serveTranscodeSessions,
			MaxWidth:  transcodeW,
			MaxHeight: transcodeH,
		}
		dataDir, err := resolveDataDir(serveDataDir)
		if err != nil {
			return err
		}
		logCloser, err := telemetry.Init(telemetry.Options{
			Level: lvl, File: serveLogFile, DataDir: dataDir,
		})
		if err != nil {
			return err
		}
		defer logCloser.Close()

		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()

		// Resolved again rather than threaded out of openStore: cheap, pure,
		// and the same duplication resolveDataDir/resolveThumbDir already
		// accept below. Settings > Server needs the path itself (to stat the
		// DB file's size), which openStore has no reason to expose.
		dbPath, err := config.ResolveDBPath(dbPathFlag)
		if err != nil {
			return err
		}

		ctx := cmd.Context()

		if mode, err := store.JournalMode(ctx); err != nil {
			slog.Warn("reading the database journal mode", "err", err)
		} else if mode != "wal" {
			slog.Warn("database is not in WAL mode; concurrent writes may fail with \"database is locked\" — keep the database on a local filesystem",
				"journal_mode", mode, "path", dbPath)
		}

		// The stored level overrides the flag, so an admin can raise it from
		// Settings during an incident without restarting the server they are
		// diagnosing. Only when set: an unset setting leaves the flag alone.
		if stored, err := store.LogLevel(ctx); err != nil {
			slog.Warn("reading the stored log level", "err", err)
		} else if stored != "" {
			if l, err := telemetry.ParseLevel(stored); err != nil {
				slog.Warn("ignoring the stored log level", "value", stored, "err", err)
			} else {
				telemetry.SetLevel(l)
			}
		}
		if user, pass := os.Getenv("TIDECOMB_ADMIN_USER"), os.Getenv("TIDECOMB_ADMIN_PASSWORD"); user != "" && pass != "" {
			created, err := server.EnsureAdmin(ctx, store, user, pass, passwordFloor)
			if err != nil {
				return fmt.Errorf("seeding admin user: %w", err)
			}
			if created {
				fmt.Fprintf(cmd.OutOrStdout(), "seeded initial admin user %q\n", user)
			}
		}
		users, err := server.CountUsers(ctx, store)
		if err != nil {
			return err
		}
		if serveToken == "" && users == 0 && !loopbackAddr(serveAddr) {
			return fmt.Errorf("refusing to serve on non-loopback %s without credentials: "+
				"set --token/$TIDECOMB_TOKEN, or seed an admin via $TIDECOMB_ADMIN_USER/$TIDECOMB_ADMIN_PASSWORD", serveAddr)
		}

		thumbDir, err := resolveThumbDir(serveDataDir)
		if err != nil {
			return err
		}
		static, err := fs.Sub(web.Dist, "dist")
		if err != nil {
			static = nil
		}
		// Process-wide policy for the helpers this server exec's, applied
		// before anything can start one.
		nice.SetLevel(serveNice)

		// Bind before constructing the server: a port conflict fails loudly
		// here rather than after the service is published, and the server
		// needs the actual bound port to advertise (below) rather than the
		// requested address, so that a :0 bind advertises what the kernel
		// assigned instead of literal zero.
		ln, err := net.Listen("tcp", serveAddr)
		if err != nil {
			return err
		}
		defer ln.Close()

		handler, srvCloser := server.New(server.Options{
			Store: store, Token: serveToken,
			DBPath:   dbPath,
			ThumbDir: thumbDir,
			DataDir:  dataDir,
			Static:   static,
			Maintenance: server.MaintenanceOptions{
				Hour:     serveMaintenanceHour,
				Disabled: serveNoMaintenance,
			},
			ConvertWorkers: serveConvertWorkers,
			MetricsToken:   serveMetricsToken,
			SourceURL:      serveSourceURL,
			WhisperModel:   serveWhisperModel,
			Announce:       announceOptions(cmd, ln),
			Transcode:      transcode,
			TrustedProxies: trusted,
			SecureCookies:  secureCookies,

			PasswordPolicy:   passwordFloor,
			NetworkReachable: !loopbackAddr(serveAddr),
		})
		// Registered after openStore's `defer store.Close()`, so LIFO stops
		// background work *first*. The reverse order lets a scheduled scan
		// carry on writing to a database that has already been closed.
		defer srvCloser.Close()
		mode := "disabled, loopback only"
		switch {
		case users > 0 && serveToken != "":
			mode = fmt.Sprintf("%d user account(s) + API token", users)
		case users > 0:
			mode = fmt.Sprintf("%d user account(s)", users)
		case serveToken != "":
			mode = "API token"
		}

		// Report the requested address, not ln.Addr(): a 0.0.0.0 bind reports
		// itself as "[::]", which is accurate and unhelpful. The advertisement
		// still takes its port from the listener, where accuracy matters.
		fmt.Fprintf(cmd.OutOrStdout(), "tidecomb dashboard listening on http://%s (auth: %s)\n",
			serveAddr, mode)

		// Also logged, and not just printed: the stdout line is for a human at
		// a terminal, while this is the record an operator reads afterwards.
		// It carries what the friendly line does not — where the data and the
		// log itself live, and the level in force — so that a log file always
		// opens with enough to orient someone, and so a healthy server's log is
		// never empty. An empty log file is indistinguishable from a broken one.
		slog.Info("server starting",
			"addr", serveAddr, "auth", mode, "data_dir", dataDir,
			"log_file", telemetry.LogFile(), "level", telemetry.Level().String(),
			"api_version", server.APIVersion,
			"trusted_proxies", len(trusted), "secure_cookies", secureCookies)

		err = serveUntilSignal(ln, handler)
		slog.Info("server stopped", "err", err)
		return err
	},
}

// announceOptions resolves the mDNS advertisement this server should start
// with: whether the deployment allows it at all (--announce / the loopback
// heuristic), and the instance/host/TXT to publish if so. The server itself
// starts and stops the responder (internal/server/announce.go) so that the
// announce_enabled setting can toggle it live; this only decides the ceiling
// and the fixed values that toggle uses.
func announceOptions(cmd *cobra.Command, ln net.Listener) server.AnnounceOptions {
	opts := server.AnnounceOptions{External: serveAnnouncedExternally}
	if !announceEnabled(cmd) {
		return opts
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return opts
	}
	host, err := os.Hostname()
	if err != nil {
		host = "" // InstanceName falls back to a generic name
	}
	opts.Available = true
	opts.Instance = discovery.InstanceName(host)
	opts.Host = discovery.HostLabel(host)
	opts.Port = addr.Port
	opts.TXT = discovery.TXT(server.APIVersion)
	return opts
}

// announceEnabled reports whether to publish an mDNS record. Explicit
// --announce always wins; otherwise it follows the listen address, because a
// loopback-only server is one no other device could reach even after finding it.
func announceEnabled(cmd *cobra.Command) bool {
	if cmd.Flags().Changed("announce") {
		return serveAnnounce
	}
	return !loopbackAddr(serveAddr)
}

// serveUntilSignal runs the server until SIGINT/SIGTERM, then drains.
//
// The graceful path is what lets the deferred discovery Close run at all: on an
// abrupt exit no mDNS goodbye is sent and clients keep offering a dead server
// from cache for minutes. SIGTERM matters especially on macOS, where the app
// bundle's wrapper stops this process with Process.terminate().
func serveUntilSignal(ln net.Listener, handler http.Handler) error {
	srv := newHTTPServer(handler)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		return srv.Shutdown(ctx)
	}
}

// resolveDataDir picks the data directory: the override (a --data-dir
// flag value), then $TIDECOMB_DATA_DIR, then the user cache dir.
func resolveDataDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if env := os.Getenv("TIDECOMB_DATA_DIR"); env != "" {
		return env, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating cache dir: %w", err)
	}
	return filepath.Join(cache, "tidecomb"), nil
}

// resolveThumbDir returns the thumbnail/preview cache directory
// ({data-dir}/thumbs) — the single source of truth for where the
// server writes renders and where `cache prune` cleans them up.
func resolveThumbDir(override string) (string, error) {
	dataDir, err := resolveDataDir(override)
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "thumbs"), nil
}

func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// envInt reads an integer environment variable, falling back to def when
// it is unset or unparseable. A typo in the environment should not stop
// the server booting.
func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// envStr reads a string environment variable, falling back to def when unset.
func envStr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func init() {
	serveCmd.Flags().StringVar(&serveAddr, "addr", "127.0.0.1:8080", "listen address")
	serveCmd.Flags().StringVar(&serveToken, "token", "",
		"static API token for scripts/automation (also $TIDECOMB_TOKEN); browsers sign in with user accounts")
	serveCmd.Flags().StringVar(&serveSourceURL, "source-url", envStr("TIDECOMB_SOURCE_URL", ""),
		"where this build's source is published, shown to users (also $TIDECOMB_SOURCE_URL). "+
			"Default: the upstream repository. Set it if you run a modified build: the AGPL requires "+
			"offering your modified source to the people using your server")
	serveCmd.Flags().StringVar(&serveDataDir, "data-dir", "",
		"directory for the thumbnail cache (also $TIDECOMB_DATA_DIR; default: user cache dir)")
	serveCmd.Flags().BoolVar(&serveAnnounce, "announce", false,
		"advertise this server over mDNS so native clients can discover it "+
			"(default: on unless --addr is loopback)")
	serveCmd.Flags().BoolVar(&serveAnnouncedExternally, "announced-externally", false,
		"another process advertises this server over mDNS on its own (the macOS "+
			"app registers through Apple's Bonjour API instead of this server's "+
			"responder). Only changes what Settings > Server reports; never starts "+
			"or stops this server's own responder, which --announce still controls")
	serveCmd.Flags().IntVar(&serveMaintenanceHour, "maintenance-hour",
		envInt("TIDECOMB_MAINTENANCE_HOUR", server.DefaultMaintenanceHour),
		"local hour (0-23) at which scheduled maintenance prefers to run (also $TIDECOMB_MAINTENANCE_HOUR)")
	serveCmd.Flags().BoolVar(&serveNoMaintenance, "no-maintenance", false,
		"disable the background scheduler (scans, log cleanup, sweeps) entirely")
	serveCmd.Flags().IntVar(&serveNice, "nice", envInt("TIDECOMB_NICE", nice.DefaultLevel),
		"scheduling priority for heavy helper processes — photo conversion and "+
			"similarity scans (also $TIDECOMB_NICE). Higher yields more readily to everything "+
			"else on the machine; 0 disables it and runs them at normal priority")
	serveCmd.Flags().IntVar(&serveConvertWorkers, "convert-workers",
		envInt("TIDECOMB_CONVERT_WORKERS", server.DefaultConvertWorkers()),
		"photos to convert at once (also $TIDECOMB_CONVERT_WORKERS). Defaults to half the "+
			"cores, leaving headroom for whatever else the machine runs; raise it when "+
			"the box is idle, or when the HEIC encoder cannot thread and cores sit unused")
	serveCmd.Flags().StringVar(&serveTranscodeFallback, "transcode-fallback",
		envStr("TIDECOMB_TRANSCODE_FALLBACK", "full"),
		"how much video transcoding this server offers for clients that cannot play a "+
			"file directly (also $TIDECOMB_TRANSCODE_FALLBACK): full, copy or off. Direct play is "+
			"never affected. \"copy\" serves only the files that need no video re-encoding "+
			"— a wrong container or an unsupported audio track — which costs a remux and "+
			"suits a low-powered machine; \"full\" adds the real video re-encode, which "+
			"costs roughly a core per viewer watching such a file")
	serveCmd.Flags().IntVar(&serveTranscodeSessions, "transcode-sessions",
		envInt("TIDECOMB_TRANSCODE_SESSIONS", server.DefaultFallbackSessions),
		"video re-encodes to run at once for the transcode fallback (also "+
			"$TIDECOMB_TRANSCODE_SESSIONS). Independent viewers, not workers within one job. "+
			"Remux-only sessions are far cheaper and are allowed well past this number")
	serveCmd.Flags().IntVar(&serveTranscodeMaxHeight, "transcode-max-height",
		envInt("TIDECOMB_TRANSCODE_MAX_HEIGHT", 1080),
		"tallest picture the transcode fallback re-encodes to: 1080, 720 or 480 (also "+
			"$TIDECOMB_TRANSCODE_MAX_HEIGHT). Never upscales. The one lever that decides whether "+
			"an encode keeps ahead of the viewer on slow hardware — 4K at full resolution "+
			"is slower than playback even on fast hardware, which is why a ceiling exists "+
			"at all")
	serveCmd.Flags().StringVar(&serveWhisperModel, "whisper-model",
		envStr("TIDECOMB_WHISPER_MODEL", ""),
		"path to a speech-to-text model file (also $TIDECOMB_WHISPER_MODEL). Empty uses "+
			"the model installed from Settings > Setup under --data-dir, which is "+
			"the ordinary case; set this to point at weights the deployment manages "+
			"itself, or a larger model than the one offered there. A path set here "+
			"that does not resolve disables transcription rather than silently "+
			"falling back — transcribing with weights nobody chose is worse than "+
			"not transcribing")
	serveCmd.Flags().StringVar(&serveMetricsToken, "metrics-token",
		envStr("TIDECOMB_METRICS_TOKEN", ""),
		"credential for GET /metrics (also $TIDECOMB_METRICS_TOKEN). Setting it is what "+
			"turns the endpoint on — /metrics is absent otherwise, except in open "+
			"loopback mode. It authorizes that one route and nothing else, so a "+
			"scrape config is not a key to the whole server; --token is accepted "+
			"as a credential too, but does not by itself expose the endpoint")
	serveCmd.Flags().StringVar(&serveLogLevel, "log-level", envStr("TIDECOMB_LOG_LEVEL", "info"),
		"log level: debug, info, warn or error (also $TIDECOMB_LOG_LEVEL). The Settings "+
			"page can override this at runtime")
	serveCmd.Flags().StringVar(&serveLogFile, "log-file", envStr("TIDECOMB_LOG_FILE", ""),
		"log file path (also $TIDECOMB_LOG_FILE; default: tidecomb.log in the data dir, \"off\" "+
			"for stderr only). Logs always go to stderr as well, so `docker logs` and "+
			"journald keep working")
	serveCmd.Flags().StringVar(&serveTrustedProxies, "trusted-proxies",
		envStr("TIDECOMB_TRUSTED_PROXIES", ""),
		"comma-separated CIDRs (or single addresses) of reverse proxies whose "+
			"X-Forwarded-For and X-Forwarded-Proto are believed (also $TIDECOMB_TRUSTED_PROXIES). "+
			"Empty (the default): the connecting address is the client and those headers are "+
			"ignored. Behind a proxy or tunnel, set it to the proxy's address or network so the "+
			"login limit counts each client separately and HTTPS is recognised")
	serveCmd.Flags().BoolVar(&serveSecureCookies, "secure-cookies", false,
		"always mark the session cookie Secure (also $TIDECOMB_SECURE_COOKIES). Only when "+
			"every client reaches the server over HTTPS: browsers drop a Secure cookie on "+
			"plain HTTP. Not needed when a trusted proxy sends X-Forwarded-Proto")
	serveCmd.Flags().StringVar(&servePasswordPolicy, "password-policy",
		envStr("TIDECOMB_PASSWORD_POLICY", ""),
		"the weakest password policy allowed: home (8 characters), standard (12) or exposed (14) "+
			"(also $TIDECOMB_PASSWORD_POLICY; default home). Every policy also refuses common "+
			"passwords and the username. Settings > Server can choose a stricter policy, never a "+
			"weaker one. Applies to passwords set from now on, including the "+
			"$TIDECOMB_ADMIN_PASSWORD seed, which stops startup if it falls short")
	rootCmd.AddCommand(serveCmd)
}

// passwordFloorOption resolves --password-policy. Like proxyOptions, a value
// that does not parse stops the server rather than running weaker than asked.
func passwordFloorOption() (passwords.Policy, error) {
	if servePasswordPolicy == "" {
		return passwords.Default, nil
	}
	p, err := passwords.Parse(servePasswordPolicy)
	if err != nil {
		return "", fmt.Errorf("--password-policy / $TIDECOMB_PASSWORD_POLICY: %w", err)
	}
	return p, nil
}

// proxyOptions resolves --trusted-proxies and --secure-cookies (and their
// environment variables). Unlike envInt, a value that does not parse stops
// the server: silently running without a protection the operator asked for
// is worse than not starting.
func proxyOptions(cmd *cobra.Command) ([]netip.Prefix, bool, error) {
	trusted, err := server.ParseTrustedProxies(serveTrustedProxies)
	if err != nil {
		return nil, false, fmt.Errorf("--trusted-proxies / $TIDECOMB_TRUSTED_PROXIES: %w", err)
	}
	secure := serveSecureCookies
	if v := os.Getenv("TIDECOMB_SECURE_COOKIES"); v != "" && !cmd.Flags().Changed("secure-cookies") {
		if secure, err = strconv.ParseBool(v); err != nil {
			return nil, false, fmt.Errorf("$TIDECOMB_SECURE_COOKIES=%q: want true or false", v)
		}
	}
	return trusted, secure, nil
}

// transcodeCeiling maps --transcode-max-height onto the box a re-encoded
// picture is fitted inside.
//
// An allow-list rather than a free integer because the value is not a
// preference to be dialled: each rung is a 16:9 frame the encoder is known
// to keep ahead of playback on progressively slower hardware, and an
// arbitrary number invites 361 or 1079, which cost the same as the rung
// above and look worse. Both axes are given because the fit is
// force_original_aspect_ratio=decrease, so a 4:3 source lands inside the
// box rather than being stretched to it.
func transcodeCeiling(h int) (int, int, error) {
	switch h {
	case 0, 1080:
		return 1920, 1080, nil
	case 720:
		return 1280, 720, nil
	case 480:
		return 854, 480, nil
	}
	return 0, 0, fmt.Errorf("unsupported --transcode-max-height %d: want 1080, 720 or 480", h)
}
