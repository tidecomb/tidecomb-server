package server

import (
	"encoding/json"
	"net/http"
)

// maxDedupeProbe bounds one probe request. A camera roll is tens of
// thousands of assets, so the client batches; 1000 signatures is ~32 KB of
// hex, which keeps the body comfortably small while making a 50k-asset
// backup 50 round trips rather than 50,000.
const maxDedupeProbe = 1000

// dedupeReq is the body of POST /api/files/dedupe.
type dedupeReq struct {
	Library string   `json:"library"`
	Csigs   []string `json:"csigs"`
}

// dedupeResp reports which of the offered signatures the library already
// holds. Signatures, not file records: the caller is deciding what not to
// upload, and returning the matching documents would ship megabytes to
// answer what is really a list of booleans.
type dedupeResp struct {
	Library string   `json:"library"`
	Known   []string `json:"known"`
	// Checked is the de-duplicated count actually looked up, which can be
	// lower than what was sent. Reported so a client can tell "you asked
	// about fewer things than you thought" from "nothing matched".
	Checked int `json:"checked"`
}

// handleDedupe answers "which of these content signatures do you already
// have in this library" — the probe an upload client runs before sending
// bytes.
//
// A POST rather than a `?csig=` filter on /api/search, deliberately: this
// is set membership, not search. Reusing the search path would ship whole
// documents to answer a boolean, put a 32 KB query string through every
// proxy in between, and add a non-search concern to search.BuildWhere,
// which is kept pure on purpose.
//
// **The answer is advisory, never authoritative.** A client computing a
// signature from a partially-downloaded iCloud asset can compute the
// wrong one, so a false "no" here must cost bandwidth and nothing else —
// the binding dedupe decision belongs at commit, on the bytes the server
// actually received.
//
// Gated on canRead for the named library, and scoped to it. A probe that
// searched every library would let a caller learn that content exists
// somewhere they cannot read.
func (s *Server) handleDedupe(w http.ResponseWriter, r *http.Request) {
	var req dedupeReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Library == "" {
		jsonError(w, http.StatusBadRequest, "library is required")
		return
	}
	if !caller(r).canRead(req.Library) {
		jsonError(w, http.StatusForbidden, "no access to that library")
		return
	}
	if len(req.Csigs) > maxDedupeProbe {
		jsonError(w, http.StatusBadRequest, "too many signatures in one request")
		return
	}
	// The library must exist, or a typo reads as "you have none of these"
	// and the client re-uploads its entire camera roll.
	if _, err := s.store.GetLibrary(r.Context(), req.Library); err != nil {
		jsonError(w, http.StatusNotFound, "no such library")
		return
	}

	known, err := s.store.KnownCsigs(r.Context(), req.Library, req.Csigs)
	if err != nil {
		s.internalError(w, err)
		return
	}
	if known == nil {
		// Encode as [] rather than null: a client iterating the result
		// should not have to special-case the empty answer.
		known = []string{}
	}
	writeJSON(w, dedupeResp{Library: req.Library, Known: known, Checked: distinctNonEmpty(req.Csigs)})
}

func distinctNonEmpty(values []string) int {
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if v != "" {
			seen[v] = true
		}
	}
	return len(seen)
}
