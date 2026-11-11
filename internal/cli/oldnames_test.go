package cli

import (
	"strings"
	"testing"
)

func existsIn(paths ...string) func(string) bool {
	m := map[string]bool{}
	for _, p := range paths {
		m[p] = true
	}
	return func(p string) bool { return m[p] }
}

func TestCheckOldNamesEnv(t *testing.T) {
	none := existsIn()
	cases := []struct {
		name      string
		environ   []string
		wantErr   string // substring, "" = no error
		wantWarns int
	}{
		{"clean", []string{"PATH=/bin", "TIDECOMB_TOKEN=x"}, "", 0},
		{"old db path is fatal", []string{"MEDIA_MANAGER_DB_PATH=/x/index.db"}, "set TIDECOMB_DB_PATH", 0},
		{"old token is fatal", []string{"MM_TOKEN=secret"}, "set TIDECOMB_TOKEN", 0},
		{"old data dir is fatal", []string{"MM_DATA_DIR=/x"}, "set TIDECOMB_DATA_DIR", 0},
		{"old log level only warns", []string{"MM_LOG_LEVEL=debug"}, "", 1},
		{"empty value is not set", []string{"MM_TOKEN="}, "", 0},
		{"unrelated MM_ name is ignored", []string{"MM_SOMETHING_ELSE=1"}, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			warns, err := checkOldNames(c.environ, "/cfg", "/cache", "", "", none)
			if c.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("error = %v, want it to contain %q", err, c.wantErr)
			}
			if len(warns) != c.wantWarns {
				t.Fatalf("warnings = %v, want %d", warns, c.wantWarns)
			}
		})
	}
}

func TestCheckOldNamesDirs(t *testing.T) {
	oldCfg, newCfg := "/cfg/media-manager", "/cfg/tidecomb"
	oldCache, newCache := "/cache/media-manager", "/cache/tidecomb"

	// Old config dir present, new absent: refuse and print the mv command.
	_, err := checkOldNames(nil, "/cfg", "/cache", "", "", existsIn(oldCfg))
	if err == nil || !strings.Contains(err.Error(), `mv "`+oldCfg+`" "`+newCfg+`"`) {
		t.Fatalf("config dir: error = %v, want an mv hint", err)
	}
	// Same for the cache dir.
	_, err = checkOldNames(nil, "/cfg", "/cache", "", "", existsIn(oldCache))
	if err == nil || !strings.Contains(err.Error(), `mv "`+oldCache+`" "`+newCache+`"`) {
		t.Fatalf("cache dir: error = %v, want an mv hint", err)
	}
	// Both present (already moved, a stale copy left behind): no error.
	if _, err = checkOldNames(nil, "/cfg", "/cache", "", "", existsIn(oldCfg, newCfg, oldCache, newCache)); err != nil {
		t.Fatalf("both present: %v", err)
	}
	// An explicit --db-path / $TIDECOMB_DB_PATH / --data-dir makes the default irrelevant.
	if _, err = checkOldNames(nil, "/cfg", "/cache", "/elsewhere/index.db", "/elsewhere", existsIn(oldCfg, oldCache)); err != nil {
		t.Fatalf("explicit paths: %v", err)
	}
	if _, err = checkOldNames([]string{"TIDECOMB_DB_PATH=/d/index.db", "TIDECOMB_DATA_DIR=/d"}, "/cfg", "/cache", "", "", existsIn(oldCfg, oldCache)); err != nil {
		t.Fatalf("explicit env paths: %v", err)
	}
}
