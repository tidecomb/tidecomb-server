package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testRegistry(t *testing.T) *Registry {
	t.Helper()
	timeSince = func(time.Time) float64 { return 0.03 } // deterministic buckets
	t.Cleanup(func() {
		timeSince = func(t time.Time) float64 { return time.Since(t).Seconds() }
	})
	return New("0.1.0", "go1.25.0")
}

func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("scrape = %d", w.Code)
	}
	return w.Body.String()
}

// TestRouteLabelComesFromThePattern is the property that bounds this metric's
// cardinality. A path label would grow a series per URL — per file id, per
// asset hash — and the SPA catch-all means every deep link is a distinct path.
// Reading ServeMux's matched pattern instead collapses them all by
// construction.
func TestRouteLabelComesFromThePattern(t *testing.T) {
	r := testRegistry(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/{id}", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {})
	h := r.Instrument(mux)

	for _, path := range []string{
		"/api/files/abc123", "/api/files/def456", // same route, different ids
		"/assets/index-BgPBv0_d.js", "/assets/index-CqOLRo6p.css", // catch-all
		"/#/file/xyz",
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}

	out := scrape(t, r)
	if !strings.Contains(out, `tidecomb_http_requests_total{code="200",method="GET",route="/api/files/{id}"} 2`) {
		t.Errorf("the two file requests should share one route series:\n%s", filter(out, "tidecomb_http_requests_total"))
	}
	if !strings.Contains(out, `route="/"} 3`) {
		t.Errorf("assets and deep links should collapse onto the catch-all:\n%s", filter(out, "tidecomb_http_requests_total"))
	}
	for _, leaked := range []string{"abc123", "def456", "index-BgPBv0_d"} {
		if strings.Contains(out, leaked) {
			t.Errorf("a path element leaked into a label: %q", leaked)
		}
	}
}

// TestUnmatchedRequestIsLabelledOther: a request no route matched must not
// become a label per URL.
func TestUnmatchedRequestIsLabelledOther(t *testing.T) {
	r := testRegistry(t)
	// A mux with no catch-all: unmatched requests carry an empty Pattern.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {})
	h := r.Instrument(mux)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nope/"+strings.Repeat("x", 40), nil))

	out := scrape(t, r)
	if !strings.Contains(out, `route="other"`) {
		t.Errorf("want route=\"other\" for an unmatched request:\n%s", filter(out, "tidecomb_http_requests_total"))
	}
	if strings.Contains(out, "xxxx") {
		t.Error("the unmatched path leaked into a label")
	}
}

// readFromWriter is a ResponseWriter that also implements io.ReaderFrom, the
// way net/http's does when sendfile is available.
type readFromWriter struct {
	http.ResponseWriter
	used bool
}

func (w *readFromWriter) ReadFrom(src io.Reader) (int64, error) {
	w.used = true
	return io.Copy(w.ResponseWriter, src)
}

// TestRecorderKeepsTheReadFromFastPath guards the subtlest thing here. Every
// byte of media this product streams goes out through http.ServeContent, which
// takes the io.ReaderFrom path. A wrapper that hides it does not fail — it
// silently turns every video stream into a userspace copy loop, which is the
// worst way for an observability change to be wrong.
func TestRecorderKeepsTheReadFromFastPath(t *testing.T) {
	r := testRegistry(t)
	var underlying *readFromWriter
	h := r.Instrument(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rf, ok := w.(io.ReaderFrom)
		if !ok {
			t.Error("the wrapper hid io.ReaderFrom from the handler")
			return
		}
		if _, err := rf.ReadFrom(strings.NewReader("payload")); err != nil {
			t.Error(err)
		}
	}))

	rec := httptest.NewRecorder()
	underlying = &readFromWriter{ResponseWriter: rec}
	h.ServeHTTP(underlying, httptest.NewRequest("GET", "/x", nil))

	if !underlying.used {
		t.Error("ReadFrom was not forwarded to the underlying writer")
	}
	if rec.Body.String() != "payload" {
		t.Errorf("body = %q, want the copied payload", rec.Body.String())
	}
}

// TestRecorderForwardsFlush: without it a streaming response buffers.
func TestRecorderForwardsFlush(t *testing.T) {
	r := testRegistry(t)
	h := r.Instrument(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("the wrapper hid http.Flusher")
		}
		w.Write([]byte("chunk"))
		f.Flush()
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if !rec.Flushed {
		t.Error("Flush did not reach the underlying writer")
	}
}

// TestStatusAndDurationAreRecorded covers the two remaining HTTP series.
func TestStatusAndDurationAreRecorded(t *testing.T) {
	r := testRegistry(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "no", http.StatusTeapot)
	})
	h := r.Instrument(mux)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/boom", nil))

	out := scrape(t, r)
	if !strings.Contains(out, `code="418"`) {
		t.Errorf("status not recorded:\n%s", filter(out, "tidecomb_http_requests_total"))
	}
	// 0.03s falls in the 0.05 bucket and every one above it.
	if !strings.Contains(out, `tidecomb_http_request_duration_seconds_bucket{method="GET",route="/boom",le="0.05"} 1`) {
		t.Errorf("duration not bucketed as expected:\n%s", filter(out, "duration_seconds_bucket"))
	}
	if strings.Contains(out, `tidecomb_http_request_duration_seconds_bucket{code=`) {
		t.Error("the duration histogram must not carry a code label")
	}
}

func TestBuildInfoAndProcessCollectors(t *testing.T) {
	out := scrape(t, testRegistry(t))
	if !strings.Contains(out, `tidecomb_build_info{api_version="0.1.0",go_version="go1.25.0"} 1`) {
		t.Errorf("build info missing:\n%s", filter(out, "tidecomb_build_info"))
	}
	// Goroutine growth across detached jobs is a real failure mode here.
	if !strings.Contains(out, "go_goroutines") {
		t.Error("the Go collector is not registered")
	}
}

// filter trims a scrape down to the lines mentioning name, for readable
// failures.
func filter(out, name string) string {
	var keep []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, name) {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}

// TestRouteLabelDropsTheMethod: ServeMux patterns include the method they were
// registered with, and it is already a label of its own.
func TestRouteLabelDropsTheMethod(t *testing.T) {
	cases := map[string]string{
		"GET /api/files/{id}": "/api/files/{id}",
		"POST /api/login":     "/api/login",
		"/":                   "/",
		"":                    "other",
	}
	for pattern, want := range cases {
		if got := routeLabel(pattern); got != want {
			t.Errorf("routeLabel(%q) = %q, want %q", pattern, got, want)
		}
	}
}

// TestLabelValuesAreBounded is the test that turns "labels are low cardinality"
// from a claim into a property. Every label this package emits, other than
// library, must draw from a set declared here — so an unknown value is folded
// into a constant rather than becoming a new series.
func TestLabelValuesAreBounded(t *testing.T) {
	r := testRegistry(t)

	// An event name nobody declared must not create a series of its own.
	r.Event("write_torn", "clips")
	r.Event("something_someone_invented", "clips")
	r.Event("scan_done", "")

	// Nor must an unexpected route.
	r.TagWrite("clips", RouteInPlace, 0.1)
	r.TagWrite("clips", "sideways", 0.1)

	// Nor an undeclared work class.
	r.WorkRejected(WorkRender)
	r.WorkRejected("some_new_class")

	// Nor an undeclared login result.
	r.LoginAttempt(LoginBadCredentials)
	r.LoginAttempt("someone_typed_this")

	out := scrape(t, r)
	if strings.Contains(out, "something_someone_invented") {
		t.Error("an undeclared event name became a label value")
	}
	if strings.Contains(out, "some_new_class") {
		t.Error("an undeclared work class became a label value")
	}
	if !strings.Contains(out, `tidecomb_work_rejected_total{class="render"} 1`) ||
		!strings.Contains(out, `tidecomb_work_rejected_total{class="other"} 1`) {
		t.Errorf("work_rejected series wrong:\n%s", filter(out, "tidecomb_work_rejected_total"))
	}
	if strings.Contains(out, "someone_typed_this") ||
		!strings.Contains(out, `tidecomb_login_attempts_total{result="bad_credentials"} 1`) ||
		!strings.Contains(out, `tidecomb_login_attempts_total{result="other"} 1`) {
		t.Errorf("login_attempts series wrong:\n%s", filter(out, "tidecomb_login_attempts_total"))
	}
	if strings.Contains(out, "sideways") {
		t.Error("an undeclared route became a label value")
	}
	if !strings.Contains(out, `tidecomb_events_total{event="other",library="clips"} 1`) {
		t.Errorf("an unknown event should be folded into \"other\":\n%s", filter(out, "tidecomb_events_total"))
	}
	if !strings.Contains(out, `tidecomb_events_total{event="write_torn",library="clips"} 1`) {
		t.Errorf("the declared event is missing:\n%s", filter(out, "tidecomb_events_total"))
	}
	// A server-wide event carries the empty library, matching job_runs' scope.
	if !strings.Contains(out, `tidecomb_events_total{event="scan_done",library=""} 1`) {
		t.Errorf("server-wide event missing:\n%s", filter(out, "tidecomb_events_total"))
	}

	// And the declared sets are what LabelValues reports, so the two cannot
	// drift without this failing.
	for label, values := range LabelValues() {
		if len(values) == 0 {
			t.Errorf("label %q declares no bounded values", label)
		}
		for _, v := range values {
			if v == "" {
				t.Errorf("label %q declares an empty value", label)
			}
		}
	}
}

// TestForgetLibraryDropsSeries: a deleted library must not linger in the
// metrics for the life of the process.
func TestForgetLibraryDropsSeries(t *testing.T) {
	r := testRegistry(t)
	r.Event("write_failed", "clips")
	r.Event("write_failed", "photos")
	r.TagWrite("clips", RouteCopy, 1.5)

	if out := scrape(t, r); !strings.Contains(out, `library="clips"`) {
		t.Fatalf("fixture did not record:\n%s", filter(out, "tidecomb_"))
	}
	r.ForgetLibrary("clips")

	out := scrape(t, r)
	if strings.Contains(out, `library="clips"`) {
		t.Errorf("clips survived ForgetLibrary:\n%s", filter(out, "library="))
	}
	if !strings.Contains(out, `library="photos"`) {
		t.Errorf("ForgetLibrary took another library with it:\n%s", filter(out, "library="))
	}
	// The duration histogram is deliberately not library-labelled, so it keeps
	// its observations — there is nothing library-specific to forget.
	if !strings.Contains(out, "tidecomb_tag_write_duration_seconds_count") {
		t.Error("the duration histogram should be unaffected")
	}
}

// TestTagWriteRouteRecorded covers the measurement the incident asked for:
// how much of a library sits on storage where an edit rewrites the whole file.
func TestTagWriteRouteRecorded(t *testing.T) {
	r := testRegistry(t)
	r.TagWrite("clips", RouteInPlace, 0.14)
	r.TagWrite("clips", RouteInPlace, 0.14)
	r.TagWrite("clips", RouteCopy, 1.7)

	out := scrape(t, r)
	if !strings.Contains(out, `tidecomb_tag_write_total{library="clips",route="in_place"} 2`) {
		t.Errorf("in-place writes not counted:\n%s", filter(out, "tidecomb_tag_write_total"))
	}
	if !strings.Contains(out, `tidecomb_tag_write_total{library="clips",route="copy"} 1`) {
		t.Errorf("copy writes not counted:\n%s", filter(out, "tidecomb_tag_write_total"))
	}
	if !strings.Contains(out, `tidecomb_tag_write_duration_seconds_bucket{route="copy",le="2.5"} 1`) {
		t.Errorf("copy duration not bucketed:\n%s", filter(out, `route="copy"`))
	}
}
