package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// Online artwork lookup (TC-0228): the switch, the fill ceiling and the
// result retention, all set by a global admin on PATCH /api/setup, and the
// gate every lookup route passes before it may reach a catalog.
//
// Unlike the Setup downloads switch, whose state is operator information
// reported only to a global admin, this one is readable by every signed-in
// user (GET /api/integrations): the dashboard's Tools › Album art entry is
// shown even while the feature is off, because that page is how anyone
// learns the feature exists, and it has to say whether it is on, what it
// sends and to whom.

// artworkLookupView is the feature's state as clients read it, the same
// object on GET /api/setup (admin) and GET /api/integrations (any user).
type artworkLookupView struct {
	Enabled bool `json:"enabled"`
	// Fill is what lookups may fill, the admin's ceiling; Fields is every
	// field an admin could allow, for the Setup page's checkboxes.
	Fill     []string `json:"fill"`
	Fields   []string `json:"fields"`
	KeepDays int      `json:"keep_days"`
	// Hosts and Sent say where lookups go and what they carry, so a page
	// can say so whether or not the feature is on.
	Hosts []string `json:"hosts"`
	Sent  []string `json:"sent"`
}

func (s *Server) artworkLookupState(ctx context.Context) artworkLookupView {
	return artworkLookupView{
		Enabled:  s.store.ArtworkLookupEnabled(ctx),
		Fill:     s.store.ArtworkLookupFill(ctx),
		Fields:   db.ArtworkFillFields,
		KeepDays: s.store.ArtworkLookupKeepDays(ctx),
		Hosts:    artlookup.AllowedHosts,
		Sent:     artlookup.Sent,
	}
}

// integrationsView is GET /api/integrations: the network integrations a
// global admin can turn on, and whether they are on. One key per
// integration, so a later one is additive.
type integrationsView struct {
	ArtworkLookup artworkLookupView `json:"artwork_lookup"`
}

// handleIntegrations reports the integrations' state to any signed-in user.
//
// A separate document rather than a field on GET /api/session (TC-0228
// stage 2 decision): the session is who the caller is and is also written
// by login and impersonation, while this is server state that changes when
// an admin flips a switch; a client re-reads it on its own schedule (the
// dashboard after Setup is saved, a native client on connect) without
// re-reading its identity. It also keeps two settings reads off every
// session check.
func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, integrationsView{ArtworkLookup: s.artworkLookupState(r.Context())})
}

// artworkLookupPatch is the artwork_lookup part of PATCH /api/setup; a nil
// field is left unchanged.
type artworkLookupPatch struct {
	Enabled  *bool     `json:"enabled"`
	Fill     *[]string `json:"fill"`
	KeepDays *int      `json:"keep_days"`
}

// validate refuses the whole patch before anything is written, so a bad
// field never leaves the others half applied.
func (p *artworkLookupPatch) validate() error {
	if p.Fill != nil {
		for _, f := range *p.Fill {
			if !slices.Contains(db.ArtworkFillFields, f) {
				return fmt.Errorf("artwork_lookup.fill: unknown field %q (one of %s)", f, strings.Join(db.ArtworkFillFields, ", "))
			}
		}
	}
	if p.KeepDays != nil && (*p.KeepDays < db.MinArtworkLookupKeepDays || *p.KeepDays > db.MaxArtworkLookupKeepDays) {
		return fmt.Errorf("artwork_lookup.keep_days must be %d to %d", db.MinArtworkLookupKeepDays, db.MaxArtworkLookupKeepDays)
	}
	return nil
}

// errArtworkLookupOff is the 409 every lookup route answers while the
// switch is off.
const errArtworkLookupOff = "online artwork lookup is turned off by the server's admin"

// artworkLookup is the one way a handler reaches the catalogs client, and
// every lookup route (stages 4 and 5) calls it first, after its own
// library-write check:
//
//   - 409 while the switch is off. The switch is read on every call, so
//     turning it off stops the next request, not the next restart.
//   - 422 when fill names a field the admin does not allow (or no field at
//     all). A run may narrow the ceiling, never widen it.
//
// fill nil means "everything allowed"; an empty, non-nil fill means
// "the picture only". On success it returns the client and the fill to use,
// deduplicated and in db.ArtworkFillFields order. On failure it has written
// the response, and the caller returns.
func (s *Server) artworkLookup(w http.ResponseWriter, r *http.Request, fill []string) (*artlookup.Client, []string, bool) {
	ctx := r.Context()
	if !s.store.ArtworkLookupEnabled(ctx) {
		jsonError(w, http.StatusConflict, errArtworkLookupOff)
		return nil, nil, false
	}
	allowed := s.store.ArtworkLookupFill(ctx)
	if fill == nil {
		return s.artlookup, allowed, true
	}
	for _, f := range fill {
		if !slices.Contains(allowed, f) {
			what := "none"
			if len(allowed) > 0 {
				what = strings.Join(allowed, ", ")
			}
			jsonError(w, http.StatusUnprocessableEntity,
				fmt.Sprintf("lookups may not fill %q on this server; the admin allows: %s", f, what))
			return nil, nil, false
		}
	}
	use := []string{}
	for _, f := range allowed {
		if slices.Contains(fill, f) {
			use = append(use, f)
		}
	}
	return s.artlookup, use, true
}
