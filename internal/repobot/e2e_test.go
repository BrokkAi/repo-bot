package repobot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestWatchRepairsWhileAReleaseIsInFlight is the whole watch path, not a unit:
// a real local Git remote, the repository job read after checkout, a failing
// check repaired and pushed by an agent, a release duty that never returns, and
// cleanup of both the attempt's workspace and a stale one from an earlier run.
func TestWatchRepairsWhileAReleaseIsInFlight(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origin, _ := originRepository(t)
	job := `{"setup":[{"name":"noop","run":["sh","-c","true"]}],"verify":["true"]}`
	if err := os.WriteFile(filepath.Join(origin, ".repo-bot.json"), []byte(job), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, origin, "add", "--all")
	git(t, origin, "commit", "-m", "repository job")
	initial := gitOutput(t, origin, "rev-parse", "HEAD")

	// A gh double whose answer follows the real remote. Before the repair the
	// head is still the initial revision and the check is red; once the agent's
	// commit is pushed, the next observation sees a different head and green.
	fakeDir := t.TempDir()
	script := `#!/bin/sh
args="$*"
case "$args" in
  *"/branches/main"*)
    sha=$(git -C "$FAKE_REMOTE" rev-parse refs/heads/main) || exit 1
    printf '{"commit":{"sha":"%s"}}\n' "$sha"
    ;;
  *"/check-runs"*)
    sha=$(git -C "$FAKE_REMOTE" rev-parse refs/heads/main) || exit 1
    if [ "$sha" = "$FAKE_INITIAL" ]; then
      printf '%s\n' '{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"failure","output":{"title":"build","summary":"broken"}}]}'
    else
      printf '%s\n' '{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}'
    fi
    ;;
  *"/status")
    printf '%s\n' '{"state":"success","statuses":[]}'
    ;;
  *)
    echo "unexpected gh call: $args" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeDir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_REMOTE", origin)
	t.Setenv("FAKE_INITIAL", initial)

	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Job = ".repo-bot.json"
	cfg.Verify = []string{"true"}
	cfg.Agent.Command = []string{"fake-agent"}
	cfg.Poll = Duration(50 * time.Millisecond)
	cfg.WorkspaceDirectory = filepath.Join(t.TempDir(), "workspaces")
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}

	// A checkout left by a process that died must not wedge the first run.
	stale := filepath.Join(cfg.WorkspaceDirectory, "health", "stale")
	if err := os.MkdirAll(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "leftover"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}

	agent := agentFunc(func(context.Context, string) (string, error) {
		entries, err := os.ReadDir(filepath.Join(cfg.WorkspaceDirectory, "health"))
		if err != nil {
			return "", err
		}
		var dirs []string
		for _, entry := range entries {
			if entry.IsDir() {
				dirs = append(dirs, filepath.Join(cfg.WorkspaceDirectory, "health", entry.Name()))
			}
		}
		if len(dirs) != 1 {
			return "", fmt.Errorf("expected one health workspace, found %v", dirs)
		}
		return "", os.WriteFile(filepath.Join(dirs[0], "fixed.txt"), []byte("fixed\n"), 0600)
	})

	started := make(chan struct{})
	var once sync.Once
	release := func(ctx context.Context, _ Config, _ *slog.Logger) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- watch(ctx, cfg, nil, false, release, agent) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("release duty did not start")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		cancel()
		t.Fatalf("stale health workspace survived startup: %v", err)
	}
	deadline := time.Now().Add(25 * time.Second)
	var saved *State
	green := false
	for !green {
		saved, err = ReadState(cfg)
		if err == nil && saved != nil {
			for _, o := range saved.History {
				if o.Health == healthGreen {
					green = true
					break
				}
			}
		}
		if green {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("branch never turned green: saved=%+v err=%v", saved, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("watch returned %v", err)
	}
	saved, err = ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.History) < 2 {
		t.Fatalf("health did not keep observing during the release: %+v", saved.History)
	}
	repairs, observationsWithError := 0, 0
	for _, o := range saved.History {
		if o.Pushed != "" {
			repairs++
		}
		if o.Error != "" {
			observationsWithError++
		}
	}
	if repairs != 1 {
		t.Fatalf("expected one published repair, got %d: %+v", repairs, saved.History)
	}
	if observationsWithError != 0 {
		t.Fatalf("release or cleanup error leaked into health: %+v", saved.History)
	}
	if got := gitOutput(t, origin, "show", "refs/heads/main:fixed.txt"); got != "fixed" {
		t.Fatalf("remote repair file = %q", got)
	}
	entries, err := os.ReadDir(filepath.Join(cfg.WorkspaceDirectory, "health"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("health workspaces left behind: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkspaceDirectory, "setup", "cache")); err != nil {
		t.Fatalf("setup workspace missing: %v", err)
	}
}
