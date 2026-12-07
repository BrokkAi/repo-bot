package repobot

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusSnapshotReadsTheLatestObservation(t *testing.T) {
	cfg := testWorkspace(t)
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
	cfg := testWorkspace(t)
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
	cfg := testWorkspace(t)
	cfg.Release = &ReleaseConfig{Enabled: true, Attempts: 4}
	rc, _ := releaseConfig(cfg)
	if err := os.MkdirAll(rc.StateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	attemptStarted := started.Add(45 * time.Minute)
	target := strings.Repeat("a", 40)
	prepared := strings.Repeat("b", 40)
	state := map[string]any{
		"format": 1, "remote": rc.Remote, "branch": rc.Branch, "directory": rc.Directory,
		"job": map[string]any{
			"target": target, "started": started.Format(time.RFC3339),
			"attempt_started": attemptStarted.Format(time.RFC3339), "tries": 3, "phase": "validating",
			"failure": "publish failed", "work_branch": "brb/release-test",
			"plan": map[string]any{"commit": prepared, "tag": "v1.2.3"},
		},
	}
	data, _ := json.Marshal(state)
	if err := os.WriteFile(filepath.Join(rc.StateDirectory, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(rc.StateDirectory, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := strings.Join([]string{
		`{"prompt":"# Release engineer\npublication instructions"}`,
		`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Verifying the tag.\n"}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sessions, "session-test.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := StatusSnapshot(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if status.Release.Status != "pending" || status.Release.Tries != 3 || status.Release.Detail != "publish failed" {
		t.Fatalf("release = %+v", status.Release)
	}
	if !status.Release.Started.Equal(started) {
		t.Fatalf("release started = %v, want %v", status.Release.Started, started)
	}
	if !status.Release.AttemptStarted.Equal(attemptStarted) {
		t.Fatalf("release attempt started = %v, want %v", status.Release.AttemptStarted, attemptStarted)
	}
	if status.Release.WorkBranch != "brb/release-test" {
		t.Fatalf("release work branch = %q", status.Release.WorkBranch)
	}
	if status.Release.Target != target || status.Release.Commit != prepared || status.Release.Tag != "v1.2.3" {
		t.Fatalf("release target/commit/tag = %+v", status.Release)
	}
	if status.Release.Phase != "validating" || status.Release.MaxTries != 4 {
		t.Fatalf("release phase/attempts = %+v", status.Release)
	}
	if status.Release.Progress == nil || status.Release.Progress.Total == 0 {
		t.Fatalf("release progress is missing: %+v", status.Release.Progress)
	}
	if len(status.Release.Output) != 2 || status.Release.Output[1].Text != "Verifying the tag." {
		t.Fatalf("release output = %+v", status.Release.Output)
	}
	if status.Release.OutputUpdated.IsZero() {
		t.Fatal("release output timestamp is missing")
	}

	// The same job at its attempt limit is blocked, not still pending.
	state["job"].(map[string]any)["tries"] = 4
	data, _ = json.Marshal(state)
	if err := os.WriteFile(filepath.Join(rc.StateDirectory, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	blocked, err := StatusSnapshot(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if blocked.Release.Status != "blocked" || blocked.Release.Tries != 4 || blocked.Release.MaxTries != 4 {
		t.Fatalf("exhausted release = %+v", blocked.Release)
	}
}

func TestStatusSnapshotDoesNotReportAnAttemptAsTheBranchHead(t *testing.T) {
	cfg := testWorkspace(t)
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
	status, err := StatusSnapshot(context.Background(), testWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	if status.Live == nil || status.Live.Phase != "repairing" || status.Live.Commit != "deadbeef" {
		t.Fatalf("live = %+v", status.Live)
	}
}

func TestLiveStatusTracksWhenTheCurrentPhaseStarted(t *testing.T) {
	setLiveStatus(Progress{Phase: "preparing", Task: "Preparing release"})
	defer clearLiveStatus()
	first := currentLiveStatus()
	if first == nil || first.Since.IsZero() {
		t.Fatalf("live status = %+v", first)
	}
	time.Sleep(10 * time.Millisecond)
	setLiveStatus(Progress{Phase: "preparing", Task: "Preparing release"})
	again := currentLiveStatus()
	if again == nil || !again.Since.Equal(first.Since) {
		t.Fatalf("a repeated phase reset its start time: %+v -> %+v", first, again)
	}
	setLiveStatus(Progress{Phase: "validating", Task: "Checking publication prerequisites"})
	next := currentLiveStatus()
	if next == nil || !next.Since.After(first.Since) {
		t.Fatalf("a new phase kept the old start time: %+v -> %+v", first, next)
	}
}

func TestStatusChangedSignalsLiveProgress(t *testing.T) {
	changes, stop := StatusChanged()
	defer stop()
	setLiveStatus(Progress{Phase: "checking", Task: "Reading checks"})
	defer clearLiveStatus()
	select {
	case <-changes:
	case <-time.After(time.Second):
		t.Fatal("live progress did not signal a status change")
	}
}

func TestStatusChangedSignalsSavedState(t *testing.T) {
	cfg := testWorkspace(t)
	changes, stop := StatusChanged()
	defer stop()
	if err := updateState(cfg, func(state *State) { state.Head = strings.Repeat("a", 40) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changes:
	case <-time.After(time.Second):
		t.Fatal("saved state did not signal a status change")
	}
}

// statusRepo makes a checkout whose head carries one job definition.
func statusRepo(t *testing.T, job string) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--initial-branch", "main")
	if err := os.WriteFile(filepath.Join(dir, ".repo-bot.json"), []byte(job), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".repo-bot.json")
	git("commit", "-m", "job")
	cfg := testWorkspace(t)
	cfg.Directory = dir
	return cfg, git("rev-parse", "HEAD")
}

func TestReadStatusJobReusesTheDefinitionForARevision(t *testing.T) {
	cfg, head := statusRepo(t, `{"verify":["cached"]}`)
	job, err := readStatusJob(context.Background(), cfg, head, ".repo-bot.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Verify) != 1 || job.Verify[0] != "cached" {
		t.Fatalf("job = %+v", job)
	}

	// With the checkout gone, only the cache can answer for this revision.
	if err := os.RemoveAll(cfg.Directory); err != nil {
		t.Fatal(err)
	}
	again, err := readStatusJob(context.Background(), cfg, head, ".repo-bot.json")
	if err != nil {
		t.Fatalf("cached lookup: %v", err)
	}
	if len(again.Verify) != 1 || again.Verify[0] != "cached" {
		t.Fatalf("cached job = %+v", again)
	}

	if _, err := readStatusJob(context.Background(), cfg, strings.Repeat("f", 40), ".repo-bot.json"); err == nil {
		t.Fatal("uncached revision was served without a checkout")
	}
}

func TestReadStatusJobReadsAbsoluteFilesAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	if err := os.WriteFile(path, []byte(`{"verify":["one"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testWorkspace(t)
	if _, err := readStatusJob(context.Background(), cfg, "", path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"verify":["two"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := readStatusJob(context.Background(), cfg, "", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Verify) != 1 || job.Verify[0] != "two" {
		t.Fatalf("job = %+v", job)
	}
}
