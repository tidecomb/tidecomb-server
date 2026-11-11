package main

import (
	"strings"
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
