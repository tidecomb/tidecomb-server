package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/hls"
	"github.com/tidecomb/tidecomb-server/internal/keyframes"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/search"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// FallbackMode is how much of the transcode fallback a deployment offers.
//
// Three values rather than a boolean, because the middle one is the
// product's actual position on weak hardware and the docs already promise
// it: the **stream-copy path costs a demux and a remux**, about what direct
// play costs, while a video re-encode costs roughly a core per viewer. A
// Raspberry Pi cannot serve the second and serves the first perfectly well.
// Offering only on/off would force such a machine to choose between
// stalling badly and losing a feature it can afford.
type FallbackMode int

// ⚠️ Ordered most-permissive-first so that the **zero value is
// FallbackFull**, the documented default, matching how every other zero in
// Options means "the default" rather than "nothing".
//
// The first cut ordered these the other way, which read more naturally
// (off, copy, full) and made the zero value *off* — so a caller that built
// a Server without mentioning transcoding got the feature silently
// switched off. The server's own tests caught it, which is the only reason
// this note exists rather than a bug report. Narrowing is therefore
// `narrow()` below rather than a bare `<`.
const (
	// FallbackFull serves everything, including a real video re-encode.
	FallbackFull FallbackMode = iota
	// FallbackCopy serves only what can be produced without a video
	// encode — the container-only and audio-only failure classes.
	FallbackCopy
	// FallbackOff serves no fallback at all. A file that fails direct play
	// stays failed.
	FallbackOff
)

// narrow returns the more restrictive of two modes.
//
// Named rather than written as a comparison at each call site: which
// direction is "less" depends on the iota order above, and that order is
// chosen for the zero value rather than for readability.
func (m FallbackMode) narrow(o FallbackMode) FallbackMode {
	if o > m {
		return o
	}
	return m
}

// ParseFallbackMode reads the --transcode-fallback flag.
func ParseFallbackMode(s string) (FallbackMode, error) {
	switch s {
	case "off":
		return FallbackOff, nil
	case "copy":
		return FallbackCopy, nil
	case "full", "":
		return FallbackFull, nil
	}
	return FallbackOff, fmt.Errorf("unknown transcode fallback mode %q: want off, copy or full", s)
}

func (m FallbackMode) String() string {
	switch m {
	case FallbackOff:
		return "off"
	case FallbackCopy:
		return "copy"
	default:
		return "full"
	}
}

// allows reports whether this mode will serve a file with the given plan.
func (m FallbackMode) allows(p hls.Plan) bool {
	switch m {
	case FallbackOff:
		return false
	case FallbackCopy:
		return !p.EncodesVideo()
	default:
		return true
	}
}

// DefaultFallbackSessions is how many video re-encodes run at once when
// nothing says otherwise.
//
// A flat number, and a small one, because this server's stated position is
// low hardware requirements: three concurrent x264 encodes is already more
// than a modest box has to give. It is deliberately not the shape
// DefaultConvertWorkers has — that bounds workers *within* one pass, where
// this bounds independent viewers.
const DefaultFallbackSessions = 3

// copySessionMultiple is how many stream-copy sessions are admitted per
// encode slot.
//
// ⚠️ The cap is **priced, not counted**, and this is the multiplier that
// does it. Refusing someone a session that costs a demux and a remux
// because three other people are watching is a worse answer than the
// machine can justify — and it is not hypothetical: the Apple client's
// survey found 54 of its 553 unplayable files are exactly this free case,
// and AVFoundation turns a refusal into a hard failure rather than a wait
// (it retries a 503 about nine times and ignores Retry-After entirely).
//
// Four rather than unlimited because a copy session is still an ffmpeg
// process and a segment directory, and unbounded processes is not a bound.
// Not configurable: it is a ratio between two costs, not a preference, and
// the operator already sets the number it multiplies.
const copySessionMultiple = 4

// fallbackIdle is how long a session survives with nobody asking it for
// anything. A player that is merely paused keeps its session — it will
// want the next segment when the viewer returns — but a closed tab sends
// nothing at all, and there is no event that tells the server about it.
// A minute is long enough to ride out a re-buffer on the bad link this is
// verified against, and short enough that a closed tab is not holding an
// ffmpeg process and a slot for long.
const fallbackIdle = 60 * time.Second

// fallbackSweep is how often idle sessions are collected.
const fallbackSweep = 15 * time.Second

// errFallbackBusy is the honest answer when every slot is taken. It is
// reported as 503 with Retry-After rather than queued: a viewer waiting an
// unknown length of time behind someone else's film is the silent spinner
// this feature exists to remove, wearing a different hat.
var errFallbackBusy = errors.New("the server is already transcoding as many videos as it can at once")

// errFallbackOff is the answer when the operator has switched this off, or
// narrowed it to the cheap path and this file needs the expensive one. It
// is not a failure and not retryable, so it is reported as 501 rather than
// 503: nothing the viewer waits for will change it.
var errFallbackOff = errors.New("this server is not configured to transcode video for playback")

// errFallbackEncodeOff is the narrower case, kept separate so the message
// can say the useful thing: other files will still work here.
var errFallbackEncodeOff = errors.New("this server only transcodes files that need no video re-encoding, and this file does")

// fallbacks tracks the live transcode sessions, one per viewer per file.
//
// Deliberately not modelled on the single-slot converter registry
// (convertjob.go). That one exists to make a *pass* exclusive, because
// several bulk conversions at once finish no sooner. These are
// independent viewers who each need their own playhead, so the registry's
// job is to bound how many there are, not to admit one.
type fallbacks struct {
	// dir holds one subdirectory per session. It sits beside the thumbnail
	// cache rather than inside it, because `cache prune` sweeps that by
	// access time and must not find live segments to reason about.
	dir string

	// maxEncode is how many video re-encodes may run at once; stream-copy
	// sessions are admitted up to copySessionMultiple times that. Zero
	// means DefaultFallbackSessions.
	maxEncode int

	mu sync.Mutex
	m  map[string]*live
	// oneShot counts video re-encodes that hold an encode slot without a
	// *live entry in m — the download-transcode endpoint (media.go), which
	// runs one ffmpeg to completion and serves the result rather than
	// keeping a session open for a playhead. Counted in room()'s tally
	// alongside m so a download and a live viewer draw from the same
	// --transcode-sessions budget: both cost roughly a core of x264 on the
	// same machine, and a deployment that said "one at a time" meant that
	// literally, not "one live viewer, plus as many downloads as ask".
	oneShot int
	// oneShotCopy is oneShot's counterpart for the cheap class: one-shot
	// runs that do no video re-encode — a remux-only ?transcode=video
	// download and a ?max_bitrate= audio download (media.go). They draw
	// from the remux allowance (maxEncode*copySessionMultiple) beside live
	// copy sessions, never from the encode slots, so a phone syncing music
	// cannot keep a viewer's video from starting (TC-0183).
	oneShotCopy int
	// sweeping guards against starting more than one expiry goroutine. The
	// sweep starts with the first session rather than at boot, so a server
	// nobody ever asks for a fallback runs no extra goroutine.
	sweeping bool
}

// newFallbacks builds the registry, clearing anything an earlier process
// left behind. Segments are worthless across a restart — the sessions that
// gave them meaning are gone — so a hard kill's leftovers are removed here
// rather than accumulating until someone notices the disk.
func newFallbacks(dir string, maxEncode int) *fallbacks {
	if dir != "" {
		os.RemoveAll(dir)
	}
	if maxEncode <= 0 {
		maxEncode = DefaultFallbackSessions
	}
	return &fallbacks{dir: dir, maxEncode: maxEncode, m: make(map[string]*live)}
}

// live is one running session plus the one thing admission needs to know
// about it after it has started: what it costs.
type live struct {
	s       *hls.Session
	encodes bool
}

// room reports whether another session of this cost may start. Called with
// the lock held.
//
// The two classes are counted separately rather than against one shared
// budget, so a full encode roster can never crowd out the near-free path —
// which is the whole point of pricing them differently.
func (f *fallbacks) room(encodes bool) bool {
	var enc, cp int
	for _, l := range f.m {
		if l.encodes {
			enc++
		} else {
			cp++
		}
	}
	enc += f.oneShot
	cp += f.oneShotCopy
	if encodes {
		return enc < f.maxEncode
	}
	return cp < f.maxEncode*copySessionMultiple
}

// acquireEncode reserves one video-encode slot for a one-shot job that has
// no *live session to register — see oneShot's own comment. Pairs with
// releaseEncode, which the caller must run (typically via defer) exactly
// once whether or not the job itself succeeds.
func (f *fallbacks) acquireEncode() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.room(true) {
		return false
	}
	f.oneShot++
	return true
}

// releaseEncode gives back a slot acquireEncode reserved.
func (f *fallbacks) releaseEncode() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oneShot--
}

// acquireCopy reserves one remux-allowance slot for a one-shot job that
// re-encodes no video (oneShotCopy). Pairs with releaseCopy exactly as
// acquireEncode pairs with releaseEncode.
func (f *fallbacks) acquireCopy() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.room(false) {
		return false
	}
	f.oneShotCopy++
	return true
}

func (f *fallbacks) releaseCopy() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oneShotCopy--
}

// has reports whether key already has a live session, so the work that
// only a new session needs (the keyframe probe) is skipped for every
// segment request after the first.
func (f *fallbacks) has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.m[key]
	return ok
}

// session returns the caller's session for rec, starting one if needed.
func (f *fallbacks) session(ctx context.Context, key string, o hls.Options) (*hls.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l, ok := f.m[key]; ok {
		return l.s, nil
	}
	if f.dir == "" {
		return nil, errors.New("the transcode fallback needs a cache directory, which this server has none of")
	}
	if !f.room(o.Plan.EncodesVideo()) {
		return nil, errFallbackBusy
	}
	// The key mixes an identity with a file id, neither of which is safe
	// to put in a path, so the directory is named by its digest.
	sum := sha256.Sum256([]byte(key))
	o.Dir = filepath.Join(f.dir, hex.EncodeToString(sum[:8]))
	s, err := hls.New(ctx, o)
	if err != nil {
		return nil, err
	}
	f.m[key] = &live{s: s, encodes: o.Plan.EncodesVideo()}
	f.startSweep(ctx)
	return s, nil
}

// limit is the concurrent video re-encode cap in force.
func (f *fallbacks) limit() int {
	if f.maxEncode <= 0 {
		return DefaultFallbackSessions
	}
	return f.maxEncode
}

// counts reports how many sessions of each class are running, for the
// settings page. Making the cost visible is half of bounding it.
func (f *fallbacks) counts() (encoding, copying int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.m {
		if l.encodes {
			encoding++
		} else {
			copying++
		}
	}
	encoding += f.oneShot
	copying += f.oneShotCopy
	return encoding, copying
}

// startSweep launches the expiry loop. Called with the lock held.
func (f *fallbacks) startSweep(ctx context.Context) {
	if f.sweeping {
		return
	}
	f.sweeping = true
	go func() {
		t := time.NewTicker(fallbackSweep)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				f.Close()
				return
			case <-t.C:
				f.expire()
			}
		}
	}()
}

// expire closes every session nobody has asked anything of recently.
func (f *fallbacks) expire() {
	f.mu.Lock()
	var dead []*hls.Session
	for k, l := range f.m {
		if l.s.Idle() > fallbackIdle {
			dead = append(dead, l.s)
			delete(f.m, k)
		}
	}
	f.mu.Unlock()
	// Outside the lock: Close waits for an ffmpeg to be reaped, and no
	// other request should queue behind that.
	for _, s := range dead {
		s.Close()
	}
}

// drop closes every viewer's session for one file, whose bytes have changed
// under it: a session keeps the segments it made and the plan it started with.
// The next request opens a fresh one.
func (f *fallbacks) drop(fileID string) {
	f.mu.Lock()
	var stale []*hls.Session
	for k, l := range f.m {
		if strings.HasSuffix(k, "\x00"+fileID) {
			stale = append(stale, l.s)
			delete(f.m, k)
		}
	}
	f.mu.Unlock()
	for _, s := range stale {
		s.Close()
	}
}

// Close stops every session and removes what they wrote. Safe to call more
// than once, and called from both Server.Close and the sweep's own
// shutdown path.
func (f *fallbacks) Close() error {
	f.mu.Lock()
	all := make([]*hls.Session, 0, len(f.m))
	for k, l := range f.m {
		all = append(all, l.s)
		delete(f.m, k)
	}
	f.mu.Unlock()
	for _, s := range all {
		s.Close()
	}
	if f.dir != "" {
		os.RemoveAll(f.dir)
	}
	return nil
}

// fallbackDir names the session directory, under the thumbnail cache —
// the only cache location the server is handed, and already the answer to
// "where may this process write scratch files".
//
// A subdirectory of it, not a sibling and not a file among the renders.
// thumbcache.Prune reads that directory one level deep and skips
// directories outright, so live segments are invisible to it; and putting
// them under the cache rather than beside it keeps the whole feature
// inside the tree `cache prune` and the packaging already know about.
//
// Empty in, empty out: a server with no cache directory cannot open a
// session, and says so rather than writing somewhere unexpected.
func fallbackDir(thumbDir string) string {
	if thumbDir == "" {
		return ""
	}
	return filepath.Join(thumbDir, "hls")
}

// hlsFile resolves the record behind an HLS request and checks it is a
// video the fallback can actually serve, writing the error response itself
// when it is not. A nil result means the response is already written.
func (s *Server) hlsFile(w http.ResponseWriter, r *http.Request) (*search.Result, string, hls.Plan) {
	var none hls.Plan
	rec := s.fileByID(w, r)
	if rec == nil {
		return nil, "", none
	}
	lib, err := s.library(r.Context(), rec.Library)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return nil, "", none
	}
	if fileKind(rec, lib) != config.MediaTypeVideo {
		jsonError(w, http.StatusUnsupportedMediaType,
			"the transcode fallback is only for videos")
		return nil, "", none
	}
	// No duration means no segment count, and therefore no timeline to
	// hand the player. It happens for a file whose metadata extraction
	// failed — notably the zero-byte files the library survey turned up —
	// and saying so beats producing a playlist with nothing in it.
	if rec.Duration == nil || *rec.Duration <= 0 {
		jsonError(w, http.StatusConflict,
			"this file's duration is not known, so it cannot be segmented; re-scan the library")
		return nil, "", none
	}
	if !remux.Available() {
		jsonError(w, http.StatusNotImplemented,
			"the transcode fallback needs ffmpeg, which is not installed")
		return nil, "", none
	}
	// The operator's mode is checked here rather than at the segment,
	// because the playlist is the first thing a client asks for and a
	// refusal it can act on beats one that arrives after the player has
	// committed to a source. 501 rather than 503: no amount of waiting
	// changes a configuration.
	abs, err := s.absPath(r.Context(), rec)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return nil, "", none
	}
	_, audioCodec := s.playableAudio(rec, abs)
	plan := hls.PlanFor(strv(rec.VideoCodec), audioCodec)
	if plan.Video == hls.Copy {
		// A copy into MPEG-TS cannot carry the display rotation a phone video
		// has, and a copy of anything but 8-bit 4:2:0 (High 10, 4:2:2) is a
		// picture most devices show black, so such a file must be re-encoded.
		// Only a copy plan needs the question asked.
		facts := s.videoFacts(abs)
		plan = plan.WithRotation(facts.rotation).WithPixFmt(facts.pixFmt)
	}
	if mode := s.fallbackMode(r.Context()); !mode.allows(plan) {
		err := errFallbackOff
		if mode == FallbackCopy {
			err = errFallbackEncodeOff
		}
		jsonError(w, http.StatusNotImplemented, err.Error())
		return nil, "", none
	}
	return rec, abs, plan
}

// fallbackMode is the mode actually in force: the flag's value, narrowed by
// whatever the operator has chosen in the dashboard.
//
// Two sources rather than one, and the setting can only reduce, which is
// the rule the metrics and mDNS switches already follow: the flags decide
// what a deployment is *able* to do, so a compose file still fully
// describes it, and the dashboard can only take capability away.
func (s *Server) fallbackMode(ctx context.Context) FallbackMode {
	m := s.fallbackFlagMode
	if v := s.store.TranscodeFallback(ctx); v != "" {
		if stored, err := ParseFallbackMode(v); err == nil {
			m = m.narrow(stored)
		}
	}
	return m
}

// handleHLSPlaylist serves the media playlist for the transcode fallback.
//
// It starts nothing. The playlist is computed from the duration already in
// the index (internal/hls.Playlist), so a client may ask for it the moment
// direct play fails without committing the server to any work — the first
// segment request is what does that. It is also what gives the player the
// whole timeline up front, and therefore a working scrub bar over a file
// that has not been transcoded yet.
func (s *Server) handleHLSPlaylist(w http.ResponseWriter, r *http.Request) {
	rec, _, _ := s.hlsFile(w, r)
	if rec == nil {
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	// Not cached: a re-scan can change a file's duration under a stable
	// id, and a stale playlist would describe a timeline that no longer
	// matches the segments served against it. The document is a couple of
	// kilobytes, fetched once per viewing.
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, hls.Playlist(*rec.Duration))
}

// handleHLSSegment serves one segment, producing it if it does not already
// exist. This is where the transcode actually happens.
func (s *Server) handleHLSSegment(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("seg")
	n, err := strconv.Atoi(strings.TrimSuffix(name, ".ts"))
	if err != nil || !strings.HasSuffix(name, ".ts") {
		jsonError(w, http.StatusNotFound, "not a segment name: "+name)
		return
	}
	rec, abs, plan := s.hlsFile(w, r)
	if rec == nil {
		return
	}

	// Keyed by identity as well as file: two viewers of the same film are
	// at different points in it, and one session cannot serve two
	// playheads without each restarting the other's producer.
	key := caller(r).userID + "\x00" + rec.ID
	if !s.fallbacks.has(key) {
		plan = s.alignedPlan(r.Context(), rec, abs, plan, n)
	}
	audioTrack, _ := s.playableAudio(rec, abs)
	sess, err := s.fallbacks.session(s.ctx, key, hls.Options{
		Src:        abs,
		Duration:   *rec.Duration,
		Plan:       plan,
		AudioTrack: audioTrack,
		FileID:     rec.ID,
		MaxWidth:   s.transcodeMaxWidth,
		MaxHeight:  s.transcodeMaxHeight,
	})
	if err != nil {
		if errors.Is(err, errFallbackBusy) {
			slog.Debug("transcode fallback busy", "file_id", rec.ID, "segment", n, "video", plan.Video)
			w.Header().Set("Retry-After", "10")
			jsonError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		s.internalError(w, err)
		return
	}

	path, err := sess.Segment(r.Context(), n)
	if err != nil {
		s.hlsSegmentError(w, r, rec, n, err)
		return
	}
	// Opened rather than served by name: the window sweep may unlink this
	// segment moments after the session hands it over, and an open
	// descriptor still reads the unlinked file.
	f, err := os.Open(path)
	if err != nil {
		s.hlsSegmentError(w, r, rec, n, err)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "video/mp2t")
	// Private and short-lived: the bytes are reproducible but the file
	// behind them is deleted within seconds, so there is nothing to
	// revalidate against. A player re-reading a segment it already holds
	// is served from its own buffer, not from here.
	w.Header().Set("Cache-Control", "private, no-store")

	counted := &countingWriter{ResponseWriter: w}
	// An empty name and zero mod time: the Content-Type is set above, and
	// there is no meaningful Last-Modified for something generated on
	// demand and thrown away.
	http.ServeContent(counted, r, "", time.Time{}, f)
	s.metrics.MediaBytesSent(rec.Library, rec.Type, counted.n)
}

// alignedPlan is plan, with a stream-copied video switched to a re-encode
// when its keyframes are too far apart for the copy to keep to the
// playlist's timeline (hls.CopyDrifts). Probed once per session, in a
// bounded window from the first segment asked for.
//
// Left as a copy when the operator allows only copies (the drift is the
// lesser failure than a refusal), when ffprobe is missing, or when the
// probe fails: the copy path is what every such file had before.
func (s *Server) alignedPlan(ctx context.Context, rec *search.Result, abs string, plan hls.Plan, n int) hls.Plan {
	if plan.Video != hls.Copy || !keyframes.Available() {
		return plan
	}
	if !s.fallbackMode(ctx).allows(hls.Plan{Video: hls.Encode, Audio: plan.Audio}) {
		return plan
	}
	from := min(float64(n)*hls.SegmentDuration, max(0, *rec.Duration-hls.ProbeWindow))
	started := time.Now()
	times, err := keyframes.Index(ctx, abs, keyframes.NewWindow(from, hls.ProbeWindow))
	if err != nil {
		slog.Warn("transcode fallback keyframe probe failed; copying", "file_id", rec.ID, "err", err)
		return plan
	}
	drifts := hls.CopyDrifts(times)
	slog.Info("transcode fallback session", "file_id", rec.ID, "segment", n,
		"keyframes", len(times), "window_s", hls.ProbeWindow, "re_encode", drifts,
		"probe", time.Since(started).Round(time.Millisecond))
	if drifts {
		plan.Video = hls.Encode
	}
	return plan
}

// hlsSegmentError turns a production failure into a response, and reports
// the ones that mean something is wrong with the server or the file.
func (s *Server) hlsSegmentError(w http.ResponseWriter, r *http.Request, rec *search.Result, n int, err error) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The viewer navigated away or seeked past this segment while it
		// was being produced. Routine, and there is nobody left to tell.
		slog.Debug("transcode fallback segment abandoned", "file_id", rec.ID, "segment", n)
		return
	case errors.Is(err, hls.ErrNoSegment):
		jsonError(w, http.StatusNotFound, err.Error())
		return
	case errors.Is(err, hls.ErrClosed):
		// Expired underneath the request, or the server is shutting down.
		// Retryable: the next request opens a fresh session, which lands
		// on a segment boundary — the same reconnect the shutdown grace
		// already assumes a client makes (internal/cli/serve.go).
		slog.Debug("transcode fallback session expired", "file_id", rec.ID, "segment", n)
		w.Header().Set("Retry-After", "1")
		jsonError(w, http.StatusServiceUnavailable, "transcode session expired; retry")
		return
	}
	// A real failure: ffmpeg could not produce this segment. Reported
	// rather than only logged, because unlike the sync cap's stream this
	// is a file the user actively tried to watch and got nothing from.
	s.report(r.Context(), telemetry.Signal{
		Library: rec.Library, FileID: rec.ID, Path: rec.Path,
		Detail: fmt.Sprintf("transcode fallback segment %d failed", n),
		Err:    err,
	})
	s.internalError(w, err)
}

// videoProbe is what the fallback needs to know about a file's video beyond the
// codec the index holds.
type videoProbe struct {
	rotation int      // display rotation in degrees
	pixFmt   string   // ffprobe pix_fmt, e.g. "yuv420p10le"; "" when unknown
	audio    []string // codec of every audio stream, in file order
}

// playableAudio is the audio stream to send and its codec ("" when there is no
// sound ffmpeg can decode). The index only names a codec, and it can be that of
// a stream nothing decodes; which stream it is has to come from the file.
func (s *Server) playableAudio(rec *search.Result, abs string) (int, string) {
	if rec.AudioCodec == nil || !mediainfo.CanHideAudio(abs) {
		return 0, strv(rec.AudioCodec)
	}
	codecs := s.videoFacts(abs).audio
	if len(codecs) == 0 { // the probe failed
		return 0, strv(rec.AudioCodec)
	}
	n := mediainfo.FirstDecodableAudio(codecs)
	switch {
	case n < 0:
		return 0, ""
	case n == 0:
		return 0, strv(rec.AudioCodec)
	}
	return n, codecs[n]
}

// videoFacts probes the file's video (zero value when it cannot be read). It is
// asked for every segment of a session, so the answer is kept until the
// file changes.
func (s *Server) videoFacts(abs string) videoProbe {
	info, err := os.Stat(abs)
	if err != nil {
		return videoProbe{}
	}
	type entry struct {
		mtime time.Time
		size  int64
		facts videoProbe
	}
	if v, ok := s.probeFacts.Load(abs); ok {
		if e := v.(entry); e.mtime.Equal(info.ModTime()) && e.size == info.Size() {
			return e.facts
		}
	}
	tech, err := mediainfo.Probe(abs)
	if err != nil {
		return videoProbe{}
	}
	f := videoProbe{rotation: tech.Rotation, pixFmt: tech.VideoFormat.PixFmt, audio: tech.AudioCodecs}
	s.probeFacts.Store(abs, entry{info.ModTime(), info.Size(), f})
	return f
}
