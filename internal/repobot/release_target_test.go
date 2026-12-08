package repobot

import (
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
	got, done := firstGreen(nodes, "", time.Time{})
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
	got, done := firstGreen(nodes, "", releasedAt)
	if !done || got != "" {
		t.Fatalf("firstGreen past the release = %q, done=%t; want nothing", got, done)
	}
}

func TestFirstGreenStopsAtTheReleasedCommitBySHA(t *testing.T) {
	nodes := []historyNode{
		{OID: "head", CommittedAt: "2026-12-07T08:00:00Z", Rollup: &checkRollup{State: "PENDING"}},
		// Even with an identical or newer committer timestamp (e.g. rebase),
		// the already-released commit itself must stop the scan.
		{OID: "released", CommittedAt: "2026-12-07T08:01:00Z", Rollup: &checkRollup{State: "SUCCESS"}},
		{OID: "older", CommittedAt: "2026-12-07T07:50:00Z", Rollup: &checkRollup{State: "SUCCESS"}},
	}
	got, done := firstGreen(nodes, "released", time.Date(2026, 12, 7, 8, 1, 0, 0, time.UTC))
	if !done || got != "" {
		t.Fatalf("firstGreen at released SHA = %q, done=%t; want nothing", got, done)
	}
}

func TestFirstGreenWithoutRollupIsNotProven(t *testing.T) {
	nodes := []historyNode{{OID: "head", CommittedAt: "2026-12-07T08:00:00Z"}}
	if got, done := firstGreen(nodes, "", time.Time{}); done || got != "" {
		t.Fatalf("a commit with no checks must not be released: %q %t", got, done)
	}
}
