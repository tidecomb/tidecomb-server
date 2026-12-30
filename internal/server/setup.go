package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/setup"
)

// componentStatus is one optional component as the Settings > Setup page
// sees it: what the probe found on disk, plus whatever install is in flight
// or last failed.
//
// The job fields are added here by embedding rather than being pushed down
// into setup.Status, so internal/setup keeps knowing nothing about jobs —
// its Probe stays a function of the filesystem alone, and stays callable by
// anything that only wants to ask what is present. Go flattens an embedded
// struct into the enclosing JSON object, so the wire shape is one flat
// component the way a client would expect.
type componentStatus struct {
	setup.Status
	// Installing is a download in flight right now. DownloadedBytes counts
	// against Status.ExpectedBytes, which the page already has, so no
	// second total is reported.
	Installing      bool   `json:"installing,omitempty"`
	DownloadedBytes int64  `json:"downloaded_bytes,omitempty"`
	Error           string `json:"error,omitempty"`
}

// setupView is the Settings > Setup page's whole state: which optional
// components exist, which are installed, whether this server is currently
// permitted to fetch one, and where they live on disk.
//
// PluginDir is not decoration. Installing by hand is a first-class path —
// some deployments are never permitted to reach the network at all, and the
// probe cannot tell a hand-placed file from a downloaded one — so the page
// has to be able to say where "here" is. Empty when the server has no data
// dir, in which case there is nowhere to place anything.
//
// ArtworkLookup is the other network switch (TC-0228), reported here because
// this is where an admin sets it; its state is also on GET /api/integrations
// for everyone else.
type setupView struct {
	Components       []componentStatus `json:"components"`
	DownloadsEnabled bool              `json:"downloads_enabled"`
	PluginDir        string            `json:"plugin_dir,omitempty"`
	ArtworkLookup    artworkLookupView `json:"artwork_lookup"`
}

// setupState builds the view: the probe, overlaid with live job state.
//
// One document rather than a separate progress route. The page polls this
// to render the table anyway, and a failed background install has to be
// discoverable on the same endpoint as the row it belongs to — otherwise a
// client has two documents to reconcile and one of them can silently be the
// only place an error appears.
//
// The jobs are read before the disk, and the order matters: an install puts
// its file in place and only then stops running. The other way round, one
// that finished between the two reads came out as neither installing nor
// found, and the page, which polls only while something is installing, kept
// showing that. This way round, the worst case is "installing" for one poll
// too many.
func (s *Server) setupState(r *http.Request) setupView {
	jobs := make(map[string]installJob, len(setup.Components))
	for _, c := range setup.Components {
		if job, ok := s.installs.status(c.Name); ok {
			jobs[c.Name] = job
		}
	}
	probed := setup.Probe(s.dataDir)
	view := setupView{
		Components:       make([]componentStatus, 0, len(probed)),
		DownloadsEnabled: s.store.SetupDownloadsEnabled(r.Context()),
		ArtworkLookup:    s.artworkLookupState(r.Context()),
	}
	for _, st := range probed {
		c := componentStatus{Status: st}
		if job, ok := jobs[st.Name]; ok {
			c.Installing = job.State == installStateRunning
			c.DownloadedBytes = job.Done
			c.Error = job.Error
		}
		view.Components = append(view.Components, c)
	}
	if s.dataDir != "" {
		view.PluginDir = filepath.Join(s.dataDir, setup.Dir)
	}
	return view
}

// handleSetup reports the optional-component registry and its state on disk.
//
// Global admin only, the same gate /api/users and /api/server-info use: it
// names filesystem paths and reports whether this server may open an
// outbound connection, which is operator information rather than library
// information.
//
// An empty list means "nothing is offered", never "the page failed" — a
// build can legitimately register nothing, and a client must render that
// as an explicit empty state rather than as an error or a blank frame.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.setupState(r))
}

// setupPatch is the PATCH body: a nil field is left unchanged, matching the
// settingsPatch convention so partial updates work the same way everywhere.
type setupPatch struct {
	DownloadsEnabled *bool               `json:"downloads_enabled"`
	ArtworkLookup    *artworkLookupPatch `json:"artwork_lookup"`
}

// handleSetupUpdate flips the two switches that decide whether this server
// ever opens an outbound connection, the downloads switch and online artwork
// lookup (with that feature's fill ceiling and result retention), and
// returns the full resulting document so a client never re-fetches to know
// what it holds.
//
// The switches live on this endpoint rather than on /api/settings, where
// every other server-wide toggle lives: GET /api/settings is readable by
// any authenticated user and PATCH by a global admin, but these are the
// moments a deployment stops being one that cannot reach the network, and
// they belong on one admin-only page with the hosts they reach. (Artwork
// lookup's state is readable by everyone through GET /api/integrations; the
// downloads switch's is not.)
//
// The whole body is validated before anything is written.
func (s *Server) handleSetupUpdate(w http.ResponseWriter, r *http.Request) {
	var patch setupPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	al := patch.ArtworkLookup
	if al != nil {
		if err := al.validate(); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if patch.DownloadsEnabled != nil {
		if err := s.store.SetSetupDownloadsEnabled(r.Context(), *patch.DownloadsEnabled); err != nil {
			s.internalError(w, err)
			return
		}
		// Worth a line in the log on its own: this is the moment a
		// deployment stops being one that cannot reach the network.
		slog.Info("setup downloads switch changed", "enabled", *patch.DownloadsEnabled)
	}
	if al != nil {
		ctx := r.Context()
		if al.Enabled != nil {
			if err := s.store.SetArtworkLookupEnabled(ctx, *al.Enabled); err != nil {
				s.internalError(w, err)
				return
			}
			// The same moment as the downloads switch: from here the
			// server may send artist, album and title text to the hosts
			// named, whenever a user runs a lookup.
			slog.Info("artwork lookup switch changed", "enabled", *al.Enabled,
				"hosts", strings.Join(artlookup.AllowedHosts, ","))
		}
		if al.Fill != nil {
			if err := s.store.SetArtworkLookupFill(ctx, *al.Fill); err != nil {
				s.internalError(w, err)
				return
			}
			slog.Info("artwork lookup fill fields changed", "fill", strings.Join(s.store.ArtworkLookupFill(ctx), ","))
		}
		if al.KeepDays != nil {
			if err := s.store.SetArtworkLookupKeepDays(ctx, *al.KeepDays); err != nil {
				s.internalError(w, err)
				return
			}
			slog.Info("artwork lookup result retention changed", "days", *al.KeepDays)
			// The new retention applies to the rows already there, at once,
			// as a shortened job-history retention does.
			if err := s.store.RetimeArtworkLookups(ctx, *al.KeepDays); err != nil {
				s.internalError(w, err)
				return
			}
			if _, err := s.pruneArtworkLookups(ctx, time.Now()); err != nil {
				s.internalError(w, err)
				return
			}
		}
	}
	writeJSON(w, s.setupState(r))
}

// handleSetupInstall starts a download, detached, and replies 202 with the
// same document GET serves — so the client that started it renders progress
// from the response it already has.
//
// Refuses unless the operator has turned downloads on. That check is the
// whole promise: a server nobody has flipped the switch on makes no
// outbound connection, whatever is in the registry and whoever asks.
func (s *Server) handleSetupInstall(w http.ResponseWriter, r *http.Request) {
	c, ok := setup.Find(r.PathValue("name"))
	if !ok {
		jsonError(w, http.StatusNotFound, "no such component")
		return
	}
	if !s.store.SetupDownloadsEnabled(r.Context()) {
		jsonError(w, http.StatusForbidden,
			"downloads are turned off — enable them in Settings > Setup, or place the file in the plugin directory by hand")
		return
	}
	if s.dataDir == "" {
		jsonError(w, http.StatusConflict, "this server has no data directory, so there is nowhere to install to")
		return
	}
	if c.DownloadURL == "" || c.SHA256 == "" {
		jsonError(w, http.StatusConflict, "this component has no pinned download and must be installed by hand")
		return
	}

	// Attributed to the caller for job history; this route is adminOnly at
	// registration, so no other identity check is needed here.
	job, ctx, started := s.installs.begin(s.ctx, c.Name, c.SizeBytes, actorOf(caller(r)))
	if !started {
		jsonError(w, http.StatusConflict, "an install is already running for this component")
		return
	}
	// The server-lifetime context, not the request's: an admin who
	// navigates away must not cancel a download that runs for an hour, but
	// shutdown must — and so must the Cancel button, which is why begin
	// derives a per-job cancel from it. The error is recorded on the job
	// the client polls.
	go func() {
		slog.Info("installing optional component", "component", c.Name, "url", c.DownloadURL, "bytes", c.SizeBytes)
		err := setup.Install(ctx, s.dataDir, c, func(n int64) { s.installs.progress(job, n) })
		switch {
		case err == nil:
			slog.Info("optional component installed", "component", c.Name)
		case errors.Is(err, context.Canceled):
			// An admin pressing Cancel, or a shutdown. Deliberate, so it is
			// not an error: logging it as one would put a fault in the log
			// for someone doing exactly what the button is for.
			slog.Info("optional component install stopped", "component", c.Name)
		default:
			slog.Error("optional component install failed", "component", c.Name, "err", err)
		}
		s.installs.finish(job, err)
	}()

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, s.setupState(r))
}

// handleSetupRemove cancels an install in flight, or removes an installed
// asset when there is none.
//
// One route with both meanings because they are the same intent — "I do not
// want this component here" — and because a page that shows one button
// should not need to know which of two endpoints applies to the state it is
// currently rendering.
//
// Deliberately not gated by the downloads switch. Deleting a file is not a
// network act, and an operator running a server that is never permitted to
// fetch must still be able to remove an asset they placed by hand.
func (s *Server) handleSetupRemove(w http.ResponseWriter, r *http.Request) {
	c, ok := setup.Find(r.PathValue("name"))
	if !ok {
		jsonError(w, http.StatusNotFound, "no such component")
		return
	}
	if s.installs.cancel(c.Name) {
		slog.Info("optional component install cancelled", "component", c.Name)
		writeJSON(w, s.setupState(r))
		return
	}
	if s.dataDir == "" {
		jsonError(w, http.StatusConflict, "this server has no data directory")
		return
	}
	if err := setup.Remove(s.dataDir, c); err != nil {
		if errors.Is(err, setup.ErrNoDataDir) {
			jsonError(w, http.StatusConflict, "this server has no data directory")
			return
		}
		s.internalError(w, err)
		return
	}
	// The record of a failed attempt must not outlive the file it was
	// about, or the page reports a fault for a component that is now
	// simply not installed.
	s.installs.forget(c.Name)
	writeJSON(w, s.setupState(r))
}
