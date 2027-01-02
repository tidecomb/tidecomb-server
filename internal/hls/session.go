package hls

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// The window a session keeps around the playhead, in segments.
//
// These two numbers, and nothing else, are what bounds a session's cost.
// At most segmentsAhead+segmentsBehind+2 segments are ever on disk — call
// it 32 seconds of media — **whether the file is 200 MB or 8 GB**, which
// is the property the whole design was chosen for. At a 4 Mbps re-encode
// that is roughly 16 MB per session; measured at 528 KB for a 320x240
// test source whose 120-second self is 2.7 MB.
//
// Four ahead is about sixteen seconds of buffer: enough that the encoder
// can fall behind briefly without the viewer seeing it, and enough to ride
// out the deliberately bad link the fallback is verified against, while
// still being work thrown away if the viewer seeks. Two behind covers the
// small backward jump a player makes when it re-buffers, so the ordinary
// case does not pay for a restart.
const (
	segmentsAhead  = 4
	segmentsBehind = 2
)

// pollInterval is how often a producer's output directory is inspected for
// finished segments. It is a poll rather than a filesystem watch because a
// watch would be a new dependency to save 50ms on a directory that never
// holds more than a handful of entries — and because the same tick is what
// applies the window throttle, which has to happen whether or not anyone
// is currently asking for a segment. A viewer who pauses is exactly the
// case where nothing arrives to drive the loop.
const pollInterval = 50 * time.Millisecond

// segmentBudget bounds how long one request will wait for its segment
// before giving up. It is generous because a slow machine encoding a 4K
// source is slow, not broken; it exists so a wedged producer surfaces as
// an error the player can act on rather than a connection that never
// answers — the silent-hang failure this whole feature exists to remove.
const segmentBudget = 90 * time.Second

// ErrNoSegment reports a request for a segment index the file does not
// have. Callers turn it into a 404.
var ErrNoSegment = errors.New("hls: no such segment")

// ErrClosed reports a request against a session that has been shut down,
// by expiry or by server shutdown.
var ErrClosed = errors.New("hls: session closed")

// Options describes one session.
type Options struct {
	// Src is the absolute path of the source video.
	Src string
	// Dir is the session's own directory. The session creates it, owns
	// everything in it, and removes it on Close, so it must not be shared.
	Dir string
	// Duration is the file's playback length in seconds, taken from the
	// index. It fixes the segment count and therefore the whole timeline,
	// which is why nothing here has to probe the file to answer a request.
	Duration float64
	// Plan is what to do with each stream (PlanFor).
	Plan Plan
	// AudioTrack is which of the file's audio streams to send, counted from 0
	// (mediainfo.FirstDecodableAudio).
	AudioTrack int
	// FileID is the record id, for the log only: a producer start and a
	// producer failure name the file by it, never by its path.
	FileID string
	// MaxWidth and MaxHeight bound a re-encoded picture. Zero means the
	// package defaults (defaultMaxWidth/Height, i.e. 1080p).
	//
	// Per-session rather than a package constant because the operator sets
	// it: the ceiling is the one lever measured to matter on slow hardware
	// (2.7x, see args.go), and a machine that cannot hold realtime at 1080p
	// can at 720p. It never upscales, so lowering it only ever removes
	// work.
	MaxWidth, MaxHeight int
}

// Ceiling is the box a re-encoded picture is fitted inside (turned for a
// portrait one, see EncodeArgs), with the
// package defaults filled in. Exported because the settings page reports
// the value in force, which is not the same as the value configured.
func (o Options) Ceiling() (int, int) {
	w, h := o.MaxWidth, o.MaxHeight
	if w <= 0 {
		w = defaultMaxWidth
	}
	if h <= 0 {
		h = defaultMaxHeight
	}
	return w, h
}

// command starts one producer process.
//
// It is a variable so the window tests can substitute a stand-in that
// writes segment files as fast as it can: proving that the throttle bounds
// what lands on disk should not depend on ffmpeg being installed, and
// should not take as long as really encoding four segments of video.
var command = func(ctx context.Context, o Options, n int) *exec.Cmd {
	// nice, for the same reason internal/remux runs ffmpeg niced: this is
	// a real video encode that will take every core it can get, and it
	// must not compete at full priority with the server answering
	// requests — including the request waiting on this very process.
	return nice.CommandContext(ctx, "ffmpeg", o.args(n)...)
}

// producer is one ffmpeg run, writing segments from start onwards.
type producer struct {
	cancel context.CancelFunc
	proc   *os.Process
	// start is the first segment index this run writes; next is the index
	// it is working on now, so next-start is how many it has finished.
	start int
	next  int
	// paused records whether the window throttle has suspended it.
	paused bool
	// done is closed once the process has exited and been reaped; err is
	// its exit status, valid only after done.
	done chan struct{}
	err  error
	// stderr keeps the end of what ffmpeg said, so a failure carries the
	// reason and not only "exit status 1" (runs with -v error, so it says
	// little unless something is wrong).
	stderr *tailBuffer
}

func (p *producer) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Session produces the segments of one file for one viewer.
//
// One ffmpeg runs at a time, seeked to wherever the viewer is. Requests
// are what drive it: a segment already on disk is served immediately, a
// segment the running producer is about to write is waited for, and
// anything else stops the producer and starts a new one at that point.
// That last case is both a seek and the throttle's restart, which is why
// there is only one mechanism here rather than two.
type Session struct {
	opt  Options
	segs int

	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// changed is closed and replaced on every observable change, so a
	// waiter can select on it alongside its request context. A
	// sync.Cond cannot be cancelled, and a request whose viewer has
	// navigated away must not hold a goroutine for the full budget.
	changed chan struct{}
	prod    *producer
	// leaving are producers that have been killed but not yet reaped. A
	// new run must not start until they are gone, or two ffmpegs would be
	// writing the same segment filenames at once.
	leaving []*producer
	// head is the last segment index requested — the playhead the window
	// is kept around.
	head   int
	last   time.Time
	closed bool
}

// New opens a session. ctx bounds every process it starts, so cancelling
// it (server shutdown) kills the producer even if Close is never reached.
func New(ctx context.Context, o Options) (*Session, error) {
	if o.Src == "" {
		return nil, errors.New("hls: no source")
	}
	if o.Duration <= 0 {
		// Without a duration there is no segment count, and therefore no
		// playlist and no timeline. The caller checks this first and
		// reports it properly; this is the package's own guard.
		return nil, errors.New("hls: file duration is unknown")
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	sctx, cancel := context.WithCancel(ctx)
	return &Session{
		opt:     o,
		segs:    SegmentCount(o.Duration),
		ctx:     sctx,
		cancel:  cancel,
		changed: make(chan struct{}),
		last:    time.Now(),
	}, nil
}

// Segments is how many segments this file has.
func (s *Session) Segments() int { return s.segs }

// Idle reports how long since the last segment request, for the registry's
// expiry sweep.
func (s *Session) Idle() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.last)
}

// Segment returns the path of a complete segment file, producing it if
// necessary. The file is guaranteed to be whole: ffmpeg writes each
// segment under a temporary name and renames it only when finished, so its
// mere existence is the completion signal.
//
// The returned path may be deleted by the window sweep shortly afterwards,
// so a caller must open it rather than remembering it. On Unix an open
// descriptor survives the unlink, which is why the handler serves from an
// open file.
func (s *Session) Segment(ctx context.Context, n int) (string, error) {
	if n < 0 || n >= s.segs {
		return "", fmt.Errorf("%w: %d (file has %d)", ErrNoSegment, n, s.segs)
	}
	deadline := time.Now().Add(segmentBudget)

	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.closed {
			return "", ErrClosed
		}
		// Setting the playhead before anything else is what makes a seek
		// work: the window, the pruning and the throttle all read it, so
		// they follow the viewer rather than the producer.
		s.head = n
		s.last = time.Now()

		if _, err := os.Stat(s.path(n)); err == nil {
			s.applyWindow()
			return s.path(n), nil
		}
		if p := s.prod; p != nil && p.ended() && p.start == n && p.next == n {
			// The run started specifically to produce this segment exited
			// without writing it. That is the file, not the window —
			// restarting again would spin forever on a broken source.
			return "", fmt.Errorf("hls: producing segment %d of %s: %w",
				n, filepath.Base(s.opt.Src), producerErr(p))
		}
		if !s.covers(n) {
			if err := s.restart(n); err != nil {
				return "", err
			}
			continue
		}
		s.applyWindow()
		if err := s.await(ctx, deadline); err != nil {
			return "", err
		}
	}
}

// producerErr describes why a run ended, including the case where it
// exited cleanly having produced nothing — a duration in the index that
// overruns the real file, so the last segment has no media in it.
func producerErr(p *producer) error {
	said := p.stderr.String()
	switch {
	case p.err != nil && said != "":
		return fmt.Errorf("%w: %s", p.err, said)
	case p.err != nil:
		return p.err
	case said != "":
		return fmt.Errorf("the producer exited without writing it: %s", said)
	}
	return errors.New("the producer exited without writing it")
}

// covers reports whether the running producer is close enough to segment n
// that waiting beats restarting.
//
// The bar is deliberately tight: only the segment being written now and
// the one after it. Sequential playback never needs more, because the
// producer runs segmentsAhead in front and those segments are already on
// disk by the time they are asked for. Anything further away is a seek,
// and seeking straight there costs one ffmpeg start, where waiting would
// cost however long it takes to encode everything in between.
//
// A segment *below* next that is not on disk has been produced and pruned,
// so it also needs a restart — which is why this is a lower bound and not
// just an upper one.
func (s *Session) covers(n int) bool {
	p := s.prod
	if p == nil || p.ended() {
		return false
	}
	return n >= p.next && n <= p.next+1
}

// restart stops whatever is running and starts a new producer at segment n.
func (s *Session) restart(n int) error {
	s.retire(s.prod)
	s.drain()
	if s.closed {
		return ErrClosed
	}
	if s.prod != nil {
		// Another request restarted while drain had the lock released.
		// Its producer is as good as the one about to be started here, so
		// let the caller re-evaluate against it rather than orphaning it.
		return nil
	}
	s.prune()

	ctx, cancel := context.WithCancel(s.ctx)
	cmd := command(ctx, s.opt, n)
	stderr := &tailBuffer{}
	if cmd.Stderr == nil {
		cmd.Stderr = stderr
	}
	// One line per ffmpeg start, which is every session start and every
	// seek: without it the log could not say where a fallback was, or
	// whether it ran at all (the 2026-10-11 investigation had neither).
	slog.Info("transcode fallback producer start", "file_id", s.opt.FileID, "segment", n,
		"of", s.segs, "video", s.opt.Plan.Video, "audio", s.opt.Plan.Audio)
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("hls: starting producer for %s: %w", filepath.Base(s.opt.Src), err)
	}
	p := &producer{cancel: cancel, proc: cmd.Process, start: n, next: n, done: make(chan struct{}), stderr: stderr}
	s.prod = p
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		p.err = err
		close(p.done)
		s.broadcast()
		s.mu.Unlock()
	}()
	go s.watch(p)
	return nil
}

// retire kills a producer and queues it for reaping. Killing a suspended
// process needs no SIGCONT first — SIGKILL terminates it where it stands
// (verified on darwin, and POSIX-guaranteed) — so there is no thaw-then-
// kill dance here.
func (s *Session) retire(p *producer) {
	if p == nil {
		return
	}
	if s.prod == p {
		s.prod = nil
	}
	p.cancel()
	s.leaving = append(s.leaving, p)
}

// drain waits for every retired producer to be reaped, releasing the lock
// while it does. Nothing may reuse a segment filename until this returns,
// or two ffmpegs would be writing the same temp file.
func (s *Session) drain() {
	for len(s.leaving) > 0 {
		p := s.leaving[0]
		s.leaving = s.leaving[1:]
		s.mu.Unlock()
		<-p.done
		s.mu.Lock()
	}
}

// watch follows one producer, advancing its progress, holding the window
// around the playhead and waking anyone waiting.
func (s *Session) watch(p *producer) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			s.mu.Lock()
			if s.prod == p {
				s.advance(p)
				s.prune()
				s.broadcast()
			}
			s.mu.Unlock()
			return
		case <-t.C:
			s.mu.Lock()
			if s.prod != p {
				s.mu.Unlock()
				return
			}
			before := p.next
			s.advance(p)
			s.prune()
			s.applyWindow()
			if p.next != before {
				s.broadcast()
			}
			s.mu.Unlock()
		}
	}
}

// advance moves a producer's cursor over every segment it has finished.
// next only ever increases, so pruning files behind the playhead can never
// make it go backwards.
func (s *Session) advance(p *producer) {
	for p.next < s.segs {
		if _, err := os.Stat(s.path(p.next)); err != nil {
			return
		}
		p.next++
	}
}

// applyWindow suspends the producer once it is segmentsAhead in front of
// the playhead, and continues it when the viewer catches up.
//
// This is the bound on *work*, and it is a separate concern from the bound
// on disk (prune, below). Left running, ffmpeg encodes an entire film as
// fast as the machine allows: prune would keep deleting the output, so the
// directory would stay small while every core on the box burned re-encoding
// two hours of video for a viewer who watched four minutes. On a server
// whose stated position is low hardware requirements that is the more
// expensive of the two failures, not the lesser one.
//
// Where a platform cannot suspend a process the producer is stopped
// instead, and the next request past the window restarts it — the same
// restart a seek takes, so the disk bound is unchanged and only the
// smoothness differs. See suspend_windows.go.
func (s *Session) applyWindow() {
	p := s.prod
	if p == nil || p.ended() {
		return
	}
	switch running := p.next <= s.head+segmentsAhead; {
	case running && p.paused:
		if err := resume(p.proc); err != nil {
			s.retire(p)
			return
		}
		p.paused = false
	case !running && !p.paused:
		if err := suspend(p.proc); err != nil {
			s.retire(p)
			return
		}
		p.paused = true
	}
}

// prune deletes every segment file outside the window around the playhead,
// along with any temp file orphaned by a producer that was killed
// mid-segment. **This is the bound on disk**: it is what makes an 8 GB
// film cost the same as a 200 MB one, and it holds even if the throttle
// above never engages.
//
// It reads the directory rather than tracking a low-water mark, because a
// seek moves the playhead in both directions: a counter that only advances
// would strand a whole window of files behind a backward seek, and the
// session would grow one window per seek for as long as it ran. The
// directory holds a handful of entries by construction, so re-reading it
// on every tick costs nothing worth optimizing.
func (s *Session) prune() {
	ents, err := os.ReadDir(s.opt.Dir)
	if err != nil {
		return
	}
	// One past segmentsAhead, because the producer is allowed to finish
	// the segment it is in before the throttle stops it.
	lo, hi := s.head-segmentsBehind, s.head+segmentsAhead+1
	for _, e := range ents {
		n, ok := segmentIndex(e.Name())
		if !ok || (n >= lo && n <= hi) {
			continue
		}
		os.Remove(filepath.Join(s.opt.Dir, e.Name()))
	}
}

// await releases the lock and waits for the session to change, for the
// caller's request to be abandoned, or for the budget to run out.
func (s *Session) await(ctx context.Context, deadline time.Time) error {
	ch := s.changed
	s.mu.Unlock()
	defer s.mu.Lock()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("hls: gave up after %s waiting for a segment of %s",
			segmentBudget, filepath.Base(s.opt.Src))
	}
}

// broadcast wakes every waiter. Called with the lock held.
func (s *Session) broadcast() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Close stops the producer and removes everything the session wrote. Safe
// to call more than once.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.retire(s.prod)
	s.drain()
	s.broadcast()
	s.mu.Unlock()

	s.cancel()
	return os.RemoveAll(s.opt.Dir)
}

func (s *Session) path(n int) string {
	return filepath.Join(s.opt.Dir, strconv.Itoa(n)+".ts")
}

// segmentIndex reads the segment number out of a filename, matching both a
// finished segment ("12.ts") and one still being written ("12.ts.tmp").
// Anything else — notably ffmpeg's own unused playlist — is not a segment.
func segmentIndex(name string) (int, bool) {
	base := strings.TrimSuffix(strings.TrimSuffix(name, ".tmp"), ".ts")
	n, err := strconv.Atoi(base)
	if err != nil {
		return 0, false
	}
	return n, true
}

// tailBufferSize bounds what a producer's stderr keeps: enough for
// ffmpeg's last few error lines, and nothing a long run can grow.
const tailBufferSize = 1024

// tailBuffer is an io.Writer that keeps only the last tailBufferSize
// bytes written to it. Safe for the one writer exec gives it and readers
// after the process has exited.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - tailBufferSize; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// String is the kept text on one line, or "" when nothing was written.
func (t *tailBuffer) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(strings.Fields(string(t.buf)), " ")
}
