package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type collResp struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Type               string   `json:"type"`
	ItemCount          int      `json:"item_count"`
	IsOwner            bool     `json:"is_owner"`
	Role               string   `json:"role"`
	SyncMaxBitrate     string   `json:"sync_max_bitrate"`
	SyncTranscodeVideo string   `json:"sync_transcode_video"`
	DefaultView        string   `json:"default_view"`
	Columns            []string `json:"columns"`
	VolumeLeveling     bool     `json:"volume_leveling"`

	VolumeLevelingLevel string `json:"volume_leveling_level"`
}

func decodeColl(t *testing.T, w interface{ Bytes() []byte }, into any) {
	t.Helper()
	if err := json.Unmarshal(w.Bytes(), into); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

// clipsFileIDs returns the two seeded video file ids (via the admin search).
func clipsFileIDs(t *testing.T, h http.Handler) []string {
	t.Helper()
	w := adminReq(t, h, "GET", "/api/search?library=clips", "")
	var resp struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(resp.Results))
	for i, r := range resp.Results {
		ids[i] = r.ID
	}
	if len(ids) < 2 {
		t.Fatalf("want 2 seeded files, got %d", len(ids))
	}
	return ids
}

// createColl creates a collection as the given user and returns its id.
func createColl(t *testing.T, h http.Handler, cookie *http.Cookie, body string) string {
	t.Helper()
	w := jsonReq(t, h, "POST", "/api/collections", body, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("create collection: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	return c.ID
}

func TestCollectionCreateValidation(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	createUser(t, h, `{"username":"u2","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")
	u2 := login(t, h, "u2", "passphrase1")

	// Owner creates "Trip".
	w := jsonReq(t, h, "POST", "/api/collections", `{"name":"Trip","type":"video"}`, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if !c.IsOwner || c.Role != "owner" || c.Type != "video" {
		t.Fatalf("owner view wrong: %+v", c)
	}

	// Same owner, duplicate name -> 409.
	if w := jsonReq(t, h, "POST", "/api/collections", `{"name":"Trip","type":"video"}`, u1); w.Code != http.StatusConflict {
		t.Errorf("dup name: got %d, want 409", w.Code)
	}
	// Different owner, same name -> allowed (per-owner uniqueness).
	if w := jsonReq(t, h, "POST", "/api/collections", `{"name":"Trip","type":"video"}`, u2); w.Code != http.StatusOK {
		t.Errorf("second owner same name: got %d, want 200 (%s)", w.Code, w.Body)
	}
	// Bad type / empty name -> 400.
	if w := jsonReq(t, h, "POST", "/api/collections", `{"name":"X","type":"bogus"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("bad type: got %d, want 400", w.Code)
	}
	if w := jsonReq(t, h, "POST", "/api/collections", `{"name":"  ","type":"video"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("empty name: got %d, want 400", w.Code)
	}
	// A media-type alias is accepted and canonicalized.
	if w := jsonReq(t, h, "POST", "/api/collections", `{"name":"Tunes","type":"music"}`, u1); w.Code != http.StatusOK {
		t.Errorf("alias type: got %d, want 200 (%s)", w.Code, w.Body)
	} else {
		var ac collResp
		decodeColl(t, w.Body, &ac)
		if ac.Type != "audio" {
			t.Errorf("alias not canonicalized: %q", ac.Type)
		}
	}
}

// TestCollectionSyncMaxBitrate covers the cap's three rules: it is a closed
// enum, it is audio/mixed-only, and empty always means "no cap" regardless of
// type — both at creation and via PATCH, since the two paths share the
// same validator.
func TestCollectionSyncMaxBitrate(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")

	// Create: an unknown value is rejected outright, before the type gate
	// even applies.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Bad","type":"audio","sync_max_bitrate":"144k"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("unknown bitrate: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: a valid value on a non-audio type is rejected.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Clips","type":"video","sync_max_bitrate":"128k"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("valid bitrate on video: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: empty is always fine, even on a type that could never set it.
	video := createColl(t, h, u1, `{"name":"Clips","type":"video"}`)
	// Create: a mixed collection can hold audio, so it may carry a cap.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Everything","type":"mixed","sync_max_bitrate":"160k"}`, u1); w.Code != http.StatusOK {
		t.Errorf("valid bitrate on mixed: got %d, want 200 (%s)", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Snaps","type":"photo","sync_max_bitrate":"128k"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("valid bitrate on photo: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: a valid value on an audio collection is accepted and echoed
	// back.
	w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Party Mix","type":"audio","sync_max_bitrate":"128k"}`, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create with cap: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if c.SyncMaxBitrate != "128k" {
		t.Fatalf("create did not persist the cap: %+v", c)
	}

	// PATCH: setting a cap on the video collection is still rejected —
	// the gate is the collection's own (immutable) type, not a value in
	// the request.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"sync_max_bitrate":"96k"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("PATCH cap onto video: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// PATCH: changing the cap on the audio collection works, and clearing
	// it (empty string) turns it back off rather than being rejected as
	// an unknown value.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+c.ID, `{"sync_max_bitrate":"192k"}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH raise cap: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if got.SyncMaxBitrate != "192k" {
			t.Fatalf("PATCH did not persist the raised cap: %+v", got)
		}
	}
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+c.ID, `{"sync_max_bitrate":""}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH clear cap: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if got.SyncMaxBitrate != "" {
			t.Fatalf("PATCH did not clear the cap: %+v", got)
		}
	}
}

// TestCollectionSyncTranscodeVideo covers sync_transcode_video's three
// rules: it is a closed enum, it is video/mixed-only, and empty always
// means "the default" regardless of type — both at creation and via PATCH,
// since the two paths share the same validator. Mirrors
// TestCollectionSyncMaxBitrate.
func TestCollectionSyncTranscodeVideo(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")

	// Create: an unknown value is rejected outright, before the type gate
	// even applies.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Bad","type":"video","sync_transcode_video":"reencode"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("unknown mode: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: a valid value on a non-video, non-mixed type is rejected.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Tunes","type":"audio","sync_transcode_video":"skip"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("valid mode on audio: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: empty is always fine, even on a type that could never set it.
	audio := createColl(t, h, u1, `{"name":"Tunes","type":"audio"}`)
	// Create: a valid value on a video collection is accepted and echoed
	// back.
	w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Clips","type":"video","sync_transcode_video":"skip"}`, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create with mode: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if c.SyncTranscodeVideo != "skip" {
		t.Fatalf("create did not persist the mode: %+v", c)
	}
	// Create: "mixed" accepts it too.
	w = jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Everything","type":"mixed","sync_transcode_video":"original"}`, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create on mixed: %d %s", w.Code, w.Body)
	}

	// PATCH: setting a mode on the audio collection is still rejected — the
	// gate is the collection's own (immutable) type, not a value in the
	// request.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+audio, `{"sync_transcode_video":"skip"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("PATCH mode onto audio: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// PATCH: changing the mode on the video collection works, and clearing
	// it (empty string) turns it back to the default rather than being
	// rejected as an unknown value.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+c.ID, `{"sync_transcode_video":"original"}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH change mode: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if got.SyncTranscodeVideo != "original" {
			t.Fatalf("PATCH did not persist the changed mode: %+v", got)
		}
	}
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+c.ID, `{"sync_transcode_video":""}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH clear mode: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if got.SyncTranscodeVideo != "" {
			t.Fatalf("PATCH did not clear the mode: %+v", got)
		}
	}
}

// TestCollectionVolumeLeveling: on by default for an audio collection, off
// when asked at creation or later, and never on for another type.
func TestCollectionVolumeLeveling(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")
	send := func(method, path, body string, code int) collResp {
		t.Helper()
		w := jsonReq(t, h, method, path, body, u1)
		if w.Code != code {
			t.Fatalf("%s %s: got %d, want %d (%s)", method, body, w.Code, code, w.Body)
		}
		var c collResp
		if code == http.StatusOK {
			decodeColl(t, w.Body, &c)
		}
		return c
	}
	const colls = "/api/collections"
	c := send("POST", colls, `{"name":"Tunes","type":"audio"}`, 200)
	if !c.VolumeLeveling {
		t.Error("a new audio collection must have it on")
	}
	if c := send("POST", colls, `{"name":"Quiet","type":"audio","volume_leveling":false}`, 200); c.VolumeLeveling {
		t.Error("creation ignored false")
	}
	if c := send("PATCH", colls+"/"+c.ID, `{"volume_leveling":false}`, 200); c.VolumeLeveling {
		t.Error("PATCH ignored false")
	}
	if c := send("PATCH", colls+"/"+c.ID, `{"description":"x"}`, 200); c.VolumeLeveling {
		t.Error("an unrelated PATCH turned it back on")
	}
	if c := send("PATCH", colls+"/"+c.ID, `{"volume_leveling":true}`, 200); !c.VolumeLeveling {
		t.Error("PATCH ignored true")
	}
	for _, typ := range []string{"video", "photo", "mixed"} {
		send("POST", colls, `{"name":"Bad","type":"`+typ+`","volume_leveling":true}`, 400)
		c := send("POST", colls, `{"name":"`+typ+`","type":"`+typ+`"}`, 200)
		if c.VolumeLeveling {
			t.Errorf("%s collection has it on", typ)
		}
		send("PATCH", colls+"/"+c.ID, `{"volume_leveling":true}`, 400)
		send("PATCH", colls+"/"+c.ID, `{"volume_leveling":false}`, 200)
	}
}

// TestCollectionVolumeLevelingLevel: the level and the older boolean always
// agree, either can be written, and the boolean never lowers "stronger".
func TestCollectionVolumeLevelingLevel(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")
	const colls = "/api/collections"
	// send checks the answer's level, and that the boolean agrees with it;
	// an empty level expects a 400.
	send := func(method, path, body, level string) collResp {
		t.Helper()
		w := jsonReq(t, h, method, path, body, u1)
		var c collResp
		if level == "" {
			if w.Code != http.StatusBadRequest {
				t.Errorf("%s %s: got %d, want 400", method, body, w.Code)
			}
			return c
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: got %d (%s)", method, body, w.Code, w.Body)
		}
		decodeColl(t, w.Body, &c)
		if c.VolumeLevelingLevel != level || c.VolumeLeveling != (level != "off") {
			t.Errorf("%s %s: level %q and boolean %v, want %q", method, body, c.VolumeLevelingLevel, c.VolumeLeveling, level)
		}
		return c
	}

	for _, tc := range []struct{ name, fields, level string }{
		{"default", ``, "normal"},
		{"false", `,"volume_leveling":false`, "off"},
		{"true", `,"volume_leveling":true`, "normal"},
		{"off", `,"volume_leveling_level":"off"`, "off"},
		{"normal", `,"volume_leveling_level":"normal"`, "normal"},
		{"stronger", `,"volume_leveling_level":"stronger"`, "stronger"},
		{"both", `,"volume_leveling":true,"volume_leveling_level":"stronger"`, "stronger"},
		{"unknown", `,"volume_leveling_level":"loud"`, ""},
		{"empty", `,"volume_leveling_level":""`, ""},
		{"disagree", `,"volume_leveling":false,"volume_leveling_level":"normal"`, ""},
	} {
		send("POST", colls, `{"name":"`+tc.name+`","type":"audio"`+tc.fields+`}`, tc.level)
	}

	path := colls + "/" + send("POST", colls, `{"name":"Tunes","type":"audio"}`, "normal").ID
	// In order: each step starts from the level the one before left.
	for _, tc := range []struct{ body, level string }{
		{`{"volume_leveling_level":"stronger"}`, "stronger"},
		{`{"description":"x"}`, "stronger"},
		{`{"volume_leveling":true}`, "stronger"},
		{`{"volume_leveling_level":"loud"}`, ""},
		{`{"volume_leveling":false,"volume_leveling_level":"stronger"}`, ""},
		{`{"volume_leveling":true,"volume_leveling_level":"off"}`, ""},
		{`{"description":"y"}`, "stronger"},
		{`{"volume_leveling":false}`, "off"},
		{`{"volume_leveling":true}`, "normal"},
		{`{"volume_leveling":false,"volume_leveling_level":"off"}`, "off"},
		{`{"volume_leveling":true,"volume_leveling_level":"stronger"}`, "stronger"},
		{`{"volume_leveling_level":"normal"}`, "normal"},
	} {
		send("PATCH", path, tc.body, tc.level)
	}
	send("GET", path, "", "normal")

	for _, typ := range []string{"video", "photo", "mixed"} {
		for _, level := range []string{"normal", "stronger"} {
			send("POST", colls, `{"name":"Bad","type":"`+typ+`","volume_leveling_level":"`+level+`"}`, "")
		}
		path := colls + "/" + send("POST", colls, `{"name":"`+typ+`","type":"`+typ+`"}`, "off").ID
		send("PATCH", path, `{"volume_leveling_level":"stronger"}`, "")
		send("PATCH", path, `{"volume_leveling_level":"off"}`, "off")
	}
}

// TestCollectionDefaultView covers default_view's rules: it is a closed
// enum validated against config.ValidViews for the collection's own type,
// and empty always means "the type default" regardless of type — both at
// creation and via PATCH, since the two paths share the same validator.
// Unlike sync_max_bitrate and sync_transcode_video, every collection type
// accepts all three views today (config.ValidViews returns three entries
// for each), so there is no type this is rejected on the way there is for
// those two — only an unrecognized view name is rejected. Mirrors
// TestCollectionSyncTranscodeVideo.
func TestCollectionDefaultView(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")

	// Create: an unknown value is rejected.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Bad","type":"video","default_view":"cards"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("unknown view: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: empty is always fine.
	video := createColl(t, h, u1, `{"name":"Clips","type":"video"}`)
	// Create: a valid value is accepted and echoed back, regardless of type
	// — including "table" on audio, and "list" on a photo collection, both
	// of which an older audio-is-list-only or thumb-gated view set would
	// have rejected.
	w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Party Mix","type":"audio","default_view":"table"}`, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create with view: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if c.DefaultView != "table" {
		t.Fatalf("create did not persist the view: %+v", c)
	}
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Snaps","type":"photo","default_view":"list"}`, u1); w.Code != http.StatusOK {
		t.Errorf("list view on photo: got %d, want 200 (%s)", w.Code, w.Body)
	}

	// PATCH: changing the view on the video collection works, and clearing
	// it (empty string) turns it back to the type default rather than being
	// rejected as an unknown value.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"default_view":"table"}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH set view: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if got.DefaultView != "table" {
			t.Fatalf("PATCH did not persist the view: %+v", got)
		}
	}
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"default_view":""}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH clear view: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if got.DefaultView != "" {
			t.Fatalf("PATCH did not clear the view: %+v", got)
		}
	}
	// PATCH: an unknown value is still rejected.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"default_view":"cards"}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("PATCH unknown view: got %d, want 400 (%s)", w.Code, w.Body)
	}
}

// TestCollectionColumns covers columns' rules: every key must be one of
// config.ValidColumnKeys for the collection's own type, an empty selection
// is always valid (falls back to the per-type default), and both create
// and PATCH share the same validator. Mirrors TestCollectionDefaultView,
// with one difference the plan calls out: unlike default_view, a key can
// be valid for one type and invalid for another ("res" is video-only), so
// that case gets its own check.
func TestCollectionColumns(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")

	// Create: an unknown key is rejected.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Bad","type":"video","columns":["bogus"]}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("unknown column: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: a key valid for one type but not another is rejected — "res"
	// (video resolution) has no meaning for an audio file.
	if w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"BadType","type":"audio","columns":["res"]}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("res on audio: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Create: empty is always fine.
	video := createColl(t, h, u1, `{"name":"Clips","type":"video"}`)
	// Create: a valid selection is accepted, persisted and echoed back in
	// order.
	w := jsonReq(t, h, "POST", "/api/collections",
		`{"name":"Party Mix","type":"audio","columns":["title","artist","sample_rate"]}`, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create with columns: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if want := []string{"title", "artist", "sample_rate"}; !slices.Equal(c.Columns, want) {
		t.Fatalf("create did not persist columns in order: got %+v, want %v", c.Columns, want)
	}

	// PATCH: changing the selection on the video collection works, and
	// clearing it (empty array) turns it back to the per-type default
	// rather than being rejected as empty.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"columns":["rating","title","res"]}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH set columns: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if want := []string{"rating", "title", "res"}; !slices.Equal(got.Columns, want) {
			t.Fatalf("PATCH did not persist columns: got %+v, want %v", got.Columns, want)
		}
	}
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"columns":[]}`, u1); w.Code != http.StatusOK {
		t.Fatalf("PATCH clear columns: %d %s", w.Code, w.Body)
	} else {
		var got collResp
		decodeColl(t, w.Body, &got)
		if len(got.Columns) != 0 {
			t.Fatalf("PATCH did not clear columns: got %+v", got.Columns)
		}
	}
	// PATCH: an unknown key is still rejected.
	if w := jsonReq(t, h, "PATCH", "/api/collections/"+video, `{"columns":["bogus"]}`, u1); w.Code != http.StatusBadRequest {
		t.Errorf("PATCH unknown column: got %d, want 400 (%s)", w.Code, w.Body)
	}
}

func TestCollectionSharingAndRoles(t *testing.T) {
	h, _, _ := testServer(t)
	ownerID := createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	vID := createUser(t, h, `{"username":"vgrant","password":"passphrase1"}`)
	aID := createUser(t, h, `{"username":"agrant","password":"passphrase1","roles":{"clips":"viewer"}}`)
	createUser(t, h, `{"username":"stranger","password":"passphrase1"}`)
	_ = ownerID

	owner := login(t, h, "owner", "passphrase1")
	vgrant := login(t, h, "vgrant", "passphrase1")
	agrant := login(t, h, "agrant", "passphrase1")
	stranger := login(t, h, "stranger", "passphrase1")

	id := createColl(t, h, owner, `{"name":"Shared","type":"video"}`)
	path := "/api/collections/" + id

	// Stranger: no access -> 404 (not 403, to avoid existence leak).
	if w := jsonReq(t, h, "GET", path, "", stranger); w.Code != http.StatusNotFound {
		t.Errorf("stranger get: got %d, want 404", w.Code)
	}
	if w := jsonReq(t, h, "PATCH", path, `{"name":"x"}`, stranger); w.Code != http.StatusNotFound {
		t.Errorf("stranger patch: got %d, want 404", w.Code)
	}

	// Grant vgrant viewer.
	if w := jsonReq(t, h, "PUT", path+"/shares/"+vID, `{"role":"viewer"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share viewer: %d %s", w.Code, w.Body)
	}
	// Viewer can read but not edit, and cannot manage membership.
	if w := jsonReq(t, h, "GET", path, "", vgrant); w.Code != http.StatusOK {
		t.Errorf("viewer get: got %d, want 200", w.Code)
	} else {
		var c collResp
		decodeColl(t, w.Body, &c)
		if c.Role != "viewer" || c.IsOwner {
			t.Errorf("viewer view wrong: %+v", c)
		}
	}
	if w := jsonReq(t, h, "PATCH", path, `{"name":"nope"}`, vgrant); w.Code != http.StatusForbidden {
		t.Errorf("viewer patch: got %d, want 403", w.Code)
	}
	if w := jsonReq(t, h, "POST", path+"/items", `{"file_ids":["x"]}`, vgrant); w.Code != http.StatusForbidden {
		t.Errorf("viewer add: got %d, want 403", w.Code)
	}

	// Grant agrant admin: can edit + manage items, but not delete or reshare.
	if w := jsonReq(t, h, "PUT", path+"/shares/"+aID, `{"role":"admin"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share admin: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "PATCH", path, `{"name":"Shared Trip"}`, agrant); w.Code != http.StatusOK {
		t.Errorf("admin-grantee patch: got %d, want 200 (%s)", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "DELETE", path, "", agrant); w.Code != http.StatusForbidden {
		t.Errorf("admin-grantee delete: got %d, want 403 (owner-only)", w.Code)
	}
	if w := jsonReq(t, h, "PUT", path+"/shares/"+vID, `{"role":"admin"}`, agrant); w.Code != http.StatusForbidden {
		t.Errorf("admin-grantee reshare: got %d, want 403 (owner-only)", w.Code)
	}

	// Share validation (owner acting).
	if w := jsonReq(t, h, "PUT", path+"/shares/"+vID, `{"role":"bogus"}`, owner); w.Code != http.StatusBadRequest {
		t.Errorf("bad role: got %d, want 400", w.Code)
	}
	if w := jsonReq(t, h, "PUT", path+"/shares/"+ownerID, `{"role":"admin"}`, owner); w.Code != http.StatusBadRequest {
		t.Errorf("share to owner: got %d, want 400", w.Code)
	}
	if w := jsonReq(t, h, "PUT", path+"/shares/nosuchuser", `{"role":"admin"}`, owner); w.Code != http.StatusNotFound {
		t.Errorf("share to unknown user: got %d, want 404", w.Code)
	}

	// A global admin (API token) can delete even though it isn't the owner.
	if w := adminReq(t, h, "DELETE", path, ""); w.Code != http.StatusOK {
		t.Errorf("admin delete: got %d, want 200 (%s)", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "GET", path, "", owner); w.Code != http.StatusNotFound {
		t.Errorf("get after delete: got %d, want 404", w.Code)
	}
}

func TestCollectionItemsAPI(t *testing.T) {
	h, _, _ := testServer(t)
	ids := clipsFileIDs(t, h) // two video files
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	vID := createUser(t, h, `{"username":"vgrant","password":"passphrase1"}`) // no library access
	owner := login(t, h, "owner", "passphrase1")
	vgrant := login(t, h, "vgrant", "passphrase1")

	vid := createColl(t, h, owner, `{"name":"Clips","type":"video"}`)
	aud := createColl(t, h, owner, `{"name":"Songs","type":"audio"}`)
	vpath := "/api/collections/" + vid

	// Type mismatch: a video file cannot go in an audio collection.
	if w := jsonReq(t, h, "POST", "/api/collections/"+aud+"/items",
		`{"file_ids":["`+ids[0]+`"]}`, owner); w.Code != http.StatusBadRequest {
		t.Errorf("type mismatch: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// Unknown file id -> 400.
	if w := jsonReq(t, h, "POST", vpath+"/items", `{"file_ids":["deadbeef"]}`, owner); w.Code != http.StatusBadRequest {
		t.Errorf("unknown file: got %d, want 400", w.Code)
	}
	// Empty body -> 400.
	if w := jsonReq(t, h, "POST", vpath+"/items", `{"file_ids":[]}`, owner); w.Code != http.StatusBadRequest {
		t.Errorf("empty add: got %d, want 400", w.Code)
	}

	// Add both video files.
	w := jsonReq(t, h, "POST", vpath+"/items", `{"file_ids":["`+ids[0]+`","`+ids[1]+`"]}`, owner)
	if w.Code != http.StatusOK {
		t.Fatalf("add items: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if c.ItemCount != 2 {
		t.Errorf("item_count after add: %d, want 2", c.ItemCount)
	}

	// List returns both, in order ids[0], ids[1].
	itemsPath := vpath + "/items"
	assertOrder := func(cookie *http.Cookie, want []string) {
		t.Helper()
		w := jsonReq(t, h, "GET", itemsPath, "", cookie)
		if w.Code != http.StatusOK {
			t.Fatalf("list items: %d %s", w.Code, w.Body)
		}
		var resp struct {
			Results []struct {
				ID string `json:"id"`
			} `json:"results"`
		}
		decodeColl(t, w.Body, &resp)
		got := make([]string, len(resp.Results))
		for i, r := range resp.Results {
			got[i] = r.ID
		}
		if len(got) != len(want) {
			t.Fatalf("items: got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("item order: got %v, want %v", got, want)
			}
		}
	}
	assertOrder(owner, []string{ids[0], ids[1]})

	// Reorder.
	if w := jsonReq(t, h, "PATCH", itemsPath, `{"order":["`+ids[1]+`","`+ids[0]+`"]}`, owner); w.Code != http.StatusOK {
		t.Fatalf("reorder: %d %s", w.Code, w.Body)
	}
	assertOrder(owner, []string{ids[1], ids[0]})

	// Share with a user lacking library access: they see the collection but
	// its items are filtered out by canRead.
	if w := jsonReq(t, h, "PUT", vpath+"/shares/"+vID, `{"role":"viewer"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	assertOrder(vgrant, []string{}) // no readable items

	// Remove one.
	if w := jsonReq(t, h, "DELETE", itemsPath+"/"+ids[0], "", owner); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	assertOrder(owner, []string{ids[1]})
}

// TestStaticCollectionRespectsLibraryAccess is the static-membership half of
// TestDynamicCollectionRespectsLibraryAccess (dynamiccollections_test.go):
// collInfo's item_count/total_size must agree with what GET .../items
// actually shows a viewer, not with what collection_items unconditionally
// contains. Before stage 5's fix this held for a dynamic collection (access
// control was folded into its query) but not a static one (collInfo called
// the unfiltered CountCollectionItems directly).
func TestStaticCollectionRespectsLibraryAccess(t *testing.T) {
	h, _, _ := testServer(t)
	ids := clipsFileIDs(t, h)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	strangerID := createUser(t, h, `{"username":"stranger","password":"passphrase1"}`) // no library access
	owner := login(t, h, "owner", "passphrase1")
	stranger := login(t, h, "stranger", "passphrase1")

	id := createColl(t, h, owner, `{"name":"Clips","type":"video"}`)
	if w := jsonReq(t, h, "POST", "/api/collections/"+id+"/items",
		`{"file_ids":["`+ids[0]+`","`+ids[1]+`"]}`, owner); w.Code != http.StatusOK {
		t.Fatalf("add items: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "PUT", "/api/collections/"+id+"/shares/"+strangerID,
		`{"role":"viewer"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}

	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", owner).Body); len(ids) != 2 {
		t.Errorf("owner sees %v, want 2 files", ids)
	}
	if ids := resultIDs(t, jsonReq(t, h, "GET", "/api/collections/"+id+"/items", "", stranger).Body); len(ids) != 0 {
		t.Errorf("stranger with no library access sees %v, want none", ids)
	}
	var c collResp
	decodeColl(t, jsonReq(t, h, "GET", "/api/collections/"+id, "", stranger).Body, &c)
	if c.ItemCount != 0 {
		t.Errorf("stranger's item_count = %d, want 0 — the count must match the rows", c.ItemCount)
	}
	// The owner still sees the real count on the same endpoint.
	decodeColl(t, jsonReq(t, h, "GET", "/api/collections/"+id, "", owner).Body, &c)
	if c.ItemCount != 2 {
		t.Errorf("owner's item_count = %d, want 2", c.ItemCount)
	}
}

// TestCollectionsListStatsOptIn covers the management page's reason for
// existing: the plain list stays cheap (no size, no kinds) unless asked,
// and with_size=1&with_kinds=1 gives live, correct numbers for both a
// static and a dynamic collection in the same response.
func TestCollectionsListStatsOptIn(t *testing.T) {
	h, _, _ := testServer(t)
	ids := clipsFileIDs(t, h)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	stat := createColl(t, h, owner, `{"name":"Static","type":"video"}`)
	if w := jsonReq(t, h, "POST", "/api/collections/"+stat+"/items",
		`{"file_ids":["`+ids[0]+`","`+ids[1]+`"]}`, owner); w.Code != http.StatusOK {
		t.Fatalf("add items: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "POST", "/api/collections",
		dynBody("Five star", "video", `{"min_rating":"5"}`), owner); w.Code != http.StatusOK {
		t.Fatalf("create dynamic: %d %s", w.Code, w.Body)
	}

	type row struct {
		Name      string           `json:"name"`
		ItemCount int              `json:"item_count"`
		TotalSize int64            `json:"total_size"`
		Kinds     map[string]int64 `json:"kinds"`
	}
	byName := func(w interface{ Bytes() []byte }) map[string]row {
		var rows []row
		if err := json.Unmarshal(w.Bytes(), &rows); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out := make(map[string]row, len(rows))
		for _, r := range rows {
			out[r.Name] = r
		}
		return out
	}

	// Plain list: cheap, no kinds, and the static collection's size is
	// intentionally not asked for (this is the case the plan's own note
	// warns against reporting as a lying "0 B" — the client must not ask
	// and then render TotalSize as if it were real).
	plain := byName(jsonReq(t, h, "GET", "/api/collections", "", owner).Body)
	if plain["Static"].Kinds != nil || plain["Five star"].Kinds != nil {
		t.Errorf("plain list leaked kinds: %+v", plain)
	}

	full := byName(jsonReq(t, h, "GET", "/api/collections?with_size=1&with_kinds=1", "", owner).Body)
	st := full["Static"]
	if st.ItemCount != 2 || st.TotalSize == 0 || st.Kinds["video"] != 2 {
		t.Errorf("static with stats: %+v", st)
	}
	dyn := full["Five star"]
	if dyn.ItemCount != 1 || dyn.TotalSize == 0 || dyn.Kinds["video"] != 1 {
		t.Errorf("dynamic with stats: %+v", dyn)
	}
}

// A mixed collection accepts every kind, so a camera roll's stills and clips
// live in one collection — while a single-kind collection keeps rejecting a
// foreign kind. Both behaviours come from the same config.KindsFor check.
func TestMixedCollectionAcceptsEveryKind(t *testing.T) {
	h, photoID, videoID := mixedServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"roll":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	roll := createColl(t, h, owner, `{"name":"Camera Roll","type":"mixed"}`)

	// The still and the clip go in together, in one request.
	w := jsonReq(t, h, "POST", "/api/collections/"+roll+"/items",
		`{"file_ids":["`+photoID+`","`+videoID+`"]}`, owner)
	if w.Code != http.StatusOK {
		t.Fatalf("add mixed items: %d %s", w.Code, w.Body)
	}
	var c collResp
	decodeColl(t, w.Body, &c)
	if c.Type != "mixed" {
		t.Errorf("type: got %q, want mixed", c.Type)
	}
	if c.ItemCount != 2 {
		t.Errorf("item_count: got %d, want 2", c.ItemCount)
	}

	// The regression that matters: narrowing still bites. A photo must not
	// slip into a video collection just because mixed ones now exist.
	vid := createColl(t, h, owner, `{"name":"Clips only","type":"video"}`)
	if w := jsonReq(t, h, "POST", "/api/collections/"+vid+"/items",
		`{"file_ids":["`+photoID+`"]}`, owner); w.Code != http.StatusBadRequest {
		t.Errorf("photo into video collection: got %d, want 400 (%s)", w.Code, w.Body)
	}
	// ...and the video still goes in.
	if w := jsonReq(t, h, "POST", "/api/collections/"+vid+"/items",
		`{"file_ids":["`+videoID+`"]}`, owner); w.Code != http.StatusOK {
		t.Errorf("video into video collection: got %d, want 200 (%s)", w.Code, w.Body)
	}
}

// An add is all-or-nothing: one foreign kind rejects the whole batch, so a
// half-populated collection can never result from a partially valid request.
func TestSingleKindCollectionRejectsWholeBatch(t *testing.T) {
	h, photoID, videoID := mixedServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"roll":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	vid := createColl(t, h, owner, `{"name":"Clips","type":"video"}`)
	w := jsonReq(t, h, "POST", "/api/collections/"+vid+"/items",
		`{"file_ids":["`+videoID+`","`+photoID+`"]}`, owner)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("mixed batch into video collection: got %d, want 400", w.Code)
	}
	// The valid file must not have been written either.
	if w := jsonReq(t, h, "GET", "/api/collections/"+vid+"/items", "", owner); w.Code == http.StatusOK {
		var resp struct {
			Results []struct{ ID string } `json:"results"`
		}
		decodeColl(t, w.Body, &resp)
		if len(resp.Results) != 0 {
			t.Errorf("partial write: %d items landed, want 0", len(resp.Results))
		}
	}
}

// "mixed" is a collection type but never a file kind, so it must not leak
// into the kinds a file can claim.
func TestCollectionTypeRejectsUnknown(t *testing.T) {
	h, _, _ := mixedServer(t)
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"roll":"admin"}}`)
	owner := login(t, h, "owner", "passphrase1")

	for _, typ := range []string{"nonsense", "", "camera-roll"} {
		if w := jsonReq(t, h, "POST", "/api/collections",
			`{"name":"X","type":"`+typ+`"}`, owner); w.Code != http.StatusBadRequest {
			t.Errorf("type %q: got %d, want 400", typ, w.Code)
		}
	}
	// The aliases the server accepts everywhere else still work.
	for _, typ := range []string{"photos", "music"} {
		if w := jsonReq(t, h, "POST", "/api/collections",
			`{"name":"alias-`+typ+`","type":"`+typ+`"}`, owner); w.Code != http.StatusOK {
			t.Errorf("alias %q: got %d, want 200 (%s)", typ, w.Code, w.Body)
		}
	}
}

// TestCollectionExport is stage 4's core contract: the export document
// carries a self-describing header, preserves collection order, projects
// only the locator + archive fields the plan calls for, and is gated the
// same way /items is — a stranger gets 404 and a library-less grantee gets
// an empty (not forbidden) export, matching assertOrder's contract above.
func TestCollectionExport(t *testing.T) {
	h, _, _ := testServer(t)
	ids := clipsFileIDs(t, h) // two video files, Alpha then Beta
	createUser(t, h, `{"username":"owner","password":"passphrase1","roles":{"clips":"admin"}}`)
	vID := createUser(t, h, `{"username":"vgrant","password":"passphrase1"}`) // no library access
	createUser(t, h, `{"username":"stranger","password":"passphrase1"}`)
	owner := login(t, h, "owner", "passphrase1")
	vgrant := login(t, h, "vgrant", "passphrase1")
	stranger := login(t, h, "stranger", "passphrase1")

	vid := createColl(t, h, owner, `{"name":"Road Trip","type":"video","description":"clips from the drive"}`)
	path := "/api/collections/" + vid

	// No membership yet: still a valid (empty) export, not an error.
	w := jsonReq(t, h, "GET", path+"/export", "", owner)
	if w.Code != http.StatusOK {
		t.Fatalf("export of empty collection: %d %s", w.Code, w.Body)
	}
	var doc collectionExport
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.ItemCount != 0 || len(doc.Items) != 0 {
		t.Errorf("empty collection: got %d items, want 0", doc.ItemCount)
	}

	// Add both, reorder, then export again.
	if w := jsonReq(t, h, "POST", path+"/items",
		`{"file_ids":["`+ids[0]+`","`+ids[1]+`"]}`, owner); w.Code != http.StatusOK {
		t.Fatalf("add items: %d %s", w.Code, w.Body)
	}
	if w := jsonReq(t, h, "PATCH", path+"/items",
		`{"order":["`+ids[1]+`","`+ids[0]+`"]}`, owner); w.Code != http.StatusOK {
		t.Fatalf("reorder: %d %s", w.Code, w.Body)
	}

	w = jsonReq(t, h, "GET", path+"/export", "", owner)
	if w.Code != http.StatusOK {
		t.Fatalf("export: %d %s", w.Code, w.Body)
	}
	if cd := w.Header().Get("Content-Disposition"); cd == "" || !strings.Contains(cd, "attachment") {
		t.Errorf("Content-Disposition: got %q, want an attachment", cd)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.Format == "" || doc.FormatVersion != 1 {
		t.Errorf("header: format=%q format_version=%d", doc.Format, doc.FormatVersion)
	}
	if doc.Name != "Road Trip" || doc.Type != "video" || doc.Membership != "static" || doc.Description != "clips from the drive" {
		t.Errorf("header fields: %+v", doc)
	}
	if doc.ServerVersion != APIVersion {
		t.Errorf("server_version: got %q, want %q", doc.ServerVersion, APIVersion)
	}
	if doc.ExportedAt == "" {
		t.Error("exported_at is empty")
	}
	if doc.CsigNote == "" {
		t.Error("csig_note is empty — the caveat must travel with the file, not live only in docs")
	}
	// Reorder above put ids[1] first — export must reflect it, not the
	// original insertion order.
	if doc.ItemCount != 2 || len(doc.Items) != 2 {
		t.Fatalf("item_count/items: got %d/%d, want 2/2", doc.ItemCount, len(doc.Items))
	}
	if doc.Items[0].ID != ids[1] || doc.Items[1].ID != ids[0] {
		t.Errorf("export order: got [%s,%s], want [%s,%s]", doc.Items[0].ID, doc.Items[1].ID, ids[1], ids[0])
	}
	for _, it := range doc.Items {
		if it.Path == "" || it.Library == "" || it.Size == 0 {
			t.Errorf("locator fields missing on %+v", it)
		}
	}

	// Gating mirrors /items: a stranger with no access gets 404...
	if w := jsonReq(t, h, "GET", path+"/export", "", stranger); w.Code != http.StatusNotFound {
		t.Errorf("stranger export: got %d, want 404", w.Code)
	}
	// ...and a shared viewer who can't read the underlying library gets a
	// 200 with an empty item list, not an error — the same silent
	// omission /items already applies.
	if w := jsonReq(t, h, "PUT", path+"/shares/"+vID, `{"role":"viewer"}`, owner); w.Code != http.StatusOK {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	w = jsonReq(t, h, "GET", path+"/export", "", vgrant)
	if w.Code != http.StatusOK {
		t.Fatalf("vgrant export: %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.ItemCount != 0 {
		t.Errorf("vgrant export: got %d items, want 0 (no readable library)", doc.ItemCount)
	}
}

// TestCollectionExportDynamic confirms a dynamic collection exports through
// the same handler as a static one — the saved search's current order and
// result, not collection_items, which a dynamic collection never
// populates.
func TestCollectionExportDynamic(t *testing.T) {
	_, h, _, _ := newTestServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1","roles":{"clips":"admin"}}`)
	u1 := login(t, h, "u1", "passphrase1")

	w := jsonReq(t, h, "POST", "/api/collections",
		dynBody("Five star", "video", `{"min_rating":"5"}`), u1)
	if w.Code != http.StatusOK {
		t.Fatalf("create dynamic: %d %s", w.Code, w.Body)
	}
	var c dynColl
	decodeColl(t, w.Body, &c)

	w = jsonReq(t, h, "GET", "/api/collections/"+c.ID+"/export", "", u1)
	if w.Code != http.StatusOK {
		t.Fatalf("export dynamic: %d %s", w.Code, w.Body)
	}
	var doc collectionExport
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.Membership != "dynamic" {
		t.Errorf("membership: got %q, want dynamic", doc.Membership)
	}
	// The fixture's only 5-star video is Alpha.
	if doc.ItemCount != 1 || len(doc.Items) != 1 || doc.Items[0].Title != "Alpha" {
		t.Errorf("dynamic export contents: %+v", doc)
	}
}
