package server

import (
	"net/http"
	"strings"
	"testing"
)

const (
	layoutPath = "/api/users/me/collection-layout"
	layoutG1   = "aaaaaaaaaaaaaaaaaaaaaaaa"
	layoutG2   = "bbbbbbbbbbbbbbbbbbbbbbbb"
)

func getLayout(t *testing.T, h http.Handler, c *http.Cookie) []layoutEntry {
	t.Helper()
	w := jsonReq(t, h, "GET", layoutPath, "", c)
	if w.Code != http.StatusOK {
		t.Fatalf("get layout: %d %s", w.Code, w.Body)
	}
	var b layoutBody
	decodeColl(t, w.Body, &b)
	if b.Entries == nil {
		t.Fatal("entries is null, want an array")
	}
	return b.Entries
}

// A layout is one user's view: it round-trips in order, needs no role on a
// shared collection, and never reaches another user's list.
func TestCollectionLayoutPerUser(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u2ID := createUser(t, h, `{"username":"u2","password":"passphrase1"}`)
	u1, u2 := login(t, h, "u1", "passphrase1"), login(t, h, "u2", "passphrase1")
	a := createColl(t, h, u1, `{"name":"A","type":"video"}`)
	b := createColl(t, h, u1, `{"name":"B","type":"video"}`)

	if got := getLayout(t, h, u1); len(got) != 0 {
		t.Fatalf("new user's layout = %+v, want empty", got)
	}
	if w := jsonReq(t, h, "PUT", "/api/collections/"+a+"/shares/"+u2ID, `{"role":"viewer"}`, u1); w.Code != http.StatusOK {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	// The viewer groups and hides it; b, not shared with them, is dropped.
	body := `{"entries":[
		{"id":"` + layoutG1 + `","kind":"group","name":" Trips ","collapsed":true},
		{"id":"` + a + `","kind":"collection","parent_id":"` + layoutG1 + `","hidden":true},
		{"id":"` + b + `","kind":"collection"}]}`
	if w := jsonReq(t, h, "PUT", layoutPath, body, u2); w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	got := getLayout(t, h, u2)
	want := []layoutEntry{
		{ID: layoutG1, Kind: "group", Name: "Trips", Collapsed: true},
		{ID: a, Kind: "collection", ParentID: layoutG1, Hidden: true},
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("layout = %+v, want %+v", got, want)
	}
	if got := getLayout(t, h, u1); len(got) != 0 {
		t.Errorf("the owner's layout changed: %+v", got)
	}

	// Taking the share away takes the collection out; the group stays.
	if w := jsonReq(t, h, "DELETE", "/api/collections/"+a+"/shares/"+u2ID, "", u1); w.Code != http.StatusOK {
		t.Fatalf("unshare: %d %s", w.Code, w.Body)
	}
	if got := getLayout(t, h, u2); len(got) != 1 || got[0].ID != layoutG1 {
		t.Errorf("after unshare: %+v, want the group only", got)
	}
}

func TestCollectionLayoutValidation(t *testing.T) {
	h, _, _ := testServer(t)
	createUser(t, h, `{"username":"u1","password":"passphrase1"}`)
	u1 := login(t, h, "u1", "passphrase1")
	a := createColl(t, h, u1, `{"name":"A","type":"video"}`)
	g1 := `{"id":"` + layoutG1 + `","kind":"group","name":"G"}`
	if w := jsonReq(t, h, "PUT", layoutPath, `{"entries":[`+g1+`]}`, u1); w.Code != http.StatusOK {
		t.Fatalf("valid layout: %d %s", w.Code, w.Body)
	}
	for name, body := range map[string]string{
		"no entries":     `{}`,
		"bad id":         `{"entries":[{"id":"x","kind":"group","name":"G"}]}`,
		"duplicate":      `{"entries":[` + g1 + `,` + g1 + `]}`,
		"bad kind":       `{"entries":[{"id":"` + a + `","kind":"file"}]}`,
		"blank name":     `{"entries":[{"id":"` + layoutG1 + `","kind":"group","name":"  "}]}`,
		"long name":      `{"entries":[{"id":"` + layoutG1 + `","kind":"group","name":"` + strings.Repeat("x", 101) + `"}]}`,
		"unknown parent": `{"entries":[{"id":"` + a + `","kind":"collection","parent_id":"` + layoutG1 + `"}]}`,
		"nested group":   `{"entries":[` + g1 + `,{"id":"` + layoutG2 + `","kind":"group","name":"H","parent_id":"` + layoutG1 + `"}]}`,
	} {
		if w := jsonReq(t, h, "PUT", layoutPath, body, u1); w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, w.Code)
		}
	}
	if got := getLayout(t, h, u1); len(got) != 1 {
		t.Errorf("a refused layout changed the stored one: %+v", got)
	}

	// The token has no account: nothing to read, nowhere to write.
	if w := adminReq(t, h, "GET", layoutPath, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"entries":[]`) {
		t.Errorf("token get: %d %s", w.Code, w.Body)
	}
	if w := adminReq(t, h, "PUT", layoutPath, `{"entries":[]}`); w.Code != http.StatusBadRequest {
		t.Errorf("token put: %d, want 400", w.Code)
	}
}
