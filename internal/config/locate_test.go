package config

import "testing"

func TestLibraryForPath(t *testing.T) {
	libs := []Library{
		{ID: "photos", Path: "/media/photos"},
		// Nested inside photos: its own files must be attributed to it,
		// not swallowed by the parent.
		{ID: "raw", Path: "/media/photos/raw"},
		// A sibling whose base is a string prefix of another's. This is
		// the case a strings.HasPrefix test gets wrong.
		{ID: "photos-old", Path: "/media/photos-old"},
		{ID: "noplace", Path: ""},
	}

	tests := []struct {
		name    string
		abs     string
		wantLib string
		wantRel string
		wantOK  bool
	}{
		{"file in a library", "/media/photos/2024/a.jpg", "photos", "2024/a.jpg", true},
		{"nested library wins over its parent", "/media/photos/raw/b.cr2", "raw", "b.cr2", true},
		{"sibling with a shared prefix is not a match for the other",
			"/media/photos-old/c.jpg", "photos-old", "c.jpg", true},
		{"path outside every library", "/elsewhere/d.jpg", "", "", false},
		{"the base directory itself is not a file in the library", "/media/photos", "", "", false},
		{"a parent of a library is not inside it", "/media", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lib, rel, ok := LibraryForPath(libs, tt.abs)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (lib %q rel %q)", ok, tt.wantOK, lib.ID, rel)
			}
			if !ok {
				return
			}
			if lib.ID != tt.wantLib {
				t.Errorf("library = %q, want %q", lib.ID, tt.wantLib)
			}
			if rel != tt.wantRel {
				t.Errorf("rel = %q, want %q", rel, tt.wantRel)
			}
		})
	}
}

// A library with no configured path must never claim a file — filepath.Rel
// against "" produces a relative-looking result that would otherwise match
// everything.
func TestLibraryForPathIgnoresEmptyBase(t *testing.T) {
	if _, _, ok := LibraryForPath([]Library{{ID: "broken"}}, "/media/x.jpg"); ok {
		t.Error("a library with an empty path claimed a file")
	}
}

func TestLibraryForPathNoLibraries(t *testing.T) {
	if _, _, ok := LibraryForPath(nil, "/media/x.jpg"); ok {
		t.Error("want no match against an empty library set")
	}
}
