package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateLibraryValid(t *testing.T) {
	lib := Library{ID: "clips", Name: "Clips", Path: "/media/clips", Type: MediaTypeVideo}
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatal(err)
	}
	if lib.ID != "clips" || lib.Name != "Clips" || lib.Type != MediaTypeVideo {
		t.Errorf("unexpected library: %+v", lib)
	}

	// Name defaults to ID.
	other := Library{ID: "other", Path: "/media/other", Type: MediaTypeVideo}
	if err := ValidateLibrary(&other); err != nil {
		t.Fatal(err)
	}
	if other.Name != "other" {
		t.Errorf("name should default to id, got %q", other.Name)
	}
}

func TestValidateLibraryColumns(t *testing.T) {
	// A valid column set for the type passes.
	lib := Library{ID: "clips", Path: "/media/clips", Type: MediaTypeVideo,
		Columns: []string{"rating", "title", "chapters", "path"}}
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatalf("valid video columns rejected: %v", err)
	}

	// A column not valid for the type is rejected (chapters is video-only).
	bad := Library{ID: "songs", Path: "/media/songs", Type: MediaTypeAudio,
		Columns: []string{"title", "chapters"}}
	if err := ValidateLibrary(&bad); err == nil {
		t.Error("expected audio library with a chapters column to be rejected")
	}

	// An unknown key is rejected.
	unknown := Library{ID: "c", Path: "/media/c", Type: MediaTypeVideo,
		Columns: []string{"nope"}}
	if err := ValidateLibrary(&unknown); err == nil {
		t.Error("expected unknown column key to be rejected")
	}
}

func TestValidateLibraryDefaultSort(t *testing.T) {
	// A sortable column that is also displayed passes. mtime is now a valid
	// column key for every type, so add it explicitly.
	ok := Library{ID: "stage", Path: "/media/stage", Type: MediaTypeMixed,
		Columns:     []string{"thumb", "title", "mtime", "path"},
		DefaultSort: "mtime", DefaultSortDir: "desc"}
	if err := ValidateLibrary(&ok); err != nil {
		t.Fatalf("valid default_sort rejected: %v", err)
	}

	// Empty default_sort is always fine (server default order).
	none := Library{ID: "a", Path: "/media/a", Type: MediaTypeVideo}
	if err := ValidateLibrary(&none); err != nil {
		t.Fatalf("empty default_sort rejected: %v", err)
	}

	// A non-sortable column (duration has no sort key — it lives inside
	// the JSON doc rather than a generated column) is rejected even when
	// displayed.
	notSortable := Library{ID: "b", Path: "/media/b", Type: MediaTypeVideo,
		Columns: []string{"title", "duration", "path"}, DefaultSort: "duration"}
	if err := ValidateLibrary(&notSortable); err == nil {
		t.Error("expected a non-sortable default_sort to be rejected")
	}

	// size is a generated column (like mtime/rating), so it is sortable
	// once displayed.
	sizeOK := Library{ID: "e", Path: "/media/e", Type: MediaTypeVideo,
		Columns: []string{"title", "size", "path"}, DefaultSort: "size"}
	if err := ValidateLibrary(&sizeOK); err != nil {
		t.Errorf("valid size default_sort rejected: %v", err)
	}

	// A sortable column that is NOT displayed is accepted: mtime is not in
	// the video default columns and Columns is empty.
	hidden := Library{ID: "c", Path: "/media/c", Type: MediaTypeVideo,
		DefaultSort: "mtime", DefaultSortDir: "desc"}
	if err := ValidateLibrary(&hidden); err != nil {
		t.Errorf("a default_sort that is not displayed was rejected: %v", err)
	}

	// A column that does not apply to the type is rejected, displayed or not.
	wrongType := Library{ID: "f", Path: "/media/f", Type: MediaTypePhoto,
		DefaultSort: "album"}
	if err := ValidateLibrary(&wrongType); err == nil {
		t.Error("expected a default_sort that does not apply to the type to be rejected")
	}

	// A bad direction is rejected.
	badDir := Library{ID: "d", Path: "/media/d", Type: MediaTypeVideo,
		Columns: []string{"rating", "title", "path"}, DefaultSort: "rating", DefaultSortDir: "up"}
	if err := ValidateLibrary(&badDir); err == nil {
		t.Error("expected an invalid default_sort_dir to be rejected")
	}
}

func TestDefaultColumns(t *testing.T) {
	if got := DefaultColumns(MediaTypeVideo); len(got) == 0 || got[len(got)-1] != "path" {
		t.Errorf("video default columns unexpected: %v", got)
	}
	if got := DefaultColumns(MediaTypeAudio); len(got) < 2 || got[0] != "title" || got[1] != "artist" {
		t.Errorf("audio default columns must lead with title and artist (the iPhone row shows two): %v", got)
	}
	// Photos default to a grid but carry a column set for the list view.
	if got := DefaultColumns(MediaTypePhoto); len(got) == 0 {
		t.Error("photo default columns should be non-empty (list view)")
	}
	// Every default column must be valid for its type.
	for _, tp := range []MediaType{MediaTypeVideo, MediaTypeAudio, MediaTypePhoto, MediaTypeMixed} {
		valid := ValidColumnKeys(tp)
		for _, key := range DefaultColumns(tp) {
			if !valid[key] {
				t.Errorf("default column %q not in ValidColumnKeys(%s)", key, tp)
			}
		}
	}
}

func TestKindsFor(t *testing.T) {
	cases := map[MediaType][]MediaType{
		MediaTypeVideo: {MediaTypeVideo},
		MediaTypePhoto: {MediaTypePhoto},
		MediaTypeAudio: {MediaTypeAudio},
		MediaTypeMixed: {MediaTypeVideo, MediaTypePhoto, MediaTypeAudio},
		"photos":       {MediaTypePhoto}, // aliases normalize
		"music":        {MediaTypeAudio},
		"nonsense":     nil, // unknown types hold nothing at all
		"":             nil,
	}
	for tp, want := range cases {
		got := KindsFor(tp)
		if len(got) != len(want) {
			t.Errorf("KindsFor(%q) = %v, want %v", tp, got, want)
			continue
		}
		for _, k := range want {
			if !HasKind(got, k) {
				t.Errorf("KindsFor(%q) = %v, missing %q", tp, got, k)
			}
		}
	}
}

// A mixed library can hold video, so the MOV conversion option applies to
// it exactly as it does to a video library.
func TestTypeHasVideo(t *testing.T) {
	for _, tp := range []MediaType{MediaTypeVideo, MediaTypeMixed} {
		if !TypeHasVideo(tp) {
			t.Errorf("TypeHasVideo(%s) = false, want true", tp)
		}
	}
	for _, tp := range []MediaType{MediaTypePhoto, MediaTypeAudio, "nonsense"} {
		if TypeHasVideo(tp) {
			t.Errorf("TypeHasVideo(%s) = true, want false", tp)
		}
	}
}

// A mixed library's valid columns are the union over the kinds it holds,
// so anything valid for a single-kind type is valid for mixed too.
func TestValidColumnKeysMixedIsUnion(t *testing.T) {
	mixed := ValidColumnKeys(MediaTypeMixed)
	for _, tp := range []MediaType{MediaTypeVideo, MediaTypePhoto, MediaTypeAudio} {
		for key := range ValidColumnKeys(tp) {
			if !mixed[key] {
				t.Errorf("column %q valid for %s but not for mixed", key, tp)
			}
		}
	}
	// Kind-specific keys are present because some kind supports them...
	for _, key := range []string{"res", "chapters", "sample_rate", "thumb"} {
		if !mixed[key] {
			t.Errorf("mixed should accept %q", key)
		}
	}
	// ...but the union is still bounded by the table.
	if mixed["nonsense"] {
		t.Error("mixed should not accept an unknown column key")
	}
}

func TestValidateLibraryMixed(t *testing.T) {
	lib := Library{ID: "roll", Path: "/tmp/roll", Type: MediaTypeMixed}
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatalf("mixed library rejected: %v", err)
	}
	// Columns from different kinds coexist in one mixed library.
	lib.Columns = []string{"thumb", "res", "sample_rate"}
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatalf("mixed columns rejected: %v", err)
	}
	lib.Columns = nil
	lib.DefaultView = "grid"
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatalf("grid view rejected for mixed: %v", err)
	}
}

func TestValidViewsAndDefault(t *testing.T) {
	// All three views are valid for every media type now; only the
	// per-type default differs.
	cases := []struct {
		t   MediaType
		def string
	}{
		{MediaTypeVideo, "list"},
		{MediaTypeAudio, "list"},
		{MediaTypePhoto, "grid"},
		{MediaTypeMixed, "grid"},
	}
	for _, c := range cases {
		if got := DefaultViewFor(c.t); got != c.def {
			t.Errorf("DefaultViewFor(%s) = %q, want %q", c.t, got, c.def)
		}
		views := ValidViews(c.t)
		if len(views) != 3 {
			t.Errorf("ValidViews(%s) = %v, want all three views", c.t, views)
		}
		for _, want := range []string{"list", "table", "grid"} {
			found := false
			for _, v := range views {
				if v == want {
					found = true
				}
			}
			if !found {
				t.Errorf("ValidViews(%s) = %v, missing %q", c.t, views, want)
			}
		}
	}
}

func TestValidateLibraryDefaultView(t *testing.T) {
	ok := Library{ID: "a", Path: "/media/a", Type: MediaTypeVideo, DefaultView: "grid"}
	if err := ValidateLibrary(&ok); err != nil {
		t.Errorf("valid video default_view rejected: %v", err)
	}
	// table is now a valid view for audio too.
	tableView := Library{ID: "b", Path: "/media/b", Type: MediaTypeAudio, DefaultView: "table"}
	if err := ValidateLibrary(&tableView); err != nil {
		t.Errorf("audio default_view=table rejected: %v", err)
	}
	// but an unrecognized view name still is not.
	bad := Library{ID: "d", Path: "/media/d", Type: MediaTypeAudio, DefaultView: "cards"}
	if err := ValidateLibrary(&bad); err == nil {
		t.Error("expected audio default_view=cards to be rejected")
	}
	// empty falls back to the type default (no error).
	empty := Library{ID: "c", Path: "/media/c", Type: MediaTypePhoto}
	if err := ValidateLibrary(&empty); err != nil {
		t.Errorf("empty default_view rejected: %v", err)
	}
}

func TestValidateLibraryTypeAliases(t *testing.T) {
	cases := []struct {
		in   MediaType
		want MediaType
	}{
		{"photo", MediaTypePhoto},
		{"photos", MediaTypePhoto},
		{"audio", MediaTypeAudio},
		{"music", MediaTypeAudio},
		{"video", MediaTypeVideo},
	}
	for _, tc := range cases {
		lib := Library{ID: "x", Path: "/media/x", Type: tc.in}
		if err := ValidateLibrary(&lib); err != nil {
			t.Fatalf("type %q rejected: %v", tc.in, err)
		}
		if lib.Type != tc.want {
			t.Errorf("type %q normalized to %q, want %q", tc.in, lib.Type, tc.want)
		}
	}
}

func TestValidateLibraryErrors(t *testing.T) {
	long := strings.Repeat("a", MaxIDLen+1)
	cases := []struct {
		name    string
		lib     Library
		wantErr string
	}{
		{"missing id", Library{Path: "/a", Type: MediaTypeVideo}, "id is required"},
		{"bad id", Library{ID: "Bad ID!", Path: "/a", Type: MediaTypeVideo}, "id must be"},
		{"too-long id", Library{ID: long, Path: "/a", Type: MediaTypeVideo}, "at most"},
		{"missing path", Library{ID: "a", Type: MediaTypeVideo}, "path is required"},
		{"relative path", Library{ID: "a", Path: "media/a", Type: MediaTypeVideo}, "must be absolute"},
		{"missing type", Library{ID: "a", Path: "/a"}, "type is required"},
		{"unknown type", Library{ID: "a", Path: "/a", Type: "movie"}, "unknown media type"},
		{"bad structure token", Library{ID: "a", Path: "/a", Type: MediaTypeVideo, Structure: "{genre}/{bogus}"}, "unknown structure token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lib := tc.lib
			err := ValidateLibrary(&lib)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateLibraryStructure(t *testing.T) {
	lib := Library{ID: "clips", Path: "/media/clips", Type: MediaTypeVideo, Structure: "{genre}/{rating}/{artist} - {title}"}
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatalf("valid structure rejected: %v", err)
	}
}

func TestThumbSeekSeconds(t *testing.T) {
	if got := (Library{}).ThumbSeekSeconds(); got != DefaultThumbTimeSeconds {
		t.Errorf("zero-value library: got %v, want the default %v", got, DefaultThumbTimeSeconds)
	}
	if got := (Library{ThumbTime: 12.5}).ThumbSeekSeconds(); got != 12.5 {
		t.Errorf("explicit override: got %v, want 12.5", got)
	}
	// A negative value can't be stored via ValidateLibrary, but the resolver
	// still falls back rather than seeking backwards if one ever landed here.
	if got := (Library{ThumbTime: -1}).ThumbSeekSeconds(); got != DefaultThumbTimeSeconds {
		t.Errorf("negative: got %v, want the default %v", got, DefaultThumbTimeSeconds)
	}
}

func TestHoverPreviewEnabled(t *testing.T) {
	cases := []struct {
		name string
		lib  Library
		want bool
	}{
		{"video, flag on", Library{Type: MediaTypeVideo, HoverPreview: true}, true},
		{"video, flag off", Library{Type: MediaTypeVideo, HoverPreview: false}, false},
		{"mixed, flag on", Library{Type: MediaTypeMixed, HoverPreview: true}, true},
		{"photo, flag on: forced off", Library{Type: MediaTypePhoto, HoverPreview: true}, false},
		{"audio, flag on: forced off", Library{Type: MediaTypeAudio, HoverPreview: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.lib.HoverPreviewEnabled(); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestHoverPreviewResolvers(t *testing.T) {
	if got := (Library{}).HoverPreviewFrameCount(); got != DefaultHoverPreviewFrames {
		t.Errorf("zero-value frames: got %d, want the default %d", got, DefaultHoverPreviewFrames)
	}
	if got := (Library{HoverPreviewFrames: 8}).HoverPreviewFrameCount(); got != 8 {
		t.Errorf("explicit frames: got %d, want 8", got)
	}
	if got := (Library{}).HoverPreviewFrameWidth(); got != DefaultHoverPreviewWidth {
		t.Errorf("zero-value width: got %d, want the default %d", got, DefaultHoverPreviewWidth)
	}
	if got := (Library{HoverPreviewWidth: 640}).HoverPreviewFrameWidth(); got != 640 {
		t.Errorf("explicit width: got %d, want 640", got)
	}
	if got := (Library{}).HoverPreviewInterval(); got != DefaultHoverPreviewIntervalMS*time.Millisecond {
		t.Errorf("zero-value interval: got %v, want the default %dms", got, DefaultHoverPreviewIntervalMS)
	}
	if got := (Library{HoverPreviewIntervalMS: 2000}).HoverPreviewInterval(); got != 2000*time.Millisecond {
		t.Errorf("explicit interval: got %v, want 2s", got)
	}
}

func TestValidateLibraryHoverPreview(t *testing.T) {
	base := Library{ID: "clips", Path: "/media/clips", Type: MediaTypeVideo, HoverPreview: true}

	ok := base
	ok.HoverPreviewFrames, ok.HoverPreviewWidth, ok.HoverPreviewIntervalMS = 8, 480, 2000
	if err := ValidateLibrary(&ok); err != nil {
		t.Fatalf("valid hover preview settings rejected: %v", err)
	}

	zero := base // 0/0/0 means "use the built-in defaults" and must validate
	if err := ValidateLibrary(&zero); err != nil {
		t.Fatalf("zero-value hover preview settings rejected: %v", err)
	}

	tooFewFrames := base
	tooFewFrames.HoverPreviewFrames = MinHoverPreviewFrames - 1
	if err := ValidateLibrary(&tooFewFrames); err == nil {
		t.Error("hover_preview_frames below the minimum should be rejected")
	}
	tooManyFrames := base
	tooManyFrames.HoverPreviewFrames = MaxHoverPreviewFrames + 1
	if err := ValidateLibrary(&tooManyFrames); err == nil {
		t.Error("hover_preview_frames above the maximum should be rejected")
	}
	badWidth := base
	badWidth.HoverPreviewWidth = 300
	if err := ValidateLibrary(&badWidth); err == nil {
		t.Error("hover_preview_width off the allow-list should be rejected")
	}
	tooShortInterval := base
	tooShortInterval.HoverPreviewIntervalMS = MinHoverPreviewIntervalMS - 1
	if err := ValidateLibrary(&tooShortInterval); err == nil {
		t.Error("hover_preview_interval_ms below the minimum should be rejected")
	}
	tooLongInterval := base
	tooLongInterval.HoverPreviewIntervalMS = MaxHoverPreviewIntervalMS + 1
	if err := ValidateLibrary(&tooLongInterval); err == nil {
		t.Error("hover_preview_interval_ms above the maximum should be rejected")
	}
}

func TestValidateLibraryThumbTime(t *testing.T) {
	lib := Library{ID: "clips", Path: "/media/clips", Type: MediaTypeVideo, ThumbTime: 8}
	if err := ValidateLibrary(&lib); err != nil {
		t.Fatalf("valid thumb_time rejected: %v", err)
	}
	neg := Library{ID: "clips", Path: "/media/clips", Type: MediaTypeVideo, ThumbTime: -1}
	if err := ValidateLibrary(&neg); err == nil {
		t.Error("negative thumb_time should be rejected")
	}
	tooBig := Library{ID: "clips", Path: "/media/clips", Type: MediaTypeVideo, ThumbTime: MaxThumbTimeSeconds + 1}
	if err := ValidateLibrary(&tooBig); err == nil {
		t.Error("thumb_time beyond the cap should be rejected")
	}
}

func TestDefaultStructure(t *testing.T) {
	if got := DefaultStructure(MediaTypeAudio); got != `{album_artist}/{album}/{track" - "}{title}` {
		t.Errorf("audio default: %q", got)
	}
	// Photo and mixed libraries organize into a date tree that keeps the
	// file's own name — camera imports are rarely titled.
	for _, ty := range []MediaType{MediaTypePhoto, MediaTypeMixed} {
		if got := DefaultStructure(ty); got != `{year}/{month"/"}{filename}` {
			t.Errorf("%s default: %q", ty, got)
		}
	}
	if got := DefaultStructure("bogus"); got != "" {
		t.Errorf("unknown type default should be empty, got %q", got)
	}
	// A default structure must itself validate.
	for _, ty := range []MediaType{MediaTypeVideo, MediaTypePhoto, MediaTypeAudio, MediaTypeMixed} {
		lib := Library{ID: "x", Path: "/x", Type: ty, Structure: DefaultStructure(ty)}
		if err := ValidateLibrary(&lib); err != nil {
			t.Errorf("default structure for %q rejected: %v", ty, err)
		}
	}
}

func TestCheckPathExists(t *testing.T) {
	dir := t.TempDir()
	if err := CheckPathExists(dir); err != nil {
		t.Errorf("existing dir rejected: %v", err)
	}
	if err := CheckPathExists(filepath.Join(dir, "nope")); err == nil {
		t.Error("missing path should error")
	}
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckPathExists(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("file path should error with not-a-directory, got %v", err)
	}
}

func TestResolveDBPath(t *testing.T) {
	t.Setenv(DBPathEnvVar, "/from/env.db")
	got, err := ResolveDBPath("/from/flag.db")
	if err != nil || got != "/from/flag.db" {
		t.Errorf("flag should win: got %q, %v", got, err)
	}
	got, err = ResolveDBPath("")
	if err != nil || got != "/from/env.db" {
		t.Errorf("env should win over default: got %q, %v", got, err)
	}
	t.Setenv(DBPathEnvVar, "")
	got, err = ResolveDBPath("")
	if err != nil || !strings.HasSuffix(got, filepath.Join("tidecomb", "index.db")) {
		t.Errorf("default path: got %q, %v", got, err)
	}
}

// The default order a library opens in, when it sets none (TC-0142): newest
// first, by capture date for the types whose files carry one and by modified
// time for audio.
func TestDefaultSortFor(t *testing.T) {
	for _, c := range []struct {
		typ      MediaType
		key, dir string
	}{
		{MediaTypeVideo, "date", "desc"},
		{MediaTypePhoto, "date", "desc"},
		{MediaTypeMixed, "date", "desc"},
		{MediaTypeAudio, "mtime", "desc"},
		{"music", "mtime", "desc"}, // an alias normalizes to audio
		{"photos", "date", "desc"}, // and to photo
		{"", "mtime", "desc"},      // an unknown type never gets an unsortable key
	} {
		if key, dir := DefaultSortFor(c.typ); key != c.key || dir != c.dir {
			t.Errorf("%q: %s %s, want %s %s", c.typ, key, dir, c.key, c.dir)
		}
		// Whatever the default is, a library must be allowed to choose it.
		if c.typ != "" && !sortableColumns[c.key] {
			t.Errorf("%q: default key %q is not a sortable column", c.typ, c.key)
		}
	}
}

func TestEffectiveSort(t *testing.T) {
	for _, c := range []struct {
		name     string
		lib      Library
		key, dir string
	}{
		{"unset audio", Library{Type: MediaTypeAudio}, "mtime", "desc"},
		{"unset video", Library{Type: MediaTypeVideo}, "date", "desc"},
		{"own sort, no direction is ascending", Library{Type: MediaTypeVideo, DefaultSort: "title"}, "title", "asc"},
		{"own sort descending", Library{Type: MediaTypeAudio, DefaultSort: "rating", DefaultSortDir: "desc"}, "rating", "desc"},
		{"alphabetical is a choice, not the default", Library{Type: MediaTypePhoto, DefaultSort: "path"}, "path", "asc"},
		{"a direction alone does not change the default", Library{Type: MediaTypeAudio, DefaultSortDir: "asc"}, "mtime", "desc"},
	} {
		if key, dir := c.lib.EffectiveSort(); key != c.key || dir != c.dir {
			t.Errorf("%s: %s %s, want %s %s", c.name, key, dir, c.key, c.dir)
		}
	}
}
