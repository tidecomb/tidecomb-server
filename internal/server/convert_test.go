package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
	"github.com/tidecomb/tidecomb-server/internal/mtest"
	"github.com/tidecomb/tidecomb-server/internal/photoconvert"
	"github.com/tidecomb/tidecomb-server/internal/trash"
)

// stubEncoder stands in for vips/sips so these tests run on a machine with
// neither installed — which is every machine that is not the maintainer's.
// It writes a marker file, which is all the server layer cares about.
type stubEncoder struct{}

func (stubEncoder) Name() string                      { return "stub" }
func (stubEncoder) Available() bool                   { return true }
func (stubEncoder) Supports(photoconvert.Format) bool { return true }
func (stubEncoder) Convert(_ context.Context, src, dst string, _ photoconvert.Format, _ int) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, append([]byte("converted:"), b...), 0o644)
}

// useStubEncoder substitutes the package-level backend for one test.
func useStubEncoder(t *testing.T) {
	t.Helper()
	prev := photoconvert.Selected
	photoconvert.Selected = func() photoconvert.Backend { return stubEncoder{} }
	t.Cleanup(func() { photoconvert.Selected = prev })
}

// convertServer seeds a mixed library with a RAW photo, a photo already in
// the target format, and a video, returning the server (for the job
// registry), handler, store, base path and the ids by short key.
func convertServer(t *testing.T) (*Server, http.Handler, *db.Store, string, map[string]string) {
	t.Helper()
	useStubEncoder(t)
	s := mtest.Store(t)
	ctx := context.Background()
	libPath := t.TempDir()
	writeAt(t, libPath, "2021/IMG_1.cr2", "raw-bytes")
	writeAt(t, libPath, "2021/IMG_2.jpg", "jpeg-bytes")
	writeAt(t, libPath, "2021/clip.mp4", "video-bytes")

	lib := config.Library{ID: "pics", Name: "Pics", Path: libPath, Type: config.MediaTypeMixed}
	if err := s.CreateLibrary(ctx, &lib); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for key, f := range map[string]db.File{
		"raw":   {Library: "pics", Path: "2021/IMG_1.cr2", Type: "photo", Size: 9, Mtime: 1, LastSeen: 1},
		"jpg":   {Library: "pics", Path: "2021/IMG_2.jpg", Type: "photo", Size: 10, Mtime: 1, LastSeen: 1},
		"video": {Library: "pics", Path: "2021/clip.mp4", Type: "video", Size: 11, Mtime: 1, LastSeen: 1},
	} {
		f.ID = db.NewID()
		if err := s.PutFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		ids[key] = f.ID
	}

	// newServer, not New: these tests reach into the job registry, and it
	// starts no maintenance ticker that could fire a scan underneath them.
	srv, h := newServer(Options{Store: s, Token: "secret", ThumbDir: t.TempDir(),
		Maintenance: MaintenanceOptions{Disabled: true}})
	t.Cleanup(func() { srv.Close() })
	return srv, h, s, libPath, ids
}

func TestConvertSummaryTouchesNothing(t *testing.T) {
	_, h, _, libPath, ids := convertServer(t)

	var sum convertSummaryResp
	decodeInto(t, postJSON(t, h, "/api/files/convert/summary", "secret", map[string]any{
		"selector": map[string]any{"ids": []string{ids["raw"], ids["jpg"], ids["video"]}},
		"format":   "jpeg",
	}), &sum)

	if sum.Planned != 1 || sum.Count != 3 {
		t.Fatalf("summary planned=%d count=%d, want 1/3: %+v", sum.Planned, sum.Count, sum.Items)
	}
	byID := map[string]convertItem{}
	for _, it := range sum.Items {
		byID[it.ID] = it
	}
	if got := byID[ids["raw"]]; got.Status != convPlanned || got.To != "2021/IMG_1.jpg" {
		t.Errorf("raw item = %+v, want planned → 2021/IMG_1.jpg", got)
	}
	// Re-encoding a file that is already in the target format is pure loss.
	if got := byID[ids["jpg"]].Status; got != convAlreadyTarget {
		t.Errorf("jpg status = %q, want %q", got, convAlreadyTarget)
	}
	// Kind, not library type: this mixed library's video is not a photo,
	// and its conversion is the lossless `tidecomb convert`, a different action.
	if got := byID[ids["video"]].Status; got != convNotPhoto {
		t.Errorf("video status = %q, want %q", got, convNotPhoto)
	}
	if _, err := os.Stat(filepath.Join(libPath, "2021", "IMG_1.jpg")); !os.IsNotExist(err) {
		t.Error("summary must not convert anything")
	}
}

// awaitConvert polls the status endpoint until the pass finishes.
func awaitConvert(t *testing.T, h http.Handler) convertJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req := httptest.NewRequest("GET", "/api/files/convert", nil)
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var job convertJob
		decodeInto(t, w, &job)
		if job.State == convStateIdle {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("conversion did not finish: %+v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConvertApplyPreservesRecordID(t *testing.T) {
	_, h, s, libPath, ids := convertServer(t)
	ctx := context.Background()

	w := postJSON(t, h, "/api/files/convert", "secret", map[string]any{
		"selector": map[string]any{"ids": []string{ids["raw"], ids["jpg"]}},
		"format":   "jpeg",
		"quality":  85,
	})
	// Detached: the response is the job, not the outcome.
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var started convertJob
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.State != convStateRunning || started.Total != 1 {
		t.Errorf("started job = %+v, want running with total 1", started)
	}

	job := awaitConvert(t, h)
	if job.Result == nil || job.Result.Converted != 1 || len(job.Result.Failed) != 0 {
		t.Fatalf("result = %+v", job.Result)
	}
	if len(job.Result.Skipped) != 1 || job.Result.Skipped[0].Reason != convAlreadyTarget {
		t.Errorf("skipped = %+v, want the already-jpeg file", job.Result.Skipped)
	}

	if _, err := os.Stat(filepath.Join(libPath, "2021", "IMG_1.jpg")); err != nil {
		t.Errorf("converted file missing: %v", err)
	}
	// The original is retired, not destroyed — this action is lossy, so it
	// stays recoverable until the trash is emptied.
	if _, err := os.Stat(filepath.Join(libPath, trash.Dir, "2021", "IMG_1.cr2")); err != nil {
		t.Errorf("original should be in the trash: %v", err)
	}
	// Same record, new path: collection membership is keyed by id and has
	// no foreign key, so a purge-and-re-add would silently unfile it.
	rel, _, _, err := s.FileIdentity(ctx, ids["raw"])
	if err != nil {
		t.Fatalf("FileIdentity: %v (the id must survive the conversion)", err)
	}
	if rel != "2021/IMG_1.jpg" {
		t.Errorf("stored path = %q, want 2021/IMG_1.jpg", rel)
	}
}

func TestConvertRejectsBadFormat(t *testing.T) {
	_, h, _, _, ids := convertServer(t)
	w := postJSON(t, h, "/api/files/convert", "secret", map[string]any{
		"selector": map[string]any{"ids": []string{ids["raw"]}},
		"format":   "png",
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
	}
}

// A viewer may not rewrite files, and the reason has to say so per file
// rather than failing the whole request — the same shape every other bulk
// action uses.
func TestConvertRequiresWriteAccess(t *testing.T) {
	_, h, _, _, ids := convertServer(t)
	createUser(t, h, `{"username":"viewer1","password":"passphrase1","roles":{"pics":"viewer"}}`)
	viewer := login(t, h, "viewer1", "passphrase1")

	w := jsonReq(t, h, "POST", "/api/files/convert/summary",
		`{"selector":{"ids":["`+ids["raw"]+`"]},"format":"jpeg"}`, viewer)
	var sum convertSummaryResp
	decodeInto(t, w, &sum)
	if sum.Planned != 0 || len(sum.Items) != 1 || sum.Items[0].Status != convNoAccess {
		t.Fatalf("viewer summary = %+v", sum)
	}
}

// A scan must not walk a library while a conversion is rewriting it: the
// walk would index the converted file as new before the pass moves the old
// record onto it, destroying the id.
func TestScanRefusedDuringConvert(t *testing.T) {
	s, h, _, _, _ := convertServer(t)
	if _, ok := s.converts.begin(context.Background(), "jpeg", 85, 1, "stub", []string{"pics"}, jobActor{}); !ok {
		t.Fatal("could not claim the convert slot")
	}
	defer s.converts.finish(&convertResult{}, nil)

	w := postJSON(t, h, "/api/libraries/pics/scan", "secret", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("scan status %d, want 409: %s", w.Code, w.Body.String())
	}
	// An unrelated library is not held up by it.
	if s.converts.runningFor("other") {
		t.Error("a conversion must only block the libraries it touches")
	}
}

// The worker count has to be defensible on hardware nobody has tested it
// on, so it derives from the machine and stays overridable.
func TestConvertWorkerCount(t *testing.T) {
	def := DefaultConvertWorkers()
	if def < 1 || def > 8 {
		t.Errorf("DefaultConvertWorkers() = %d, want 1..8", def)
	}
	// Half the cores, so a conversion pass leaves the machine usable for
	// whatever else it runs.
	if want := max(1, min(runtime.NumCPU()/2, 8)); def != want {
		t.Errorf("DefaultConvertWorkers() = %d, want %d", def, want)
	}
	var s Server
	if got := s.convertWorkerCount(); got != def {
		t.Errorf("unset workers = %d, want the default %d", got, def)
	}
	s.convertWorkers = 3
	if got := s.convertWorkerCount(); got != 3 {
		t.Errorf("explicit workers = %d, want 3", got)
	}
}
