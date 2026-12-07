package repobot

import (
	"context"
	"testing"
	"time"
)

func TestFirstGreenPicksTheNewestSuccess(t *testing.T) {
	nodes := []historyNode{
		{OID: "head", CommittedAt: "2026-12-07T08:00:00Z", Rollup: &checkRollup{State: "PENDING"}},
		{OID: "parent", CommittedAt: "2026-12-07T07:55:00Z", Rollup: &checkRollup{State: "FAILURE"}},
		{OID: "older", CommittedAt: "2026-12-07T07:50:00Z", Rollup: &checkRollup{State: "SUCCESS"}},
		{OID: "oldest", CommittedAt: "2026-12-07T07:45:00Z", Rollup: &checkRollup{State: "SUCCESS"}},
	}
	got, done := firstGreen(nodes, time.Time{})
	if !done || got != "older" {
		t.Fatalf("firstGreen = %q, done=%t; want older", got, done)
	}
}

func TestFirstGreenStopsAtTheLastRelease(t *testing.T) {
	releasedAt := time.Date(2026, 12, 7, 7, 58, 0, 0, time.UTC)
	nodes := []historyNode{
		{OID: "head", CommittedAt: "2026-12-07T08:00:00Z", Rollup: &checkRollup{State: "PENDING"}},
		{OID: "released", CommittedAt: "2026-12-07T07:50:00Z", Rollup: &checkRollup{State: "SUCCESS"}},
	}
	got, done := firstGreen(nodes, releasedAt)
	if !done || got != "" {
		t.Fatalf("firstGreen past the release = %q, done=%t; want nothing", got, done)
	}
}

func TestFirstGreenWithoutRollupIsNotProven(t *testing.T) {
	nodes := []historyNode{{OID: "head", CommittedAt: "2026-12-07T08:00:00Z"}}
	if got, done := firstGreen(nodes, time.Time{}); done || got != "" {
		t.Fatalf("a commit with no checks must not be released: %q %t", got, done)
	}
}

func TestReleaseTargetUsesAProvenHead(t *testing.T) {
	for _, state := range []string{healthGreen, healthUnreported} {
		got, err := releaseTarget(context.Background(), Config{}, githubClient{}, "abc123", &BranchHealth{State: state, Head: "abc123"})
		if err != nil {
			t.Fatal(err)
		}
		if got != "abc123" {
			t.Fatalf("releaseTarget(%s) = %q, want the head", state, got)
		}
	}
}
