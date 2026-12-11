package server

import (
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/scan"
)

// libraryCounts reads the library's file_count and total_size the way every
// client does: from GET /api/libraries.
func libraryCounts(t *testing.T, h http.Handler) (count, size int64, lastScan *int64) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/libraries", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("libraries: %d %s", w.Code, w.Body)
	}
	var libs []struct {
		ID        string `json:"id"`
		FileCount int64  `json:"file_count"`
		TotalSize int64  `json:"total_size"`
		LastScan  *int64 `json:"last_scan"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &libs); err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if l.ID == "photos" {
			return l.FileCount, l.TotalSize, l.LastScan
		}
	}
	t.Fatal("photos library not listed")
	return
}

// synthJPEG builds a small dated JPEG, distinct per shade, so the commit files
// it under 2026/01 by its own EXIF like a real photo.
func synthJPEG(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 16, 16))
	for i := range img.Pix {
		img.Pix[i] = shade + uint8(i%7)
	}
	p := filepath.Join(t.TempDir(), "x.jpg")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command("exiftool", "-overwrite_original",
		"-DateTimeOriginal=2026:01:15 10:00:00", p).CombinedOutput(); err != nil {
		t.Fatalf("exiftool: %v %s", err, out)
	}
	return mustRead(t, p)
}

// An upload indexes with no scan, so the library's counts must move with
// the commit. A duplicate adds nothing, a delete takes the file back out,
// and a scan afterwards agrees with the incremental numbers. last_scan
// stays a scan-only fact throughout.
func TestLibraryCountsFollowUploadDeleteAndAgreeWithScan(t *testing.T) {
	h, s, _ := uploadServer(t)
	ctx := context.Background()

	if c, b, _ := libraryCounts(t, h); c != 0 || b != 0 {
		t.Fatalf("empty library reports %d files, %d bytes", c, b)
	}

	const n = 3
	var want int64
	for i := 0; i < n; i++ {
		payload := synthJPEG(t, uint8(40*i+10))
		name := []string{"one.jpg", "two.jpg", "three.jpg"}[i]
		if w := upload(t, h, name, payload, ""); w.Code != http.StatusCreated {
			t.Fatalf("commit %d: %d %s", i, w.Code, w.Body)
		}
		want += int64(len(payload))
	}
	c, b, last := libraryCounts(t, h)
	if c != n || b != want {
		t.Fatalf("after %d uploads: %d files, %d bytes; want %d, %d", n, c, b, n, want)
	}
	if last != nil {
		t.Errorf("last_scan = %d after uploads only; it is a scan-only fact", *last)
	}

	// A duplicate is answered 200 and adds nothing.
	dup := synthJPEG(t, 10)
	if w := upload(t, h, "again.jpg", dup, ""); w.Code != http.StatusOK {
		t.Fatalf("duplicate: %d %s", w.Code, w.Body)
	}
	if c2, b2, _ := libraryCounts(t, h); c2 != n || b2 != want {
		t.Errorf("a duplicate moved the counts to %d, %d", c2, b2)
	}

	// Delete one: down by that file.
	id, ok, err := s.FileIDByPath(ctx, "photos", "2026/01/two.jpg")
	if err != nil || !ok {
		t.Fatalf("FileIDByPath: %v %v", ok, err)
	}
	if w := request(t, h, "DELETE", "/api/files/"+id, "secret"); w.Code >= 300 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	want -= int64(len(synthJPEG(t, 50)))
	if c, b, _ := libraryCounts(t, h); c != n-1 || b != want {
		t.Fatalf("after delete: %d files, %d bytes; want %d, %d", c, b, n-1, want)
	}

	// A scan agrees with the incremental numbers.
	lib, err := s.GetLibrary(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(ctx, s, config.Library(*lib)); err != nil {
		t.Fatal(err)
	}
	c, b, last = libraryCounts(t, h)
	if c != n-1 || b != want {
		t.Errorf("after a scan: %d files, %d bytes; want %d, %d", c, b, n-1, want)
	}
	if last == nil {
		t.Error("a scan did not set last_scan")
	}
}
