// Command scannerpins moves the security scanner pins in Taskfile.yml
// (TRIVY_IMAGE, CHECKOV_IMAGE, GOVULNCHECK) to the newest stable release
// that has been public for at least -min-age (default 7 days).
//
// Why pins at all: a ":latest" tag changes under a re-test, so "the fix
// worked" and "the scanner changed" become indistinguishable, and a host
// that pulls latest re-downloads a scanner image on every release. Why the
// age floor: a release that has survived a week is less likely to be the one
// that gets yanked or hot-fixed, and it keeps updates batched.
//
// It reads registry metadata only (Docker Hub tag listings, the Go module
// proxy); it never pulls an image. Run via `task security:pins`, or
// `task security:pins:check` to report without writing.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// candidate is one published release: a version, when it was published,
// and (for images) the digest to pin alongside the tag.
type candidate struct {
	Version   string
	Published time.Time
	Digest    string
}

var stableSemver = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// semverKey parses a stable x.y.z (optionally v-prefixed); ok is false for
// anything else (latest, canary, major-only tags, pre-releases, .att).
func semverKey(v string) (key [3]int, ok bool) {
	m := stableSemver.FindStringSubmatch(v)
	if m == nil {
		return key, false
	}
	for i := range key {
		key[i], _ = strconv.Atoi(m[i+1])
	}
	return key, true
}

// pick returns the highest stable version published at or before cutoff.
func pick(cands []candidate, cutoff time.Time) (candidate, bool) {
	var eligible []candidate
	for _, c := range cands {
		if _, ok := semverKey(c.Version); ok && !c.Published.After(cutoff) {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return candidate{}, false
	}
	sort.Slice(eligible, func(i, j int) bool {
		a, _ := semverKey(eligible[i].Version)
		b, _ := semverKey(eligible[j].Version)
		for k := range a {
			if a[k] != b[k] {
				return a[k] > b[k]
			}
		}
		return false
	})
	return eligible[0], true
}

var client = &http.Client{Timeout: 30 * time.Second}

// retryWaits is how long get waits before each further try: one dropped
// connection or a registry's 503 should not fail a release check.
var retryWaits = []time.Duration{2 * time.Second, 6 * time.Second, 18 * time.Second}

// get fetches url, trying again after a network error, a 429 or a 5xx, waiting
// longer each time. Any other status is an answer and is returned as it is.
// The caller closes the body.
func get(url string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := client.Get(url)
		transient := err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if !transient || attempt == len(retryWaits) {
			return resp, err
		}
		if err == nil {
			resp.Body.Close()
		}
		time.Sleep(retryWaits[attempt])
	}
}

func getJSON(url string, v any) error {
	resp, err := get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// dockerHubTags lists a repository's tags, newest push first. Three pages of
// 100 reach well past a week even for a scanner that releases daily (each
// release also publishes major-only and attestation tags).
func dockerHubTags(repo string) ([]candidate, error) {
	var out []candidate
	url := "https://hub.docker.com/v2/repositories/" + repo + "/tags?page_size=100&ordering=last_updated"
	for page := 0; page < 3 && url != ""; page++ {
		var body struct {
			Next    string `json:"next"`
			Results []struct {
				Name          string    `json:"name"`
				Digest        string    `json:"digest"`
				LastUpdated   time.Time `json:"last_updated"`
				TagLastPushed time.Time `json:"tag_last_pushed"`
			} `json:"results"`
		}
		if err := getJSON(url, &body); err != nil {
			return nil, err
		}
		for _, r := range body.Results {
			// A re-pushed tag counts from its latest push: the bytes
			// behind it are only as old as that.
			pub := r.TagLastPushed
			if r.LastUpdated.After(pub) {
				pub = r.LastUpdated
			}
			out = append(out, candidate{Version: r.Name, Published: pub, Digest: r.Digest})
		}
		url = body.Next
	}
	return out, nil
}

// goModuleVersions lists a module's versions with their publish times from
// the Go module proxy.
func goModuleVersions(module string) ([]candidate, error) {
	base := "https://proxy.golang.org/" + module + "/@v/"
	resp, err := get(base + "list")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %slist: %s", base, resp.Status)
	}
	list, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out []candidate
	for _, v := range strings.Fields(string(list)) {
		if _, ok := semverKey(v); !ok {
			continue
		}
		var info struct {
			Version string    `json:"Version"`
			Time    time.Time `json:"Time"`
		}
		if err := getJSON(base+v+".info", &info); err != nil {
			return nil, err
		}
		out = append(out, candidate{Version: info.Version, Published: info.Time})
	}
	return out, nil
}

// pin is one Taskfile variable and how to resolve and render it.
type pin struct {
	Var     string
	image   bool // pinned by tag and digest, so a digest is required
	resolve func() ([]candidate, error)
	render  func(candidate) string
}

var pins = []pin{
	{
		Var:     "TRIVY_IMAGE",
		image:   true,
		resolve: func() ([]candidate, error) { return dockerHubTags("aquasec/trivy") },
		render:  func(c candidate) string { return "aquasec/trivy:" + c.Version + "@" + c.Digest },
	},
	{
		Var:     "CHECKOV_IMAGE",
		image:   true,
		resolve: func() ([]candidate, error) { return dockerHubTags("bridgecrew/checkov") },
		render:  func(c candidate) string { return "bridgecrew/checkov:" + c.Version + "@" + c.Digest },
	},
	{
		Var:     "GOVULNCHECK",
		resolve: func() ([]candidate, error) { return goModuleVersions("golang.org/x/vuln") },
		render:  func(c candidate) string { return "golang.org/x/vuln/cmd/govulncheck@" + c.Version },
	},
}

// setVar replaces the value of a top-level `  NAME: value` line in a
// Taskfile, returning the old value. It refuses a file where the variable
// is missing or appears more than once rather than guessing.
func setVar(taskfile, name, value string) (string, string, error) {
	re := regexp.MustCompile(`(?m)^(\s+` + regexp.QuoteMeta(name) + `:\s*)(\S+)[ \t]*$`)
	m := re.FindAllStringSubmatchIndex(taskfile, -1)
	if len(m) != 1 {
		return "", "", fmt.Errorf("%s: want exactly one definition in Taskfile.yml, found %d", name, len(m))
	}
	old := taskfile[m[0][4]:m[0][5]]
	return taskfile[:m[0][4]] + value + taskfile[m[0][5]:], old, nil
}

func main() {
	path := flag.String("taskfile", "Taskfile.yml", "Taskfile to update")
	minAge := flag.Duration("min-age", 7*24*time.Hour, "only pick releases published at least this long ago")
	check := flag.Bool("check", false, "report what would change; write nothing")
	flag.Parse()

	raw, err := os.ReadFile(*path)
	if err != nil {
		fatal(err)
	}
	text := string(raw)
	cutoff := time.Now().Add(-*minAge)
	changed := 0
	for _, p := range pins {
		cands, err := p.resolve()
		if err != nil {
			fatal(fmt.Errorf("%s: %w", p.Var, err))
		}
		best, ok := pick(cands, cutoff)
		if !ok {
			fatal(fmt.Errorf("%s: no stable release older than %v", p.Var, *minAge))
		}
		if p.image && best.Digest == "" {
			fatal(fmt.Errorf("%s: registry returned no digest for %s", p.Var, best.Version))
		}
		next, old, err := setVar(text, p.Var, p.render(best))
		if err != nil {
			fatal(err)
		}
		age := fmt.Sprintf("%.0f days", time.Since(best.Published).Hours()/24)
		if old == p.render(best) {
			fmt.Printf("%-14s up to date: %s (published %s ago)\n", p.Var, best.Version, age)
			continue
		}
		fmt.Printf("%-14s %s\n%-14s -> %s (published %s ago)\n", p.Var, old, "", p.render(best), age)
		text = next
		changed++
	}
	if *check || changed == 0 {
		return
	}
	if err := os.WriteFile(*path, []byte(text), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("updated %d pin(s) in %s; review and commit\n", changed, *path)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "scannerpins:", err)
	os.Exit(1)
}
