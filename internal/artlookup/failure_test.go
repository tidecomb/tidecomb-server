package artlookup

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestDescribeFailure(t *testing.T) {
	for want, err := range map[string]error{
		"iTunes had a temporary problem (error 502)": &StatusError{Host: "itunes.apple.com", Code: 502},
		"iTunes turned the request down (error 400)": &StatusError{Host: "itunes.apple.com", Code: 400},
		"iTunes could not be reached":                context.DeadlineExceeded,
		"iTunes could not answer":                    errors.New("unexpected end of JSON input"),
	} {
		if got := describe(SourceITunes, err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}

func TestServerErrorsRetried(t *testing.T) {
	asked := 0
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"itunes.apple.com": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked++
			if r.URL.Path == "/down" || asked < 3 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}),
	})
	if got, err := c.get(context.Background(), "https://itunes.apple.com/blip", "", 1<<10); err != nil || string(got) != "ok" {
		t.Fatalf("a passing 502: %q %v", got, err)
	}
	before := n.count()
	_, err := c.get(context.Background(), "https://itunes.apple.com/down", "", 1<<10)
	var status *StatusError
	if !errors.As(err, &status) || status.Code != http.StatusBadGateway || errors.Is(err, ErrRateLimited) {
		t.Fatalf("a lasting 502: %v", err)
	}
	if got := n.count() - before; got != 1+len(serverRetries) {
		t.Errorf("asked %d times, want %d", got, 1+len(serverRetries))
	}
}
