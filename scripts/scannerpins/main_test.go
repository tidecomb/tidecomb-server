package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPickNewestStableOldEnough(t *testing.T) {
	now := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	day := 24 * time.Hour
	cands := []candidate{
		{Version: "latest", Published: now.Add(-30 * day)},
		{Version: "canary", Published: now.Add(-30 * day)},
		{Version: "3", Published: now.Add(-30 * day)},
		{Version: "0.76.2", Published: now.Add(-6 * day)},  // too new
		{Version: "0.76.1", Published: now.Add(-21 * day)}, // the answer
		{Version: "0.75.9", Published: now.Add(-8 * day)},  // backport pushed later, lower version
		{Version: "0.77.0-rc1", Published: now.Add(-20 * day)},
		{Version: "0.9.10", Published: now.Add(-90 * day)}, // numeric, not lexical, ordering
	}
	got, ok := pick(cands, cutoff)
	if !ok || got.Version != "0.76.1" {
		t.Fatalf("pick = %q, %v; want 0.76.1", got.Version, ok)
	}
	if _, ok := pick(cands[:4], cutoff); ok {
		t.Fatal("no stable release old enough: want ok=false")
	}
	// Exactly at the cutoff counts as old enough.
	if got, _ := pick([]candidate{{Version: "v1.2.3", Published: cutoff}}, cutoff); got.Version != "v1.2.3" {
		t.Fatalf("boundary: got %q", got.Version)
	}
}

func TestSetVarReplacesExactlyOneDefinition(t *testing.T) {
	in := "vars:\n  TRIVY_IMAGE: aquasec/trivy:latest\n  OTHER: x\n"
	out, old, err := setVar(in, "TRIVY_IMAGE", "aquasec/trivy:0.76.1@sha256:abc")
	if err != nil || old != "aquasec/trivy:latest" {
		t.Fatalf("old=%q err=%v", old, err)
	}
	if !strings.Contains(out, "  TRIVY_IMAGE: aquasec/trivy:0.76.1@sha256:abc\n  OTHER: x\n") {
		t.Fatalf("rewrite wrong:\n%s", out)
	}
	if _, _, err := setVar(in+"  TRIVY_IMAGE: again\n", "TRIVY_IMAGE", "v"); err == nil {
		t.Fatal("duplicate definition: want an error")
	}
	if _, _, err := setVar(in, "MISSING", "v"); err == nil {
		t.Fatal("missing definition: want an error")
	}
}

func TestGetRetriesTransientFailures(t *testing.T) {
	saved := retryWaits
	retryWaits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { retryWaits = saved }()

	// A server that fails twice, once by dropping the connection and once with a 503.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case 2:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			w.Write([]byte(`{"ok": true}`))
		}
	}))
	defer srv.Close()

	var got struct{ OK bool }
	if err := getJSON(srv.URL, &got); err != nil || !got.OK {
		t.Fatalf("getJSON = %v, %+v after %d calls; want it to succeed on the third", err, got, calls.Load())
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
}

func TestGetDoesNotRetryAnAnswer(t *testing.T) {
	saved := retryWaits
	retryWaits = []time.Duration{time.Millisecond}
	defer func() { retryWaits = saved }()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var v struct{}
	if err := getJSON(srv.URL, &v); err == nil {
		t.Fatal("a 404 should be an error")
	}
	if calls.Load() != 1 {
		t.Errorf("a 404 was fetched %d times, want once", calls.Load())
	}
}

func TestGetGivesUpAfterTheLastWait(t *testing.T) {
	saved := retryWaits
	retryWaits = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { retryWaits = saved }()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	var v struct{}
	if err := getJSON(srv.URL, &v); err == nil {
		t.Fatal("a server that stays down should be an error")
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3 (the first try and two more)", calls.Load())
	}
}
