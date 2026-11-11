// Applying a server-level video encoding profile (internal/encodeprofile,
// video cutter item stage 4) to a real selection of files — stage 5 of
// that item, and the first stage that actually runs a profile against a
// file.
//
// Summary→apply shape, same as handleConvert/handleTranscribeBatch: a
// plan the dashboard can preview, then a detached job
// (encodeapplyjob.go) the client polls, because a re-encode is the
// slowest write this product now offers and must not sit inside a
// request a reverse proxy or a client's own patience can time out.
//
// Rationale of record: TC-0129.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/convert"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/encodeprofile"
	"github.com/tidecomb/tidecomb-server/internal/mediainfo"
	"github.com/tidecomb/tidecomb-server/internal/remux"
	"github.com/tidecomb/tidecomb-server/internal/scan"
	"github.com/tidecomb/tidecomb-server/internal/telemetry"
)

// Plan statuses. The three library-level reasons are aliases of the
// delete statuses that own them (delete.go), the same reuse convert.go's
// convNoAccess/convOffline/convNotWritable already make: applying a
// profile touches bytes on exactly the same terms.
const (
	eapPlanned     = "planned"
	eapNotVideo    = "not_video" // kind, not library type — see config.KindsFor
	eapNoAccess    = delNoAccess
	eapOffline     = delOffline
	eapNotWritable = delNotWritable
)

// encodeApplyItem is the plan (and preview) for one file.
type encodeApplyItem struct {
	ID    string `json:"id"`
	Path  string `json:"path"` // relative to the library
	Size  int64  `json:"size"`
	Codec string `json:"codec,omitempty"` // the file's current video codec, for context
	// To is set only for a file whose container the encode changes — a
	// .mov, or anything outside the MP4 family (scan.EncodeTarget) — to
	// the .mp4 sibling path ApplyProfileFile converts it to as part of applying the profile
	// (see that function's own doc comment for why this happens
	// automatically rather than needing a separate step) — the client's
	// one hook for saying so before anyone clicks Encode, so it is never
	// a silent side effect. A plan-time-only projection: it does not
	// check whether that name is already taken (buildEncodeApplyPlan
	// deliberately probes nothing — see its own doc comment), so a
	// collision there still surfaces as a per-file refusal in the
	// result, not here.
	To     string `json:"to,omitempty"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type encodeApplySummaryResp struct {
	Count   int `json:"count"`   // files in the (capped) selection
	Planned int `json:"planned"` // how many would actually be re-encoded
	// Converting is how many of the planned files will also change
	// container to .mp4 as part of this apply (every item with a To) —
	// see encodeApplyItem.To and ApplyProfileFile's own doc comment.
	// Counted separately so the dashboard can call this out by number
	// rather than only per file in the list below.
	Converting int `json:"converting"`
	// ConvertingMov is the .mov subset of Converting, kept because it is
	// what clients built before non-MP4 containers were accepted read;
	// a current client reads Converting.
	ConvertingMov int                 `json:"converting_mov"`
	Bytes         int64               `json:"bytes"` // current size of the planned files
	Capped        bool                `json:"capped"`
	Profile       encodingProfileInfo `json:"profile"`
	// CRF/AudioBitrate are the *resolved* settings this run would actually
	// use — the profile's own stored defaults, or this request's overrides
	// where given (the maintainer's "adjust up/down based on content"
	// workflow). Codec is never overridable per run (see
	// encodeprofile.Profile's own doc comment), so it always matches
	// Profile.Codec and is not repeated here.
	CRF          int               `json:"crf"`
	AudioBitrate string            `json:"audio_bitrate"`
	Items        []encodeApplyItem `json:"items"`
	// QualityCheckAvailable reports whether this server can run the vidqc
	// check (ffmpeg with the libvmaf filter) — a probe, not a capability,
	// since video.encode_quality_check only says the API exists. When
	// false, QualityCheckUnavailableReason says why, for the popup to show
	// beside its disabled control. Present on every summary, whether or
	// not this request asked for a check.
	QualityCheckAvailable         bool   `json:"quality_check_available"`
	QualityCheckUnavailableReason string `json:"quality_check_unavailable_reason,omitempty"`
}

// encodeApplyRequest is the shared envelope: a selector, which profile to
// apply, and optional per-run overrides for its stored CRF/audio bitrate
// defaults.
type encodeApplyRequest struct {
	Selector     selector `json:"selector"`
	ProfileID    string   `json:"profile_id"`
	CRF          *int     `json:"crf"`
	AudioBitrate string   `json:"audio_bitrate"`
	// SaveAsNew and Filename are single-file only (the video cutter's own
	// convention): the bulk selection-bar call site never sets them, and
	// resolveEncodeApply rejects SaveAsNew unless the selector resolves to
	// exactly one file. Filename is honored only when SaveAsNew is true;
	// left empty, ApplyProfileFile falls back to its own "<name> (encoded)"
	// default naming.
	SaveAsNew bool   `json:"save_as_new"`
	Filename  string `json:"filename"`
	// QualityCheck runs vidqc after the file commits: "default" or
	// "quick"; "" (or absent) is off. Single-file only, like SaveAsNew.
	QualityCheck string `json:"quality_check"`
}

// resolvedEncodeApply is resolveEncodeApply's result.
type resolvedEncodeApply struct {
	files        []db.File
	capped       bool
	dbProfile    db.EncodingProfile
	profile      encodeprofile.Profile
	saveAsNew    bool
	filename     string
	qualityCheck string // "" = off; otherwise a validated level
}

// resolveEncodeApply decodes the body, loads the named profile and
// applies this request's overrides to a local copy (never to the stored
// row — that is what Settings > Server's editor is for), and resolves the
// selection. The profile and its overrides are validated up front so a
// bad one is a bad request rather than a per-file failure repeated across
// the whole batch. save_as_new is likewise rejected here, before any file
// is touched, unless the selection resolves to exactly one file (decision
// 2 of the encode UI overhaul tracker item: save-as-new is single-file
// only, mirroring the cutter).
func (s *Server) resolveEncodeApply(r *http.Request) (res resolvedEncodeApply, code int, msg string) {
	var req encodeApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return res, http.StatusBadRequest, "invalid JSON body"
	}
	if req.ProfileID == "" {
		return res, http.StatusBadRequest, "profile_id is required"
	}
	if req.QualityCheck != "" {
		if _, ok := parseQualityCheckLevel(req.QualityCheck); !ok {
			return res, http.StatusUnprocessableEntity,
				fmt.Sprintf("quality_check must be %q or %q", qcLevelDefault, qcLevelQuick)
		}
	}
	stored, err := s.store.GetEncodingProfile(r.Context(), req.ProfileID)
	if err != nil {
		return res, http.StatusNotFound, "encoding profile not found"
	}
	crf := stored.CRF
	if req.CRF != nil {
		if err := encodeprofile.ValidateCRF(*req.CRF); err != nil {
			return res, http.StatusBadRequest, err.Error()
		}
		crf = *req.CRF
	}
	audioBitrate := stored.AudioBitrate
	if req.AudioBitrate != "" {
		audioBitrate = req.AudioBitrate
	}
	ab, err := encodeprofile.ParseAudioBitrate(audioBitrate)
	if err != nil {
		return res, http.StatusBadRequest, err.Error()
	}
	// Codec is carried straight through from the stored profile, never
	// from this request: it is not one of the per-run overrides (see
	// encodeprofile.Profile's own doc comment for why), so leaving this
	// out would silently apply every h264 profile as h265.
	res.profile = encodeprofile.Profile{
		ID: stored.ID, Name: stored.Name, Codec: encodeprofile.Codec(stored.Codec),
		CRF: crf, AudioBitrate: ab,
	}
	res.dbProfile = *stored
	res.files, res.capped, code, msg = s.filesForSelector(r.Context(), caller(r), req.Selector)
	if code != 0 {
		return res, code, msg
	}
	if req.SaveAsNew && len(res.files) != 1 {
		return resolvedEncodeApply{}, http.StatusUnprocessableEntity,
			"save_as_new requires the selection to resolve to exactly one file"
	}
	// The quality check is single-file for the same reason (vidqc
	// quality-check item's decisions): one report, one "check time", and
	// saved output far below the log's cap.
	if req.QualityCheck != "" && len(res.files) != 1 {
		return resolvedEncodeApply{}, http.StatusUnprocessableEntity,
			"quality_check requires the selection to resolve to exactly one file"
	}
	res.saveAsNew, res.filename, res.qualityCheck = req.SaveAsNew, req.Filename, req.QualityCheck
	return res, 0, ""
}

// handleEncodeApplySummary previews which selected files would be
// re-encoded, without touching the filesystem.
func (s *Server) handleEncodeApplySummary(w http.ResponseWriter, r *http.Request) {
	req, code, msg := s.resolveEncodeApply(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	files, profile := req.files, req.profile
	items, _ := s.buildEncodeApplyPlan(r.Context(), caller(r), files)
	planned, converting, convertingMov, bytes := 0, 0, 0, int64(0)
	for _, it := range items {
		if it.Status == eapPlanned {
			planned++
			bytes += it.Size
			if it.To != "" {
				converting++
				if strings.EqualFold(filepath.Ext(it.Path), ".mov") {
					convertingMov++
				}
			}
		}
	}
	qcReason := s.qc.available()
	writeJSON(w, encodeApplySummaryResp{
		Count: len(files), Planned: planned, Converting: converting, ConvertingMov: convertingMov, Bytes: bytes, Capped: req.capped,
		Profile:      encodingProfileInfoFrom(req.dbProfile),
		AudioBitrate: string(profile.AudioBitrate.OrDefault()), CRF: profile.CRF, Items: items,
		QualityCheckAvailable: qcReason == "", QualityCheckUnavailableReason: qcReason,
	})
}

// handleEncodeApply starts a serial re-encoding pass over every "planned"
// file and returns 202 with the job. Modelled on handleTranscribeBatch:
// the work runs detached (encodeapplyjob.go / runEncodeApply) under the
// server's lifetime context, so a client disconnect cannot stop a pass
// that can run for hours over a real selection.
func (s *Server) handleEncodeApply(w http.ResponseWriter, r *http.Request) {
	req, code, msg := s.resolveEncodeApply(r)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	files, dbProfile, profile := req.files, req.dbProfile, req.profile
	if req.capped {
		jsonError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("selection too large (over %d files) — narrow the filter", maxBatch))
		return
	}
	if !remux.Available() {
		jsonError(w, http.StatusServiceUnavailable, "ffmpeg is not available on the server")
		return
	}
	// Refused here, before the job starts, never partway through it: a
	// pass that encodes and then cannot check would have spent the
	// expensive half on an answer the user asked for and cannot get.
	if req.qualityCheck != "" {
		if reason := s.qc.available(); reason != "" {
			jsonError(w, http.StatusServiceUnavailable, "the quality check is not available: "+reason)
			return
		}
	}

	ctx := r.Context()
	items, libs := s.buildEncodeApplyPlan(ctx, caller(r), files)
	byID := make(map[string]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}

	// The same interlock handleCut and handleTranscribeBatch already
	// apply, and the one this stage's own instructions name explicitly
	// (video cutter item finding 15): a scan or a photo conversion reading
	// or rewriting these files while this pass also rewrites them would
	// race on the same records.
	for libID := range libs {
		if s.scans.running(libID) {
			jsonError(w, http.StatusConflict,
				fmt.Sprintf("library %s is being scanned — wait for it to finish", libID))
			return
		}
		if s.converts.runningFor(libID) {
			jsonError(w, http.StatusConflict,
				fmt.Sprintf("library %s is being converted — wait for it to finish", libID))
			return
		}
	}

	planned := 0
	for _, it := range items {
		if it.Status == eapPlanned {
			planned++
		}
	}
	libIDs := make([]string, 0, len(libs))
	for libID := range libs {
		libIDs = append(libIDs, libID)
	}
	batchCtx, started := s.encodeApply.begin(s.ctx, dbProfile.ID, dbProfile.Name,
		string(profile.Codec.OrDefault()), string(profile.AudioBitrate.OrDefault()),
		profile.CRF, planned, libIDs, actorOf(caller(r)))
	if !started {
		jsonError(w, http.StatusConflict, "an encoding pass is already running")
		return
	}
	if req.qualityCheck != "" {
		s.encodeApply.setQualityCheckLevel(req.qualityCheck)
	}
	go s.runEncodeApply(batchCtx, items, byID, libs, profile, req.saveAsNew, req.filename, req.qualityCheck)

	w.WriteHeader(http.StatusAccepted)
	job, _ := s.encodeApply.status()
	writeJSON(w, job)
}

// handleEncodeApplyStatus reports the current or most recent pass, for the
// dashboard's progress polling. There is one pass server-wide, so it takes
// no id.
//
// A caller who cannot read every library the pass touches gets the idle
// shape, as if nothing had run: the same canSeeJob rule the Jobs API uses,
// so the result's paths never reach someone who cannot read them (TC-0182
// finding 6). Anyone who passes it can read all of them, so there is
// nothing left to strip.
func (s *Server) handleEncodeApplyStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := s.encodeApply.status()
	if !ok || !canSeeJob(caller(r), job.Libraries) {
		writeJSON(w, encodeApplyJob{State: encodeApplyStateIdle})
		return
	}
	writeJSON(w, job)
}

// handleEncodeApplyCancel stops an in-flight pass. Every file already
// encoded stays encoded — see encodeApplyBatch.cancel's own comment.
//
// Same rules as DELETE /api/jobs/{id} (TC-0182 finding 5): a pass the
// caller cannot see answers idle and is left alone; one they can see but
// lack write access on every library of is 403 (canCancelJob).
func (s *Server) handleEncodeApplyCancel(w http.ResponseWriter, r *http.Request) {
	id := caller(r)
	if job, ok := s.encodeApply.status(); ok {
		if !canSeeJob(id, job.Libraries) {
			writeJSON(w, encodeApplyJob{State: encodeApplyStateIdle})
			return
		}
		if job.State == encodeApplyStateRunning && !canCancelJob(id, "encode", job.Libraries) {
			jsonError(w, http.StatusForbidden, "write access required")
			return
		}
	}
	s.encodeApply.cancel()
	job, ok := s.encodeApply.status()
	if !ok {
		job = encodeApplyJob{State: encodeApplyStateIdle}
	}
	writeJSON(w, job)
}

// buildEncodeApplyPlan computes, for each file, whether it is eligible —
// resolving each library once via libDeletable (video cutter item
// decision 6/stage 4's own posture: applying a profile touches bytes on
// the same terms deleting or converting one does). It performs no
// mutation, and deliberately does not probe any file: the real per-file
// checks that need a probe (no video stream, embedded cover art) are
// ApplyProfileFile's own job when the pass actually reaches that file —
// the same division of labor ConvertMovFile's plan/apply split already
// uses, so a plan of a few thousand files costs no ffprobe at all.
func (s *Server) buildEncodeApplyPlan(ctx context.Context, id identity, files []db.File) ([]encodeApplyItem, map[string]*config.Library) {
	type libState struct {
		lib    *config.Library
		reason string // "" = eligible
	}
	cache := map[string]libState{}
	libs := map[string]*config.Library{}
	resolve := func(libID string) libState {
		if st, ok := cache[libID]; ok {
			return st
		}
		lib, reason := s.libDeletable(ctx, id, libID)
		st := libState{lib: lib, reason: reason}
		cache[libID] = st
		if reason == "" {
			libs[libID] = lib
		}
		return st
	}

	items := make([]encodeApplyItem, 0, len(files))
	for _, f := range files {
		codec := ""
		if f.Video != nil {
			codec = f.Video.VideoCodec
		}
		it := encodeApplyItem{ID: f.ID, Path: f.Path, Size: f.Size, Codec: codec}
		if ext, converting := scan.EncodeTarget(f.Path); converting {
			it.To = strings.TrimSuffix(f.Path, filepath.Ext(f.Path)) + ext
		}
		if config.NormalizeType(config.MediaType(f.Type)) != config.MediaTypeVideo {
			it.Status = eapNotVideo
			items = append(items, it)
			continue
		}
		st := resolve(f.Library)
		if st.reason != "" {
			it.Status = st.reason
			items = append(items, it)
			continue
		}
		it.Status = eapPlanned
		it.Reason = indexedDropNote(f)
		items = append(items, it)
	}
	return items, libs
}

// indexedDropNote tells the user, before anything runs, which audio or
// subtitle streams an encode of f will drop because no MP4 can carry them,
// and which audio it keeps — the same convert.EncodeFates the apply runs,
// over streams rebuilt from the index rather than probed, so a plan of
// thousands of files still costs no ffprobe. The apply's own probe is
// authoritative, and its note lands in the result.
func indexedDropNote(f db.File) string {
	return mediainfo.DropNote(convert.EncodeFates(indexedStreams(f)))
}

// indexedStreams rebuilds the audio and subtitle streams the index knows
// about (no data streams — nothing a drop note names). A file with one
// audio track has only audio_codec; one indexed during the few hours
// audio_codecs was written has codecs but no other identity.
func indexedStreams(f db.File) []mediainfo.Stream {
	v := f.Video
	if v == nil {
		return nil
	}
	var out []mediainfo.Stream
	switch {
	case len(v.AudioTracks) > 0:
		for i, a := range v.AudioTracks {
			out = append(out, mediainfo.Stream{Type: "audio", Ordinal: i, Codec: a.Codec, Tag: a.Tag,
				Channels: a.Channels, Layout: a.Layout, Language: a.Language, Title: a.Title})
		}
	case len(v.AudioCodecs) > 0:
		for i, c := range v.AudioCodecs {
			out = append(out, mediainfo.Stream{Type: "audio", Ordinal: i, Codec: c})
		}
	case v.AudioCodec != "":
		out = append(out, mediainfo.Stream{Type: "audio", Codec: v.AudioCodec})
	}
	for i, st := range v.Subtitles {
		out = append(out, mediainfo.Stream{Type: "subtitle", Ordinal: i, Codec: st.Codec, Language: st.Language})
	}
	return out
}

// encodeSlotPollInterval bounds how often runEncodeApply retries a busy
// --transcode-sessions budget. This job runs detached rather than inside
// a request that could simply answer 503 the way media.go's
// serveTranscodedVideo does — see fallbacks.acquireEncode's own comment —
// so unlike a live viewer it can afford to wait its turn instead of
// failing the whole selection because a browser happened to be watching
// something at the same moment.
const encodeSlotPollInterval = 2 * time.Second

// acquireEncodeSlot blocks until a video-encode slot is free or ctx ends,
// joining fallbacks' own budget (video cutter item finding 12) rather than
// opening a second one for this job. Also used by handleCut's smart-cut
// path (videocut.go, job-queue item stage 7, finding 6) for the identical
// reason: that job is detached and polled too, so it can wait its turn
// rather than failing outright.
func (s *Server) acquireEncodeSlot(ctx context.Context) bool {
	for {
		if s.fallbacks.acquireEncode() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(encodeSlotPollInterval):
		}
	}
}

// runEncodeApply performs the pass, recording progress as it goes.
// Strictly serial (encodeapplyjob.go's own doc comment explains why), and
// it never aborts on a single bad file: a real selection will contain
// something the profile cannot be applied to (no video stream, embedded
// cover art, a codec ffmpeg cannot decode) and losing the rest of the selection to
// one such file would be absurd — the same posture runConvert and
// runTranscribeBatch already take.
// saveAsNew, filename and qualityCheck are single-file only
// (resolveEncodeApply rejects each for any other selection shape), so they
// apply to at most one item in the loop below regardless of how many items
// it holds.
func (s *Server) runEncodeApply(ctx context.Context, items []encodeApplyItem, byID map[string]db.File,
	libs map[string]*config.Library, profile encodeprofile.Profile, saveAsNew bool, filename, qualityCheck string) {

	res := &encodeApplyResult{Requested: len(items), Skipped: []batchItem{}, Failed: []batchItem{}}
	done := 0

	for _, it := range items {
		if it.Status != eapPlanned {
			reason := it.Status
			if it.Reason != "" {
				reason = it.Reason
			}
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: reason})
			done++
			s.encodeApply.progress(done, "")
			continue
		}
		if ctx.Err() != nil {
			// Cancelled, or the server is shutting down.
			res.Skipped = append(res.Skipped,
				batchItem{Path: it.Path, Reason: "stopped before this file was reached"})
			done++
			s.encodeApply.progress(done, "")
			continue
		}

		s.encodeApply.progress(done, it.ID)
		lib := libs[byID[it.ID].Library]
		if lib == nil {
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: "unknown library"})
			done++
			s.encodeApply.progress(done, "")
			continue
		}

		if !s.acquireEncodeSlot(ctx) {
			res.Skipped = append(res.Skipped,
				batchItem{Path: it.Path, Reason: "stopped before this file was reached"})
			done++
			s.encodeApply.progress(done, "")
			continue
		}
		out, err := scan.ApplyProfileFile(ctx, s.store, *lib, it.ID, profile, saveAsNew, filename, scan.ApplyProfileOptions{
			OnOutput:   s.encodeApply.appendLog,
			OnProgress: s.encodeApply.fileProgress,
		})

		switch {
		case err != nil:
			// The id no longer resolves — the one case ApplyProfileFile
			// returns a real error for, same as ConvertMovFile.
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: err.Error()})
			slog.Error("apply encoding profile failed (batch)", "file", it.ID, "err", err)
		case out.Status == "applied":
			res.Applied++
			if out.Notes != "" {
				res.Notes = append(res.Notes, batchItem{Path: it.Path, Reason: out.Notes})
			}
			s.encodeApply.addEncodeTime(out.RemuxElapsed)
			if out.NewID != "" {
				// Save-as-new: the id/path the client needs to navigate to
				// the newly minted record, since it did not exist before
				// this pass and no other field of the result names it.
				res.NewID, res.NewPath = out.NewID, out.NewPath
			}
			if out.Reason != "" {
				slog.Warn("apply encoding profile: index update warning (batch)",
					"file", it.ID, "path", it.Path, "reason", out.Reason)
			}
		case out.Status == "refused":
			res.Skipped = append(res.Skipped, batchItem{Path: it.Path, Reason: out.Reason})
		default: // "failed"
			res.Failed = append(res.Failed, batchItem{Path: it.Path, Reason: out.Reason})
			s.report(ctx, telemetry.Signal{
				Event: telemetry.EventEncodeFailed, Library: lib.ID, FileID: it.ID, Path: it.Path,
				Detail: "applying encoding profile " + profile.Name,
				Err:    fmt.Errorf("%s", out.Reason),
			})
		}

		// The quality check runs only on a committed encode, still holding
		// the encode slot, and with Done held back so the bar does not read
		// 100% while it runs (qualitycheck.go). Its outcome never changes
		// the tally above: the file encoded, whatever the check says.
		if err == nil && out.Status == "applied" && qualityCheck != "" {
			s.encodeApply.setPhase(encodePhaseQualityCheck)
			s.encodeApply.setQualityCheckResult(
				s.runQualityCheck(ctx, qualityCheck, out.OriginalAbs, out.OutputAbs))
			s.encodeApply.setPhase(encodePhaseEncoding)
		}
		s.fallbacks.releaseEncode()
		done++
		s.encodeApply.progress(done, "")
	}

	s.encodeApply.finish(res, nil)
}
