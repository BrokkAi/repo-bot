package repobot

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/repo-bot/internal/workspace"
)

func healthWorkspaces(t *testing.T, cfg Config) []string {
	t.Helper()
	root := filepath.Join(workspaceRoot(cfg), string(workspace.Health))
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(root, entry.Name()))
		}
	}
	return dirs
}

// TestConcurrentRepairsUseDistinctWorkspaces is the concurrency guarantee: two
// repairs started at the same time must not share an index, a working tree or a
// cleanup boundary, even though they belong to the same duty.
func TestConcurrentRepairsUseDistinctWorkspaces(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Verify = []string{"true"}
	cfg.Agent.Command = []string{"fake-agent"}
	cfg.DryRun = true
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := (checkout{config: cfg}).open(ctx); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	arrived := 0
	both := make(chan struct{})
	release := make(chan struct{})
	agent := agentFunc(func(ctx context.Context, _ string) (string, error) {
		mu.Lock()
		arrived++
		if arrived == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-release:
			return "", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	var wg sync.WaitGroup
	wg.Add(2)
	errs := make([]error, 2)
	for index := range errs {
		go func(index int) {
			defer wg.Done()
			_, errs[index] = repairAt(ctx, cfg, head, "prompt", "message", false, "repair", workspace.Health, nil, nil, agent)
		}(index)
	}
	select {
	case <-both:
	case <-time.After(10 * time.Second):
		close(release)
		wg.Wait()
		t.Fatal("two repairs did not acquire separate workspaces")
	}
	dirs := healthWorkspaces(t, cfg)
	if len(dirs) != 2 {
		close(release)
		wg.Wait()
		t.Fatalf("concurrent repairs got %d workspaces: %v", len(dirs), dirs)
	}
	for _, dir := range dirs {
		if got := gitOutput(t, dir, "rev-parse", "HEAD"); got != head {
			close(release)
			wg.Wait()
			t.Fatalf("workspace %s is at %s, want %s", dir, got, head)
		}
	}
	close(release)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("dry-run repair returned %v", err)
		}
	}
	if dirs := healthWorkspaces(t, cfg); len(dirs) != 0 {
		t.Fatalf("completed repairs left workspaces behind: %v", dirs)
	}
}

// TestCanceledRepairStillDropsItsWorkspace pins the cleanup path that a crash or
// a canceled turn takes: the attempt's checkout must not survive it.
func TestCanceledRepairStillDropsItsWorkspace(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Agent.Command = []string{"fake-agent"}
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := (checkout{config: cfg}).open(ctx); err != nil {
		t.Fatal(err)
	}
	agent := agentFunc(func(ctx context.Context, _ string) (string, error) {
		cancel()
		<-ctx.Done()
		return "", ctx.Err()
	})
	if _, err := repairAt(ctx, cfg, head, "prompt", "message", false, "repair", workspace.Health, nil, nil, agent); err == nil {
		t.Fatal("a canceled agent must not report a repair")
	}
	if dirs := healthWorkspaces(t, cfg); len(dirs) != 0 {
		t.Fatalf("canceled repair left workspaces behind: %v", dirs)
	}
}
