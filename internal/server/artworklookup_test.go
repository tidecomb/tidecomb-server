package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

func integrations(t *testing.T, h http.Handler, cookie *http.Cookie) artworkLookupView {
	t.Helper()
	w := jsonReq(t, h, "GET", "/api/integrations", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/integrations = %d, body %s", w.Code, w.Body)
	}
	var v integrationsView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v.ArtworkLookup
}

// TestIntegrationsReadableByEveryUser: the Album art page is shown to anyone
// who can write a library even while the feature is off, and has to say
// whether it is on, what it sends and where, so a plain viewer can read the
// state, though only a global admin can change it.
func TestIntegrationsReadableByEveryUser(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"clips":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")

	v := integrations(t, h, viewer)
	if v.Enabled {
		t.Error("artwork lookup reported on for a fresh server")
	}
	if !slices.Equal(v.Fill, db.ArtworkFillFields) || !slices.Equal(v.Fields, db.ArtworkFillFields) {
		t.Errorf("fill = %v, fields = %v, want every field by default", v.Fill, v.Fields)
	}
	if v.KeepDays != db.DefaultArtworkLookupKeepDays {
		t.Errorf("keep_days = %d", v.KeepDays)
	}
	if !slices.Equal(v.Hosts, artlookup.AllowedHosts) || !slices.Equal(v.Sent, artlookup.Sent) {
		t.Errorf("hosts = %v, sent = %v", v.Hosts, v.Sent)
	}

	if w := jsonReq(t, h, "GET", "/api/integrations", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous GET /api/integrations = %d, want 401", w.Code)
	}
	if w := jsonReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"enabled":true}}`, viewer); w.Code != http.StatusForbidden {
		t.Errorf("viewer PATCH /api/setup = %d, want 403", w.Code)
	}
	if integrations(t, h, viewer).Enabled {
		t.Error("a viewer's refused PATCH turned the feature on")
	}
}

func TestSetupPatchArtworkLookup(t *testing.T) {
	registerComponent(t)
	h, _, _ := testServer(t)

	w := adminReq(t, h, "PATCH", "/api/setup",
		`{"artwork_lookup":{"enabled":true,"fill":["date","album"],"keep_days":30}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, body %s", w.Code, w.Body)
	}
	var patched setupView
	if err := json.Unmarshal(w.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	al := patched.ArtworkLookup
	if !al.Enabled || !slices.Equal(al.Fill, []string{"album", "date"}) || al.KeepDays != 30 {
		t.Errorf("PATCH response artwork_lookup = %+v", al)
	}
	if patched.DownloadsEnabled {
		t.Error("the artwork switch turned downloads on: they are separate switches")
	}
	// GET /api/integrations is the same object.
	var iv integrationsView
	if err := json.Unmarshal(adminReq(t, h, "GET", "/api/integrations", "").Body.Bytes(), &iv); err != nil {
		t.Fatal(err)
	}
	if !iv.ArtworkLookup.Enabled || !slices.Equal(iv.ArtworkLookup.Fill, al.Fill) {
		t.Errorf("integrations disagree with setup: %+v", iv.ArtworkLookup)
	}

	// Every field is validated before anything is written.
	for _, body := range []string{
		`{"artwork_lookup":{"enabled":false,"fill":["comment"]}}`,
		`{"artwork_lookup":{"enabled":false,"keep_days":0}}`,
		`{"artwork_lookup":{"enabled":false,"keep_days":91}}`,
	} {
		if w := adminReq(t, h, "PATCH", "/api/setup", body); w.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s = %d, want 400", body, w.Code)
		}
	}
	if al := setupState(t, h).ArtworkLookup; !al.Enabled || al.KeepDays != 30 {
		t.Errorf("a refused PATCH changed state: %+v", al)
	}

	// An empty fill is allowed (the picture only) and is not "unset".
	if w := adminReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"fill":[]}}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH empty fill = %d, body %s", w.Code, w.Body)
	}
	if al := setupState(t, h).ArtworkLookup; al.Fill == nil || len(al.Fill) != 0 {
		t.Errorf("empty fill read back as %v", al.Fill)
	}
	if !strings.Contains(adminReq(t, h, "GET", "/api/setup", "").Body.String(), `"fill":[]`) {
		t.Error("an empty fill must serialize as [], not null")
	}

	// Off again, and an absent object changes nothing.
	if w := adminReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"enabled":false}}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH off = %d", w.Code)
	}
	if w := adminReq(t, h, "PATCH", "/api/setup", `{"downloads_enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH downloads = %d", w.Code)
	}
	if al := setupState(t, h).ArtworkLookup; al.Enabled || al.KeepDays != 30 {
		t.Errorf("after off and an unrelated patch: %+v", al)
	}
}

// gateHandler stands in for a lookup route (stages 4 and 5): the gate first,
// then one request through the client it hands back. fill comes from the
// query: absent means nil, "-" means empty.
func gateHandler(s *Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var fill []string
		if q, ok := r.URL.Query()["fill"]; ok {
			fill = []string{}
			if q[0] != "-" {
				fill = strings.Split(q[0], ",")
			}
		}
		c, use, ok := s.artworkLookup(w, r, fill)
		if !ok {
			return
		}
		if r.URL.Query().Get("fetch") == "1" {
			_, _ = c.Picture(r.Context(), "https://is1-ssl.mzstatic.com/image/thumb/cover/600x600bb.jpg")
		}
		writeJSON(w, map[string][]string{"fill": use})
	}
}

func gate(t *testing.T, s *Server, query string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	gateHandler(s)(w, httptest.NewRequest("GET", "/lookup?"+query, nil))
	return w
}

func TestArtworkLookupGate(t *testing.T) {
	s, h, _, _ := newTestServer(t)

	w := gate(t, s, "fill=album")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "turned off by the server's admin") {
		t.Fatalf("gate while off = %d %s, want 409 turned off", w.Code, w.Body)
	}

	if w := adminReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"enabled":true,"fill":["album","date"]}}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d", w.Code)
	}
	for _, tc := range []struct {
		query string
		code  int
		fill  string
	}{
		{"", 200, `["album","date"]`},                     // nil: everything allowed
		{"fill=-", 200, `[]`},                             // the picture only
		{"fill=date,album,date", 200, `["album","date"]`}, // canonical order, deduplicated
		{"fill=genre", 422, ""},                           // known, but not allowed here
		{"fill=album,comment", 422, ""},                   // never a fill field
	} {
		w := gate(t, s, tc.query)
		if w.Code != tc.code {
			t.Errorf("%q: %d %s, want %d", tc.query, w.Code, w.Body, tc.code)
			continue
		}
		if tc.fill != "" && !strings.Contains(w.Body.String(), `"fill":`+tc.fill) {
			t.Errorf("%q: body %s, want fill %s", tc.query, w.Body, tc.fill)
		}
	}

	// The admin allowing nothing: any named field is refused, the picture
	// alone is not.
	if w := adminReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"fill":[]}}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d", w.Code)
	}
	if w := gate(t, s, "fill=album"); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "allows: none") {
		t.Errorf("fill with none allowed = %d %s", w.Code, w.Body)
	}
	if w := gate(t, s, "fill=-"); w.Code != http.StatusOK {
		t.Errorf("picture only with none allowed = %d", w.Code)
	}
}

// netRecorder counts what reaches the network under artlookup's guard.
type netRecorder struct{ hits atomic.Int32 }

func (r *netRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.hits.Add(1)
	return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}

// TestArtworkLookupOffSendsNothing is the promise behind the README: with
// the switch off no request leaves the server, however a lookup route is
// called. The recorder sits where the network would be, under the allow-list,
// and the same route does reach it once the switch is on, so a zero is not
// a broken pipe.
func TestArtworkLookupOffSendsNothing(t *testing.T) {
	s, h, _, _ := newTestServer(t)
	rec := &netRecorder{}
	s.artlookup = artlookup.New(artlookup.Config{Version: APIVersion, Transport: rec})

	for _, q := range []string{"fetch=1", "fetch=1&fill=album", "fetch=1&fill=-"} {
		if w := gate(t, s, q); w.Code != http.StatusConflict {
			t.Errorf("%s while off = %d", q, w.Code)
		}
	}
	if n := rec.hits.Load(); n != 0 {
		t.Fatalf("%d requests reached the network with lookups off", n)
	}

	if w := adminReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"enabled":true}}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d", w.Code)
	}
	if w := gate(t, s, "fetch=1"); w.Code != http.StatusOK {
		t.Fatalf("lookup while on = %d %s", w.Code, w.Body)
	}
	if n := rec.hits.Load(); n != 1 {
		t.Fatalf("%d requests with lookups on, want 1 (the recorder must be reachable)", n)
	}

	// And off again stops the very next request.
	if w := adminReq(t, h, "PATCH", "/api/setup", `{"artwork_lookup":{"enabled":false}}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d", w.Code)
	}
	if w := gate(t, s, "fetch=1"); w.Code != http.StatusConflict {
		t.Errorf("after turning off = %d", w.Code)
	}
	if n := rec.hits.Load(); n != 1 {
		t.Errorf("%d requests after turning off, want still 1", n)
	}
}
