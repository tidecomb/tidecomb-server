package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/audiocut"
	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/keyframes"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/smartcut"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
	"github.com/tidecomb/tidecomb-server/internal/videocut"
)

// cutPatch is the JSON body of POST /api/files/{id}/cut: the range to
// keep, and which of the item's two save verbs to use.
type cutPatch struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	// SaveAsNew selects "Save as new" (a second file and record, original
	// untouched) over the default "Save cut" (in place, original retired
	// to trash).
	SaveAsNew bool `json:"save_as_new"`
	// Smart requests a frame-exact cut (video cutter item stage 7,
	// internal/smartcut) instead of the plain lossless one: Start and End
	// need not land on a keyframe. ProfileID (required when Smart is true)
	// names the encoding profile whose CRF/AudioBitrate any re-encoded
	// head/tail segment uses — never its Codec, which internal/smartcut
	// always resolves from the source file's own codec instead (see that
	// package's doc comment for why). Quality/AudioBitrate, when set,
	// override the stored profile's own defaults for this run only,
	// mirroring encodeApplyRequest's identical per-run-override convention.
	//
	// ⚠️ Quality is a wire-format holdover, not a live type: this endpoint's
	// request/response shape is unchanged by the encode UI overhaul tracker
	// item (2026-09-22), which retired encodeprofile.Quality everywhere
	// else. It is still the literal string "high"/"medium"/"low" both
	// clients hardcode today, resolved via this package's own private
	// smartCutCRF rather than the now-deleted encodeprofile.ParseQuality —
	// see resolveSmartCutProfile.
	Smart        bool   `json:"smart"`
	ProfileID    string `json:"profile_id"`
	Quality      string `json:"quality"`
	AudioBitrate string `json:"audio_bitrate"`
}

// smartCutLegacyCRF is Smart Cut's own small, private mapping from the
// literal wire "quality" value a cut request may still send ("high" today —
// both clients hardcode SMART_CUT_QUALITY/smartCutQuality, see cutPatch's
// own doc comment) to a CRF number — deliberately independent of
// encodeprofile.Quality, which the encode UI overhaul tracker item
// (2026-09-22) deleted entirely from the Profile CRUD/apply path. Smart
// Cut's own wire contract does not change at all: the request still
// accepts "quality"/"audio_bitrate" strings, this package just no longer
// asks encodeprofile to resolve them. The numbers are frozen copies of the
// old Quality.CRF table at the moment it was deleted — not reused from
// anywhere, on purpose, so the Profile CRUD's own representation (now raw
// CRF ints) can change again in the future without ever touching Smart
// Cut. x265's CRF is not x264's, so this still maps by codec exactly as
// that table did.
var smartCutLegacyCRF = map[encodeprofile.Codec]map[string]int{
	encodeprofile.CodecH264: {"high": 18, "medium": 23, "low": 28, "": 23},
	encodeprofile.CodecH265: {"high": 22, "medium": 28, "low": 32, "": 28},
}

// smartCutCRF resolves a smart cut request's literal "quality" wire value
// to a CRF, for codec. An empty codec resolves like encodeprofile.Codec's
// own OrDefault (h265).
func smartCutCRF(quality string, codec encodeprofile.Codec) (int, error) {
	table, ok := smartCutLegacyCRF[codec.OrDefault()]
	if !ok {
		table = smartCutLegacyCRF[encodeprofile.DefaultCodec]
	}
	crf, ok := table[quality]
	if !ok {
		return 0, fmt.Errorf("unknown quality %q (want one of high, medium, low, or empty for the default)", quality)
	}
	return crf, nil
}

// resolveSmartCutProfile loads and validates the encoding profile a smart
// cut request named, applying this request's own quality/audio-bitrate
// overrides to a local copy — never to the stored row, exactly like
// resolveEncodeApply's identical pattern for the bulk apply-profile
// action. Codec is carried straight through from the stored profile: it is
// not an override any caller of this endpoint can make, and internal/
// smartcut ignores it anyway in favor of the source's own codec.
//
// The "quality" override, when given, is resolved via this package's own
// smartCutCRF rather than encodeprofile.ParseQuality (deleted) — when
// absent, this falls back to the stored profile's own CRF directly (no
// enum to parse at all), which is what makes this decoupling safe: Smart
// Cut never needs encodeprofile.Quality to exist.
func (s *Server) resolveSmartCutProfile(r *http.Request, patch cutPatch) (encodeprofile.Profile, int, string) {
	if patch.ProfileID == "" {
		return encodeprofile.Profile{}, http.StatusBadRequest, "profile_id is required for a smart cut"
	}
	stored, err := s.store.GetEncodingProfile(r.Context(), patch.ProfileID)
	if err != nil {
		return encodeprofile.Profile{}, http.StatusNotFound, "encoding profile not found"
	}
	crf := stored.CRF
	if patch.Quality != "" {
		crf, err = smartCutCRF(patch.Quality, encodeprofile.Codec(stored.Codec))
		if err != nil {
			return encodeprofile.Profile{}, http.StatusBadRequest, err.Error()
		}
	}
	audioBitrate := stored.AudioBitrate
	if patch.AudioBitrate != "" {
		audioBitrate = patch.AudioBitrate
	}
	ab, err := encodeprofile.ParseAudioBitrate(audioBitrate)
	if err != nil {
		return encodeprofile.Profile{}, http.StatusBadRequest, err.Error()
	}
	return encodeprofile.Profile{
		ID: stored.ID, Name: stored.Name, Codec: encodeprofile.Codec(stored.Codec),
		CRF: crf, AudioBitrate: ab,
	}, 0, ""
}

// keyframeCheckWindow bounds the inline probe handleCut uses to confirm a
// requested start actually lands on a keyframe. Reuses
// internal/keyframes' bounded-Window form rather than the whole-file
// index GET /keyframes serves — exactly the case Window's own doc
// comment anticipates ("reaching for it later should not need a second
// endpoint or a second package").
//
// ⚠️ **A short window here is wrong, not just imprecise — found against a
// real iPhone HEVC .mov (1080p, ~29.97fps) that reproduced a 100% false
// rejection**: `-c copy`-cut from a start the client had *just* read off
// this same file's own keyframe index (and confirmed "on keyframe"
// against it) came back 422 "not a keyframe", for every single keyframe
// in the file, not an edge case at the start. `keyframes.Window.interval`'s
// own doc comment already records that `-read_intervals` seeks to the
// keyframe *at or before* the requested start — what it does not say, and
// what this file's negative initial DTS (a composition-time offset from
// B-frame reordering, ordinary on real device footage) triggers, is that
// the seek can land a full GOP *before* the target even when the target
// itself is an exact keyframe — confirmed directly: requesting a ~0.05s
// window at a real keyframe returned only the *previous* keyframe,
// roughly one GOP (measured ~0.93s on that file) earlier, with nothing
// from the actual target anywhere in the read. A "near-zero duration
// reliably returns the bracketing keyframe" was the previous assumption
// here and is the thing that turned out false. The fix is not a better
// `From` — the seek is already `-c copy`'s own semantics and can't be
// second-guessed — it's giving `Dur` enough runway to reach past the
// target regardless of where the seek actually lands: 12s comfortably
// clears the video cutter item's own finding 1 (gaps up to a measured
// 10.00s within one real file) with margin, and — packet headers only,
// never frame decode (finding 2) — costs low tens of milliseconds even at
// this size, nothing like the whole-file case's SMB-bound cost (finding
// 3) that the original 0.05s was sized to stay clear of.
const keyframeCheckWindow = 12.0

// handleCut starts a lossless (-c copy) or smart (frame-exact, re-encoded
// edges) trim of a video file, detached, and replies 202 with the job
// (job-queue item stage 7, finding 6) — either "Save cut" (in place,
// original retired to trash) or "Save as new" (a second file and record,
// original untouched), see cutPatch.SaveAsNew.
//
// Everything that can be checked before minutes of ffmpeg are spent is
// still checked synchronously here, the same posture handleTranscribe
// takes: library write access, video-only, ffmpeg present, decode,
// validate, writable mount, the scan/convert mutual exclusion (video
// cutter item finding 15 — a cut creates or replaces bytes in the library,
// the same hazard a concurrent scan or conversion pass has), and the
// keyframe-alignment check (finding 1 — a -c copy cut can only begin
// cleanly on a keyframe the file already has; a smart cut's entire point
// is that it need not, so this is skipped for one). Only the remux itself
// — and, for a smart cut, the wait for a --transcode-sessions slot — moves
// into the detached goroutine, under the server-lifetime context (s.ctx)
// rather than r.Context(), so a client that navigates away can no longer
// kill a multi-minute re-encode, exactly the bug scanjob.go's own header
// was written to fix.
func (s *Server) handleCut(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	if !caller(r).canWrite(f.Library) {
		jsonError(w, http.StatusForbidden, "write access required")
		return
	}
	lib, err := s.library(r.Context(), f.Library)
	if err != nil {
		s.internalError(w, err)
		return
	}
	kind := fileKind(f, lib)
	audio := kind == config.MediaTypeAudio
	if kind != config.MediaTypeVideo && !audio {
		jsonError(w, http.StatusBadRequest, "cutting is supported for video and audio files only")
		return
	}
	if !videocut.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return
	}

	var patch cutPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if audio {
		// An audio cut has no keyframes and no re-encode (internal/audiocut,
		// TC-0249): a smart cut is a video notion, refused rather than ignored.
		if patch.Smart || patch.ProfileID != "" {
			jsonError(w, http.StatusBadRequest, "smart cut is for video files; an audio cut is always lossless")
			return
		}
		if !audiocut.Supported(f.Path) {
			jsonError(w, http.StatusBadRequest, "this audio format cannot be cut losslessly yet (supported: .m4a)")
			return
		}
	}

	duration := 0.0
	if f.Duration != nil {
		duration = *f.Duration
	}
	rng := videocut.Range{Start: patch.Start, End: patch.End}
	if err := videocut.ValidateRange(rng, duration); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	abs, err := s.absPath(r.Context(), f)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	if !pathWritable(lib.Path) {
		jsonError(w, http.StatusConflict,
			"library is not writable by the server: mount it read-write and run the container as a user that owns the media files")
		return
	}

	// A cut creates or replaces bytes in the library — the same hazard a
	// concurrent scan or conversion pass has: the walk would index the
	// half-written state before the pass repoints the record, losing the
	// id and every collection membership keyed on it.
	if s.scans.running(f.Library) {
		jsonError(w, http.StatusConflict, "a scan is running in this library — wait for it to finish")
		return
	}
	if s.converts.runningFor(f.Library) {
		jsonError(w, http.StatusConflict, "a conversion is running in this library — wait for it to finish")
		return
	}

	// The keyframe-alignment gate only applies to a plain (lossless) cut —
	// a smart cut's entire point is that Start and End need not land on
	// one. Still synchronous: a bounded probe (keyframeCheckWindow), not
	// the remux itself, so giving the caller an immediate 422 here rather
	// than making them poll for one costs nothing worth detaching for.
	var profile encodeprofile.Profile
	if audio {
		// Nothing to probe: every audio packet is independently decodable.
	} else if patch.Smart {
		if !smartcut.Available() {
			jsonError(w, http.StatusServiceUnavailable, "ffmpeg/ffprobe is not available on the server")
			return
		}
		var code int
		var msg string
		profile, code, msg = s.resolveSmartCutProfile(r, patch)
		if code != 0 {
			jsonError(w, code, msg)
			return
		}
	} else {
		probeStart := time.Now()
		times, err := keyframes.Index(r.Context(), abs, keyframes.NewWindow(rng.Start, keyframeCheckWindow))
		probeElapsed := time.Since(probeStart)
		if err != nil {
			s.internalError(w, fmt.Errorf("checking keyframe alignment for %s: %w", f.Path, err))
			return
		}
		kf, ok := videocut.SnapToKeyframe(rng.Start, times)
		if !ok {
			jsonError(w, http.StatusUnprocessableEntity, fmt.Sprintf(
				"start %.3fs is not a keyframe — fetch GET /api/files/%s/keyframes and choose one of those times exactly, or request a smart cut instead",
				rng.Start, f.ID))
			return
		}
		// Cut at the keyframe's own time, not the client's (videocut.SnapToKeyframe).
		rng.Start = kf
		// Own log line rather than folding into the goroutine's — the probe
		// finishes here, on the request, not there (real-use finding
		// 2026-09-11; see [[real-library-layout-for-verification]]).
		slog.Info("cut keyframe check", "file", f.ID, "path", f.Path, "probe_elapsed", probeElapsed)
	}

	job, ctx, started := s.cuts.begin(s.ctx, f.ID, f.Library, patch.Smart, actorOf(caller(r)))
	if !started {
		jsonError(w, http.StatusConflict, "this file is already being cut")
		return
	}

	go func() {
		runStart := time.Now()
		var slotElapsed time.Duration
		if patch.Smart {
			// Joins the shared --transcode-sessions budget (finding 6) —
			// smart cut used to be the one encode that could oversubscribe
			// the machine. Blocks rather than failing fast, the same
			// tradeoff acquireEncodeSlot's own doc comment explains for
			// runEncodeApply: this job is already detached and polled, so
			// it can afford to wait its turn instead of failing a save the
			// user is watching for because a live viewer happened to be
			// transcoding at that moment.
			slotStart := time.Now()
			if !s.acquireEncodeSlot(ctx) {
				s.cuts.finish(job, scan.CutOutcome{}, fmt.Errorf("stopped before an encode slot was free"))
				return
			}
			slotElapsed = time.Since(slotStart)
			defer s.fallbacks.releaseEncode()
		}

		cutStart := time.Now()
		var out scan.CutOutcome
		var runErr error
		if audio {
			out, runErr = scan.CutAudioFile(ctx, s.store, *lib, f.ID, rng, patch.SaveAsNew, f.Rating)
		} else if patch.Smart {
			// Live output and progress (job-queue item stage 7 follow-up —
			// "report status just like encode/apply-profile"): the log
			// shows the plan and each step, and the re-encoded head and tail
			// report a percent. See smartcut.WriteOptions' own
			// doc comment for exactly which of Write's several ffmpeg
			// passes this covers.
			opts := smartcut.WriteOptions{
				OnOutput:   func(line string) { s.cuts.appendLog(job, line) },
				OnProgress: func(sec, duration float64) { s.cuts.progress(job, sec, duration) },
			}
			var plan smartcut.Plan
			out, plan, runErr = scan.CutFileSmart(ctx, s.store, *lib, f.ID, rng, patch.SaveAsNew, profile, f.Rating, opts)
			slog.Info("smart cut plan", "file", f.ID, "whole_encode", plan.WholeEncode,
				"head_encode", plan.HeadEncode, "tail_encode", plan.TailEncode,
				"middle_start", plan.MiddleStart, "middle_end", plan.MiddleEnd)
		} else {
			out, runErr = scan.CutFile(ctx, s.store, *lib, f.ID, rng, patch.SaveAsNew, f.Rating)
		}
		slog.Info("cut request", "file", f.ID, "path", f.Path, "save_as_new", patch.SaveAsNew, "smart", patch.Smart,
			"slot_elapsed", slotElapsed, "cut_elapsed", time.Since(cutStart), "total_elapsed", time.Since(runStart))
		// A smart cut refusing (nothing to copy, or a join that failed its
		// decode check) wrote nothing and says why in the job's own error;
		// it is not a failed write, and must not feed that event's alert.
		refused := errors.Is(runErr, smartcut.ErrNothingToCopy) || errors.Is(runErr, smartcut.ErrVerificationFailed)
		if runErr != nil && !refused {
			s.report(ctx, telemetry.Signal{
				Event: writeEvent(runErr), Library: f.Library, FileID: f.ID,
				Path: f.Path, Detail: "cutting " + string(kind), Err: runErr,
			})
		}
		s.cuts.finish(job, out, runErr)
	}()

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, *job)
}

// handleCutStatus reports a file's current or most recent cut, for the
// editor's own start-and-poll flow (stage 7; web/src/videocut.tsx). Read
// access is enough — seeing that a job is running is not a write, matching
// handleTranscribeStatus — and a file never cut in this process returns an
// idle job rather than 404, so a poller never has to special-case the
// response it is most likely to get.
func (s *Server) handleCutStatus(w http.ResponseWriter, r *http.Request) {
	f := s.fileByID(w, r)
	if f == nil {
		return
	}
	if !caller(r).canRead(f.Library) {
		jsonError(w, http.StatusForbidden, "access required")
		return
	}
	job, ok := s.cuts.status(f.ID)
	if !ok {
		job = cutJob{File: f.ID, Library: f.Library, State: cutStateIdle}
	}
	writeJSON(w, job)
}
