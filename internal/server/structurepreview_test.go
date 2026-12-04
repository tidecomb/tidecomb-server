package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/layout"
)

func structurePreview(t *testing.T, h http.Handler, template, typ, inbox string) (int, []structureExample) {
	t.Helper()
	q := url.Values{"template": {template}, "type": {typ}}
	if inbox != "" {
		q.Set("inbox_path", inbox)
	}
	w := request(t, h, "GET", "/api/structure/preview?"+q.Encode(), "secret")
	if w.Code != http.StatusOK {
		return w.Code, nil
	}
	var body struct {
		Examples []structureExample `json:"examples"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return w.Code, body.Examples
}

// TestStructurePreview: each type's default layout places its sample files
// where placeRel would, an untagged file goes to the inbox, an empty
// structure sends everything there, and a bad template is refused with the
// validator's message.
func TestStructurePreview(t *testing.T) {
	_, h, _, _ := newTestServer(t)

	cases := []struct {
		typ  config.MediaType
		want []structureExample
	}{
		{config.MediaTypePhoto, []structureExample{
			{"A photo", "2024/07/IMG_1234.jpg", false},
			{"An untagged file", "Inbox/IMG_1234.jpg", true},
		}},
		{config.MediaTypeVideo, []structureExample{
			{"A video", "Comedy/4/Artist - Title.mp4", false},
			{"An untagged file", "Inbox/clip.mp4", true},
		}},
		{config.MediaTypeAudio, []structureExample{
			{"A track", "Artist/Album/1 - Title.m4a", false},
			{"An untagged file", "Inbox/track.m4a", true},
		}},
		{config.MediaTypeMixed, []structureExample{
			{"A photo", "2024/07/IMG_1234.jpg", false},
			// A video has a date too, so the date tree files it like a photo.
			{"A video", "2024/07/clip.mp4", false},
			// 2019 carries no month: {month"/"} drops that level.
			{"A track", "2019/track.m4a", false},
			{"An untagged file", "Inbox/IMG_1234.jpg", true},
		}},
	}
	for _, c := range cases {
		code, got := structurePreview(t, h, config.DefaultStructure(c.typ), string(c.typ), "")
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", c.typ, code)
		}
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %+v, want %+v", c.typ, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s example %d = %+v, want %+v", c.typ, i, got[i], c.want[i])
			}
		}
	}

	// No structure: only the untagged line, and it follows inbox_path.
	code, got := structurePreview(t, h, "", "photo", "To Sort")
	if code != http.StatusOK || len(got) != 1 || got[0].Path != "To Sort/IMG_1234.jpg" || !got[0].ViaInbox {
		t.Errorf("empty structure: status %d, %+v", code, got)
	}

	if code, _ := structurePreview(t, h, "{bogus}/{filename}", "photo", ""); code != http.StatusBadRequest {
		t.Errorf("unknown token: status %d, want 400", code)
	}
	if code, _ := structurePreview(t, h, "{filename}", "nonsense", ""); code != http.StatusBadRequest {
		t.Errorf("unknown type: status %d, want 400", code)
	}
	if code, _ := structurePreview(t, h, "{filename}", "photo", "../out"); code != http.StatusBadRequest {
		t.Errorf("escaping inbox_path: status %d, want 400", code)
	}
	if w := request(t, h, "GET", "/api/structure/preview?type=photo", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: status %d, want 401", w.Code)
	}
}

// TestStructurePresetsValidate keeps the dashboard's Structure presets
// (STRUCTURE_PRESETS in web/src/settings.tsx) valid templates. Update this
// list when that table changes.
func TestStructurePresetsValidate(t *testing.T) {
	for _, tmpl := range []string{
		`{genre}/{rating}/{artist} - {title}`,
		`{year}/{month"/"}{filename}`,
		`{genre}/{filename}`,
		`{year}/{filename}`,
		`{album_artist}/{album}/{track" - "}{title}`,
		`{genre}/{album_artist}/{album}/{track" - "}{title}`,
	} {
		if err := layout.Validate(tmpl); err != nil {
			t.Errorf("preset %q: %v", tmpl, err)
		}
	}
}
