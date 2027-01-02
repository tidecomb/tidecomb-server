// Package waveform computes a downsampled amplitude envelope of a media
// file's audio track, for drawing a waveform without decoding audio in
// the browser.
//
// It exists for the subtitle editor and the video cutter (the
// enhance-subtitles tracker item, stage 3, and its finding 12): both want
// a static amplitude picture behind their scrub bar, and the app has no
// audio-analysis code anywhere to build one from (that item's finding 8)
// — canvas is the only place left to draw it, and canvas wants an array
// of numbers, not raw PCM.
//
// The one real cost is decoding: reading audio requires reading the whole
// file, since audio is interleaved with video, and that item's finding 7
// measured a full decode at 14s for a 3-hour local file and extrapolated
// to ~160s over the maintainer's SMB shares. internal/server/waveform.go
// is what turns that into an interactive endpoint (render on demand,
// cache it, answer 202 while working) — this package only does the
// decode-and-bucket arithmetic.
package waveform

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/nice"
)

// maxToolMessage mirrors internal/keyframes and internal/mediainfo's own
// bound: these strings can end up in a logged error, and a tool having a
// bad day can produce a great deal of stderr.
const maxToolMessage = 300

// Available reports whether ffmpeg can be found on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// sampleRate is the rate audio is resampled to before bucketing. Low on
// purpose: a waveform picture only needs enough resolution to look right
// at a few hundred pixels wide, and a lower rate means less to decode and
// pipe per second of source audio.
const sampleRate = 8000

// Peaks decodes path's first decodable audio stream and returns up to buckets
// max-abs amplitude samples (0-255), evenly spaced across its duration.
//
// ffmpeg does the decode — "-map 0:a:N -vn -ac 1 -ar 8000 -f s16le
// pipe:1" — piped straight to this process rather than through a temp
// file: nothing here ever writes decoded audio to disk. The result is
// bucketed while it streams past, in constant memory regardless of how
// long the file is (see bucketer) — the whole file still has to be read
// (finding 7), but it is never held in memory at once, matching the
// project's rule against materializing a whole file's bytes.
//
// Runs under nice.CommandContext, the same courtesy keyframes.Index
// gets: this is less urgent than a request a user is actively waiting on.
//
// A file with no audio stream is a caller error to guard against before
// calling this, not something Peaks itself classifies: ffmpeg simply
// fails with "Stream map '0:a:0' matches no streams", surfaced as a plain
// error here. internal/server/waveform.go checks the file's own recorded
// audio codec first and answers 404 without ever invoking ffmpeg.
func Peaks(ctx context.Context, path string, buckets int) ([]uint8, error) {
	if buckets < 1 {
		return nil, fmt.Errorf("waveform: buckets must be at least 1, got %d", buckets)
	}

	cmd := nice.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error",
		"-i", path, "-map", fmt.Sprintf("0:a:%d", mediainfo.AudioStream(ctx, path, 0)), "-vn", "-ac", "1", "-ar", strconv.Itoa(sampleRate),
		"-f", "s16le", "pipe:1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("waveform: ffmpeg stdout pipe: %w", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("waveform: starting ffmpeg: %w", err)
	}

	b := newBucketer(buckets)
	if err := feed(stdout, b); err != nil {
		cmd.Wait()
		return nil, fmt.Errorf("waveform: reading ffmpeg output for %s: %w", path, err)
	}

	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("waveform: ffmpeg %s: %s", path, toolMessage(stderr.String(), err))
	}
	return b.finish(), nil
}

// feed reads r as a stream of little-endian signed 16-bit samples and
// hands each one's magnitude to b. Split from Peaks so it is
// unit-testable against a plain io.Reader, with no ffmpeg involved.
func feed(r io.Reader, b *bucketer) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var pair [2]byte
	for {
		if _, err := io.ReadFull(br, pair[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil // a trailing odd byte is discarded, not an error
			}
			return err
		}
		s := int16(binary.LittleEndian.Uint16(pair[:]))
		b.add(magnitude(s))
	}
}

// magnitude scales a signed 16-bit sample to an unsigned 0-255 envelope
// value. 32768 (the magnitude of the most negative sample) divides evenly
// by 128 into 256, one past the top of the range, so the result is
// clamped rather than allowed to wrap.
func magnitude(s int16) uint8 {
	var m int32
	if s < 0 {
		m = -int32(s)
	} else {
		m = int32(s)
	}
	v := m >> 7
	if v > 255 {
		v = 255
	}
	return uint8(v)
}

// bucketer computes a running max-abs envelope in exactly O(buckets)
// memory, independent of how many samples it is fed — the property that
// lets Peaks avoid buffering a whole decoded file (a 3-hour file at this
// package's sample rate would otherwise be well over 100MB of transient
// PCM).
//
// It works like a set of shelves that starts fine-grained and coarsens as
// it fills: buckets accumulate one sample at a time until the shelf is
// full, at which point every adjacent pair is merged (max of the two) to
// free half the shelf, and the per-bucket sample width doubles. This is
// the same "reservoir doubling" idea used to keep a fixed-size rolling
// downsample of an unbounded stream, applied here to a mono PCM stream's
// magnitude rather than to arbitrary time-series points.
type bucketer struct {
	want  int // the caller's requested bucket count
	cap   int // working shelf size — want rounded up to even, so a merge never drops an odd leftover
	peaks []uint8
	width int // samples per bucket at the current resolution
	count int // samples accumulated into the in-progress bucket
	cur   uint8
	// filled is how many complete buckets occupy peaks[:filled] right now.
	filled int
}

func newBucketer(want int) *bucketer {
	cap := want
	if cap > 1 && cap%2 == 1 {
		cap++ // keep the shelf even so a merge pairs up cleanly, never drops a leftover
	}
	return &bucketer{want: want, cap: cap, peaks: make([]uint8, cap), width: 1}
}

// add folds one sample's magnitude into the bucket currently being
// filled, closing it out (and merging the shelf, if that fills it) once
// width samples have landed in it.
func (b *bucketer) add(mag uint8) {
	if mag > b.cur {
		b.cur = mag
	}
	b.count++
	if b.count < b.width {
		return
	}
	b.peaks[b.filled] = b.cur
	b.filled++
	b.cur, b.count = 0, 0
	if b.filled == b.cap {
		b.merge()
	}
}

// merge halves the shelf by max-combining adjacent pairs, doubling width
// for everything filled from here on. b.cap is always even (see
// newBucketer), so every entry pairs off with none left over.
func (b *bucketer) merge() {
	half := b.cap / 2
	for i := 0; i < half; i++ {
		a, c := b.peaks[2*i], b.peaks[2*i+1]
		if c > a {
			a = c
		}
		b.peaks[i] = a
	}
	b.filled = half
	b.width *= 2
}

// finish flushes a partially-filled trailing bucket (the stream rarely
// ends on an exact bucket boundary) and trims to the caller's requested
// count — newBucketer may have rounded cap up by one to keep merges even,
// and that spare slot should never be handed back.
func (b *bucketer) finish() []uint8 {
	if b.count > 0 && b.filled < b.cap {
		b.peaks[b.filled] = b.cur
		b.filled++
	}
	out := b.peaks[:b.filled]
	if len(out) > b.want {
		out = out[:b.want]
	}
	return out
}

// toolMessage renders a failed exec as a one-line explanation: the tool's
// own stderr when it said something, else the exec error. Same shape as
// mediainfo.toolMessage and keyframes.toolMessage.
func toolMessage(stderr string, err error) string {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return err.Error()
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > maxToolMessage {
		msg = msg[:maxToolMessage] + "…"
	}
	return msg
}
