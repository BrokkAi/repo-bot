package repobot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStatusSnapshotReadsTheLatestObservation(t *testing.T) {
	cfg := workspace(t)
	cfg.Release = nil
	observed := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	if err := writeState(cfg, &State{
		Head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Attempts: 2, Pushed: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Failure: "last failure",
		History: []Observation{{
			At: observed, Head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Health: "red",
			Failing: []string{"build", "test"}, Attempts: 2, Detail: "repair failed verification",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	status, err := StatusSnapshot(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if status.Repo != "acme/orchard" || status.Branch != "main" {
		t.Fatalf("identity = %+v", status)
	}
	if status.Head != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || status.Health != "red" {
		t.Fatalf("head/health = %q %q", status.Head, status.Health)
	}
	if len(status.Failing) != 2 || status.Failing[0] != "build" {
		t.Fatalf("failing = %v", status.Failing)
	}
	if status.Attempts != 2 || status.Pushed == "" || status.Detail != "repair failed verification" {
		t.Fatalf("observation fields = %+v", status)
	}
	if !status.ObservedAt.Equal(observed) {
		t.Fatalf("observed at = %v, want %v", status.ObservedAt, observed)
	}
	if status.Release == nil || status.Release.Enabled || status.Release.Status != "disabled" {
		t.Fatalf("release = %+v", status.Release)
	}
	if len(status.History) != 1 || status.History[0].Health != "red" {
		t.Fatalf("history = %+v", status.History)
	}
}

func TestStatusSnapshotReadsReleaseState(t *testing.T) {
	cfg := workspace(t)
	cfg.Release = &ReleaseConfig{Enabled: true}
	rc, ok := releaseConfig(cfg)
	if !ok {
		t.Fatal("release config was not built")
	}
	if err := os.MkdirAll(rc.StateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	releasedAt := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	state := map[string]any{
		"format": 1, "remote": rc.Remote, "branch": rc.Branch, "directory": rc.Directory,
		"released_at": releasedAt.Format(time.RFC3339),
		"last_result": map[string]any{
			"status": "released", "tag": "v1.2.3",
			"commit": "cccccccccccccccccccccccccccccccccccccccc",
			"url":    "https://example.test/releases/v1.2.3",
		},
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rc.StateDirectory, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := StatusSnapshot(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if status.Release == nil || !status.Release.Enabled || status.Release.Status != "released" {
		t.Fatalf("release = %+v", status.Release)
	}
	if status.Release.Tag != "v1.2.3" || status.Release.Commit == "" || !status.Release.ReleasedAt.Equal(releasedAt) {
		t.Fatalf("release fields = %+v", status.Release)
	}
}

func TestStatusSnapshotReportsAPendingRelease(t *testing.T) {
	cfg := workspace(t)
	cfg.Release = &ReleaseConfig{Enabled: true}
	rc, _ := releaseConfig(cfg)
	if err := os.MkdirAll(rc.StateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	state := map[string]any{
		"format": 1, "remote": rc.Remote, "branch": rc.Branch, "directory": rc.Directory,
		"job": map[string]any{"target": "abc", "started": time.Now().UTC().Format(time.RFC3339), "tries": 3, "phase": "preparing", "failure": "publish failed"},
	}
	data, _ := json.Marshal(state)
	if err := os.WriteFile(filepath.Join(rc.StateDirectory, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := StatusSnapshot(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if status.Release.Status != "pending" || status.Release.Tries != 3 || status.Release.Detail != "publish failed" {
		t.Fatalf("release = %+v", status.Release)
	}
}

func TestStatusSnapshotDoesNotReportAnAttemptAsTheBranchHead(t *testing.T) {
	cfg := workspace(t)
	cfg.Release = nil
	observed := time.Now().Add(-time.Minute).UTC()
	if err := writeState(cfg, &State{
		Head:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Attempts: 3, Pushed: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Failure: "an old attempt",
		History: []Observation{{At: observed, Error: "github was unavailable"}},
	}); err != nil {
		t.Fatal(err)
	}
	status, err := StatusSnapshot(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if status.Head != "" {
		t.Fatalf("a failed observation must not resurrect the old attempt as the branch head: %+v", status)
	}
	if status.Health != "error" || status.Detail != "github was unavailable" || !status.ObservedAt.Equal(observed) {
		t.Fatalf("latest observation = %+v", status)
	}
}

func TestStatusSnapshotIncludesLiveProgress(t *testing.T) {
	setLiveStatus(Progress{Phase: "repairing", Task: "Repairing deadbeef", Commit: "deadbeef"})
	defer clearLiveStatus()
	status, err := StatusSnapshot(context.Background(), workspace(t))
	if err != nil {
		t.Fatal(err)
	}
	if status.Live == nil || status.Live.Phase != "repairing" || status.Live.Commit != "deadbeef" {
		t.Fatalf("live = %+v", status.Live)
	}
}
