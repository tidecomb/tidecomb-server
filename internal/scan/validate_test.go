package scan

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

// fileRecord loads the indexed record for a library-relative path.
func fileRecord(t *testing.T, s *db.Store, lib config.Library, rel string) db.File {
	t.Helper()
	ctx := context.Background()
	id, ok, err := s.FileIDByPath(ctx, lib.ID, rel)
	if err != nil || !ok {
		t.Fatalf("no record for %s: ok=%v err=%v", rel, ok, err)
	}
	raw, err := s.GetFileDoc(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var f db.File
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	f.ID = id
	return f
}

// TestValidateFilesClassifiesEachFile covers the four outcomes a selection can
// produce, including the two a library's stored stat would miss: a file
// replaced since the last walk (live stat differs from the witness) and one
// whose content changed with its mtime and size both preserved (only the
// signature notices).
func TestValidateFilesClassifiesEachFile(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	writeBytes(t, lib.Path, "whole.mp4", wholeMP4())
	writeBytes(t, lib.Path, "broken.mp4", truncatedMP4(10))
	writeBytes(t, lib.Path, "replaced.mp4", wholeMP4())
	sneaky := writeBytes(t, lib.Path, "sneaky.mp4", wholeMP4())
	settle(t, s, lib)

	// Replaced by a longer file, never walked since: the stored stat still
	// matches the witness, so only the live stat notices.
	writeBytes(t, lib.Path, "replaced.mp4", append(wholeMP4(), mp4Box("free", 16, make([]byte, 8))...))

	// Same size, same mtime, different bytes — the exiftool -P / cp -p case.
	st, err := os.Stat(sneaky)
	if err != nil {
		t.Fatal(err)
	}
	altered := wholeMP4()
	altered[20] = 0x7f
	if err := os.WriteFile(sneaky, altered, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sneaky, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}

	files := []db.File{
		fileRecord(t, s, lib, "whole.mp4"),
		fileRecord(t, s, lib, "broken.mp4"),
		fileRecord(t, s, lib, "replaced.mp4"),
		fileRecord(t, s, lib, "sneaky.mp4"),
	}
	got, err := ValidateFiles(ctx, s, lib, files)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		status  string
		checked bool
		missing int64
	}{
		{ValidateUnchanged, true, 0},
		{ValidateUnchanged, true, 10},
		{ValidateChanged, true, 0},
		{ValidateChanged, true, 0},
	}
	for i, w := range want {
		v := got[i]
		if v.Status != w.status || v.Checked != w.checked || v.Missing != w.missing {
			t.Errorf("%s: got (%s, checked=%v, missing=%d, err=%v), want (%s, %v, %d)",
				v.Path, v.Status, v.Checked, v.Missing, v.Err, w.status, w.checked, w.missing)
		}
	}

	// A changed file is re-indexed: its record now matches disk, so a second
	// validation finds nothing to do.
	again, err := ValidateFiles(ctx, s, lib, []db.File{
		fileRecord(t, s, lib, "replaced.mp4"),
		fileRecord(t, s, lib, "sneaky.mp4"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range again {
		if v.Status != ValidateUnchanged {
			t.Errorf("%s: second pass status %s (err=%v), want unchanged", v.Path, v.Status, v.Err)
		}
	}
}

// TestValidateFilesReportsMissingFile: a file that is gone is a per-file
// failure, never a pass-stopping error — the rest of the selection still
// gets validated.
func TestValidateFilesReportsMissingFile(t *testing.T) {
	s, lib := testSetup(t)
	ctx := context.Background()
	gone := writeBytes(t, lib.Path, "gone.mp4", wholeMP4())
	writeBytes(t, lib.Path, "here.mp4", wholeMP4())
	settle(t, s, lib)
	files := []db.File{fileRecord(t, s, lib, "gone.mp4"), fileRecord(t, s, lib, "here.mp4")}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	got, err := ValidateFiles(ctx, s, lib, files)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Status != ValidateFailed || got[0].Err == nil {
		t.Errorf("gone.mp4 = %+v, want failed with an error", got[0])
	}
	if got[1].Status != ValidateUnchanged {
		t.Errorf("here.mp4 = %+v, want unchanged", got[1])
	}
}
