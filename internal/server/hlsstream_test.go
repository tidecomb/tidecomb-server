package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/hls"
)

// fixtureVideo describes one test file. The codecs ffmpeg actually
// encodes and the codecs the *index* records are separate fields on
// purpose: the fallback plans from the index (that is all a request has to
// go on), so a test can exercise the HEVC plan without paying to encode
// HEVC, and can give the index a duration the file on disk does not have.
type fixtureVideo struct {
	rel            string
	vcodec, acodec string // what ffmpeg encodes
	indexVideo     string // what the index says, which is what PlanFor sees
	indexAudio     string
	seconds        int     // real length of the synthesized file
	indexDuration  float64 // what the index says; 0 means seconds
	pixFmt         string  // what ffmpeg encodes; "" means yuv420p
}

// synthVideoFile writes a real synthetic video into the test library and
// indexes it, returning its file id.
func synthVideoFile(t *testing.T, srv *Server, f fixtureVideo) string {
	t.Helper()
	ctx := context.Background()
	lib, err := srv.store.GetLibrary(ctx, "clips")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(lib.Path, filepath.FromSlash(f.rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	d := strconv.Itoa(f.seconds)
	// testsrc is RGB, so without this libx264 would pick 4:4:4, which the
	// fallback (rightly) no longer copies.
	pix := f.pixFmt
	if pix == "" {
		pix = "yuv420p"
	}
	out, err := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+d,
		"-c:v", f.vcodec, "-pix_fmt", pix, "-preset", "ultrafast", "-g", "50",
		"-c:a", f.acodec, "-shortest", abs).CombinedOutput()
	if err != nil {
		t.Skipf("cannot synthesize %s/%s with this ffmpeg: %v: %s", f.vcodec, f.acodec, err, out)
	}
	info, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	dur := f.indexDuration
	if dur == 0 {
		dur = float64(f.seconds)
	}
	rec := db.File{ID: db.NewID(), Library: "clips", Path: f.rel, Type: "video",
		Size: info.Size(), Mtime: 1, LastSeen: 1, Title: "Fallback",
		Video: &db.VideoMeta{
			Duration: dur, VideoCodec: f.indexVideo, AudioCodec: f.indexAudio,
		}}
	if err := srv.store.PutFile(ctx, rec); err != nil {
		t.Fatal(err)
	}
	return rec.ID
}

// TestHLSPlaylistCostsNothing is the claim the design rests on at the
// playlist level: a client may ask for the timeline of an hours-long film
// without the server starting an encoder or reading the file.
func TestHLSPlaylistCostsNothing(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	// The index says two hours even though the file on disk is four
	// seconds. The playlist is derived from the index alone, and this is
	// what proves it: nothing here could read a 2h timeline off the file.
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "fallback/long.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "hevc", indexAudio: "ac3", seconds: 4, indexDuration: 7200,
	})

	w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/index.m3u8", "")
	if w.Code != http.StatusOK {
		t.Fatalf("playlist: %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Errorf("Content-Type = %q", ct)
	}
	body := w.Body.String()
	if n := strings.Count(body, ".ts\n"); n != 1800 {
		t.Errorf("a 2h file should list 1800 segments, got %d", n)
	}
	if !strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:VOD") || !strings.Contains(body, "#EXT-X-ENDLIST") {
		t.Errorf("playlist is not a closed VOD playlist:\n%s", body[:min(len(body), 200)])
	}
	// Segment URIs are relative, so they resolve under this file's own
	// hls/ path without the playlist knowing the route.
	if !strings.Contains(body, "\n0.ts\n") {
		t.Error("segment URIs should be relative")
	}
	// Nothing was started: no session directory, no ffmpeg.
	if ents, err := os.ReadDir(fallbackDir(srv.thumbDir)); err == nil && len(ents) > 0 {
		t.Errorf("fetching a playlist created %d session directories", len(ents))
	}
}

// TestHLSServesSegmentsForTheFailingClasses walks the two classes stage 1
// found in the real library that most need this: a container-only failure
// that must cost no encoding, and a full re-encode.
func TestHLSServesSegmentsForTheFailingClasses(t *testing.T) {
	requireFFmpeg(t)
	cases := []struct {
		name                   string
		vcodec, acodec         string
		indexVideo, indexAudio string
		wantVideo, wantAudio   hls.Action
		file                   string
	}{
		{"container-only mkv h264/aac", "libx264", "aac", "h264", "aac",
			hls.Copy, hls.Copy, "fallback/copy.mkv"},
		{"video class hevc/ac3", "libx265", "ac3", "hevc", "ac3",
			hls.Encode, hls.Encode, "fallback/encode.mp4"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, h, _, _ := newTestServer(t)
			id := synthVideoFile(t, srv, fixtureVideo{
				rel: c.file, vcodec: c.vcodec, acodec: c.acodec,
				indexVideo: c.indexVideo, indexAudio: c.indexAudio, seconds: 40,
			})
			defer srv.fallbacks.Close()

			if got := hls.PlanFor(c.indexVideo, c.indexAudio); got.Video != c.wantVideo || got.Audio != c.wantAudio {
				t.Fatalf("precondition: plan %+v", got)
			}

			for _, n := range []int{0, 1} {
				w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/"+strconv.Itoa(n)+".ts", "")
				if w.Code != http.StatusOK {
					t.Fatalf("segment %d: %d %s", n, w.Code, w.Body)
				}
				if ct := w.Header().Get("Content-Type"); ct != "video/mp2t" {
					t.Errorf("segment %d Content-Type = %q, want video/mp2t", n, ct)
				}
				if w.Body.Len() == 0 {
					t.Fatalf("segment %d is empty", n)
				}
				// A real MPEG-TS packet starts with the 0x47 sync byte.
				if b := w.Body.Bytes(); b[0] != 0x47 {
					t.Errorf("segment %d does not start with the MPEG-TS sync byte: %#x", n, b[0])
				}
			}

			// A seek straight to the end of the file works without
			// producing anything in between.
			w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/9.ts", "")
			if w.Code != http.StatusOK {
				t.Fatalf("seeking to the last segment: %d %s", w.Code, w.Body)
			}
			if w.Body.Len() == 0 {
				t.Fatal("the last segment is empty")
			}

			// One session, and its footprint is a window rather than the file.
			ents, err := os.ReadDir(fallbackDir(srv.thumbDir))
			if err != nil {
				t.Fatal(err)
			}
			if len(ents) != 1 {
				t.Fatalf("want exactly one session directory, got %d", len(ents))
			}
			var onDisk int64
			sessDir := filepath.Join(fallbackDir(srv.thumbDir), ents[0].Name())
			segs, err := os.ReadDir(sessDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range segs {
				if info, err := e.Info(); err == nil {
					onDisk += info.Size()
				}
			}
			if onDisk == 0 {
				t.Error("no segments on disk at all")
			}
			t.Logf("%s: %d bytes across %d files in the session window", c.name, onDisk, len(segs))
		})
	}
}

// TestHLSSegmentOutOfRange keeps a player asking past the end of a file
// from being answered with a wait and then a 500.
func TestHLSSegmentOutOfRange(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "fallback/short.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "h264", indexAudio: "aac", seconds: 8,
	})
	defer srv.fallbacks.Close()

	// 8 seconds is two segments, so 5 does not exist.
	w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/5.ts", "")
	if w.Code != http.StatusNotFound {
		t.Errorf("segment past the end: %d %s, want 404", w.Code, w.Body)
	}
	w = adminReq(t, h, "GET", "/api/files/"+id+"/hls/notasegment", "")
	if w.Code != http.StatusNotFound {
		t.Errorf("nonsense segment name: %d %s, want 404", w.Code, w.Body)
	}
}

// TestHLSRefusesWhatItCannotSegment checks the two records that have no
// timeline to offer, rather than letting them fail deep inside ffmpeg.
func TestHLSRefusesWhatItCannotSegment(t *testing.T) {
	srv, h, _, videoID := newTestServer(t)
	ctx := context.Background()

	// The fixture video carries no duration, which is what a file whose
	// metadata extraction failed looks like.
	w := adminReq(t, h, "GET", "/api/files/"+videoID+"/hls/index.m3u8", "")
	if w.Code != http.StatusConflict {
		t.Errorf("a file with no known duration: %d %s, want 409", w.Code, w.Body)
	}

	photo := db.File{ID: db.NewID(), Library: "clips", Path: "fallback/pic.jpg", Type: "photo",
		Size: 10, Mtime: 1, LastSeen: 1}
	if err := srv.store.PutFile(ctx, photo); err != nil {
		t.Fatal(err)
	}
	w = adminReq(t, h, "GET", "/api/files/"+photo.ID+"/hls/index.m3u8", "")
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("a photo: %d %s, want 415", w.Code, w.Body)
	}
}

// TestHLSSessionsAreClosedWithTheServer is what keeps a shutdown from
// leaving an ffmpeg process and a directory of segments behind.
func TestHLSSessionsAreClosedWithTheServer(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "fallback/close.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "hevc", indexAudio: "aac", seconds: 40,
	})

	w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/0.ts", "")
	if w.Code != http.StatusOK {
		t.Fatalf("segment 0: %d %s", w.Code, w.Body)
	}
	dir := fallbackDir(srv.thumbDir)
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 1 {
		t.Fatalf("precondition: want one live session, got %v (%v)", ents, err)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("session directory survived server shutdown: %v", err)
	}
}

// TestHLSStreamIsPlayableEndToEnd points a real HLS client at the two
// endpoints together.
//
// Every other test here checks a piece: the playlist parses, a segment is
// MPEG-TS, the window stays small. None of them would catch the timeline
// and the media disagreeing — a playlist that says 40 seconds over
// segments whose timestamps say something else plays as a stall or a jump,
// and only a client that actually stitches the segments together finds it.
// ffmpeg is that client. It is not Firefox (stage 3's verification is),
// but it is the same HLS.
func TestHLSStreamIsPlayableEndToEnd(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	defer srv.fallbacks.Close()
	// The re-encode path, since that is where the timeline is most easily
	// got wrong: every restart has to land back on it.
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "fallback/play.mp4", vcodec: "libx265", acodec: "ac3",
		indexVideo: "hevc", indexAudio: "ac3", seconds: 40,
	})

	ts := httptest.NewServer(h)
	defer ts.Close()
	url := ts.URL + "/api/files/" + id + "/hls/index.m3u8"
	auth := "Authorization: Bearer secret\r\n"

	// The client reads the whole timeline off the playlist.
	out, err := exec.Command("ffprobe", "-v", "error", "-headers", auth,
		"-of", "csv=p=0", "-show_entries", "format=duration", url).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe the playlist: %v: %s", err, out)
	}
	got, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatalf("parsing duration %q: %v", out, err)
	}
	if got < 39 || got > 41 {
		t.Errorf("the served stream is %.2fs long, want ~40s", got)
	}

	// And decodes it, across several segment boundaries. -f null discards
	// the output; what is being asserted is that nothing failed to demux,
	// decode or line up.
	dec, err := exec.Command("ffmpeg", "-v", "error", "-headers", auth,
		"-i", url, "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("decoding the served stream: %v: %s", err, dec)
	}
	if len(strings.TrimSpace(string(dec))) > 0 {
		t.Errorf("decoding the served stream reported problems: %s", dec)
	}

	// The same again, but seeked, so a producer is restarted mid-file and
	// the segments the client gets come out of a run that never saw the
	// start of the video. What this leg establishes is that such a run is
	// still decodable through the endpoints and still hands the client the
	// *tail* rather than the whole film.
	//
	// It does not police where those segments land on the timeline: the
	// output's length is decided by how much media is in it, not by the
	// timestamps it carries, so this assertion still passes with the
	// -output_ts_offset arithmetic deliberately broken (checked). That
	// property is asserted where it can actually fail, by probing a seeked
	// segment's first PTS — internal/hls's TestSeekedRunLandsOnTheTimeline.
	// Start over, so the seek below actually restarts a producer. The
	// sequential pass above ran one ffmpeg from segment 0 to the end of
	// the file, which means every segment the seek wants is already on
	// disk and would be served without any producer being seeked at all —
	// the leg would pass whatever the offset arithmetic did.
	if err := srv.fallbacks.Close(); err != nil {
		t.Fatal(err)
	}

	tail := filepath.Join(t.TempDir(), "tail.ts")
	dec, err = exec.Command("ffmpeg", "-v", "error", "-headers", auth,
		"-ss", "20", "-i", url, "-map", "0:v:0", "-map", "0:a:0",
		"-c", "copy", "-y", tail).CombinedOutput()
	if err != nil {
		t.Fatalf("decoding the seeked stream: %v: %s", err, dec)
	}
	out, err = exec.Command("ffprobe", "-v", "error", "-of", "csv=p=0",
		"-show_entries", "format=duration", tail).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe the seeked output: %v: %s", err, out)
	}
	rest, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatalf("parsing seeked duration %q: %v", out, err)
	}
	// Seeking 20s into a 40s stream must leave the client with the tail,
	// not the whole thing — a session that quietly ignored the seek and
	// served from segment 0 would hand back all forty.
	//
	// The bound is not exactly 20s because ffmpeg's HLS demuxer begins one
	// segment before the seek target when stream-copying. That is the
	// client's conservatism, not this server's arithmetic: an HLS stream
	// generated by ffmpeg itself, with no part of this package involved,
	// answers the identical request with 24.08s (measured). So the window
	// is centred on that rather than on the nominal 20.
	if rest < 20 || rest > 28 {
		t.Errorf("seeking to 20s of a 40s stream left %.2fs, want ~24s "+
			"(20s of tail, plus the segment ffmpeg reads ahead of a seek)", rest)
	}
}

// TestFallbackModeZeroValueIsFull guards the footgun that the ordering of
// the FallbackMode constants exists to avoid.
//
// It is not a tautology restating the iota: a Server built without
// mentioning transcoding must offer the whole fallback, because every other
// zero in Options means "the default". Reversing the constants to the more
// natural off/copy/full reading silently switches the feature off for every
// such caller, which is exactly what happened on the first cut.
func TestFallbackModeZeroValueIsFull(t *testing.T) {
	var zero FallbackMode
	if zero != FallbackFull {
		t.Fatalf("zero FallbackMode = %v, want full", zero)
	}
	if got := (TranscodeOptions{}).Mode; got != FallbackFull {
		t.Errorf("zero TranscodeOptions.Mode = %v, want full", got)
	}
}

// TestFallbackModeNarrowsButNeverWidens is the narrow-only rule, which the
// metrics and mDNS switches already follow: the flag is the maximum a
// deployment can do, and the dashboard can only take capability away. A
// compose file that says "copy" must still fully describe the server after
// somebody clicks around in Settings.
func TestFallbackModeNarrowsButNeverWidens(t *testing.T) {
	srv, _, _, _ := newTestServer(t)
	ctx := context.Background()
	for _, c := range []struct {
		name         string
		flag, stored string
		want         string
	}{
		{"nothing stored follows the flag", "full", "", "full"},
		{"stored narrows the flag", "full", "copy", "copy"},
		{"stored narrows it all the way", "full", "off", "off"},
		{"stored cannot widen a copy-only flag", "copy", "full", "copy"},
		{"stored cannot widen an off flag", "off", "full", "off"},
		{"stored can still narrow a copy flag", "copy", "off", "off"},
		// A row hand-edited to nonsense loses the narrowing rather than
		// disabling playback: the failure direction that costs CPU is
		// safer than the one that silently stops a feature working.
		{"an unparseable row is ignored", "full", "nonsense", "full"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, err := ParseFallbackMode(c.flag)
			if err != nil {
				t.Fatal(err)
			}
			srv.fallbackFlagMode = m
			if err := srv.store.SetTranscodeFallback(ctx, c.stored); err != nil {
				t.Fatal(err)
			}
			if got := srv.fallbackMode(ctx).String(); got != c.want {
				t.Errorf("flag=%s stored=%q -> %s, want %s", c.flag, c.stored, got, c.want)
			}
		})
	}
}

// TestCopyModeRefusesOnlyTheEncodeClass is what makes "copy" the useful
// middle position rather than a slower "off": a low-powered machine keeps
// the container-only and audio-only classes, which cost it a remux, and
// declines only the one that would cost it a core per viewer.
func TestCopyModeRefusesOnlyTheEncodeClass(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	srv.fallbackFlagMode = FallbackCopy

	// Same real file both times; only what the index claims differs, which
	// is all PlanFor has to go on.
	copyable := synthVideoFile(t, srv, fixtureVideo{
		rel: "modes/container.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "h264", indexAudio: "aac", seconds: 4,
	})
	needsEncode := synthVideoFile(t, srv, fixtureVideo{
		rel: "modes/hevc.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "hevc", indexAudio: "aac", seconds: 4,
	})

	if w := adminReq(t, h, "GET", "/api/files/"+copyable+"/hls/index.m3u8", ""); w.Code != http.StatusOK {
		t.Errorf("copy-class playlist: %d %s, want 200", w.Code, w.Body)
	}
	w := adminReq(t, h, "GET", "/api/files/"+needsEncode+"/hls/index.m3u8", "")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("encode-class playlist: %d %s, want 501", w.Code, w.Body)
	}
	// 501 and not 503: waiting will not change a configuration, and the
	// message has to say the useful thing — that other files still work.
	if !strings.Contains(w.Body.String(), "only transcodes files that need no video re-encoding") {
		t.Errorf("unhelpful refusal: %s", w.Body)
	}
}

// A 10-bit H.264 file is copy-class by codec but encode-class by picture, so
// copy-only mode refuses it like any other encode.
func TestCopyModeRefusesHigh10H264(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	srv.fallbackFlagMode = FallbackCopy
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "modes/ten.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "h264", indexAudio: "aac", seconds: 4, pixFmt: "yuv420p10le",
	})
	w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/index.m3u8", "")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("10-bit playlist in copy mode: %d %s, want 501", w.Code, w.Body)
	}
	srv.fallbackFlagMode = FallbackFull
	if w := adminReq(t, h, "GET", "/api/files/"+id+"/hls/index.m3u8", ""); w.Code != http.StatusOK {
		t.Errorf("10-bit playlist in full mode: %d %s, want 200", w.Code, w.Body)
	}
}

// TestOffModeRefusesEverything covers the position a Raspberry Pi operator
// actually wants, and confirms the refusal lands on the playlist — the
// first thing a client asks for — rather than after the player has already
// committed to a source.
func TestOffModeRefusesEverything(t *testing.T) {
	requireFFmpeg(t)
	srv, h, _, _ := newTestServer(t)
	srv.fallbackFlagMode = FallbackOff
	id := synthVideoFile(t, srv, fixtureVideo{
		rel: "modes/off.mp4", vcodec: "libx264", acodec: "aac",
		indexVideo: "h264", indexAudio: "aac", seconds: 4,
	})
	for _, path := range []string{"/hls/index.m3u8", "/hls/0.ts"} {
		w := adminReq(t, h, "GET", "/api/files/"+id+path, "")
		if w.Code != http.StatusNotImplemented {
			t.Errorf("%s: %d %s, want 501", path, w.Code, w.Body)
		}
	}
}

// TestCopySessionsSurviveAFullEncodeRoster is the plan-aware cap, and the
// reason the registry prices sessions instead of counting them.
//
// With every encode slot taken, someone opening a file that needs no video
// encoding must still be admitted: their session costs a demux and a remux,
// about what direct play already costs. Being refused it is a worse answer
// than the machine can justify — and on the Apple clients it is not even a
// wait, because AVFoundation ignores Retry-After and hard-fails.
func TestCopySessionsSurviveAFullEncodeRoster(t *testing.T) {
	f := newFallbacks(t.TempDir(), 2)
	encoding := hls.Plan{Video: hls.Encode, Audio: hls.Copy}
	copying := hls.Plan{Video: hls.Copy, Audio: hls.Copy}

	// Fill every encode slot without starting ffmpeg: admission is what is
	// under test, not production.
	f.m["a"] = &live{encodes: true}
	f.m["b"] = &live{encodes: true}

	if f.room(encoding.EncodesVideo()) {
		t.Error("an encode was admitted past the cap")
	}
	if !f.room(copying.EncodesVideo()) {
		t.Fatal("a stream-copy session was refused because the encoders are busy")
	}

	// Copies are bounded too — generously, but bounded. Unbounded ffmpeg
	// processes is not a bound.
	for i := 0; i < f.limit()*copySessionMultiple; i++ {
		f.m["c"+strconv.Itoa(i)] = &live{encodes: false}
	}
	if f.room(false) {
		t.Error("stream-copy sessions are unbounded")
	}
}

// TestDownloadTranscodeSharesTheEncodeBudget is stage 3's own admission
// claim: a download transcode (media.go's acquireEncode/releaseEncode, with
// no *live session of its own) draws from the exact same --transcode-
// sessions budget a live viewer's video re-encode does, rather than a
// second, independent one that would let a deployment saying "one at a
// time" actually run two.
func TestDownloadTranscodeSharesTheEncodeBudget(t *testing.T) {
	f := newFallbacks(t.TempDir(), 1)

	// A live viewer takes the one encode slot this deployment permits.
	f.m["viewer"] = &live{encodes: true}
	if f.acquireEncode() {
		t.Fatal("a download transcode was admitted while a live viewer held the only encode slot")
	}

	delete(f.m, "viewer")
	if !f.acquireEncode() {
		t.Fatal("a download transcode was refused a slot nothing else was using")
	}
	// The reservation itself now counts against a live viewer trying the
	// same file class.
	if f.room(true) {
		t.Error("a live viewer was admitted while a download transcode held the only encode slot")
	}
	f.releaseEncode()
	if !f.room(true) {
		t.Error("releaseEncode did not give back its slot")
	}
}
