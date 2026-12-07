package releasebot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRelocateWorktreeMovesALinkedCheckoutAndItsState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.engine.config.Directory
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	pendingState(t, f, &Job{Target: f.head, Started: f.now.Add(-time.Hour), Phase: "preflight", Tries: 1})

	next := f.engine.config
	next.Directory = filepath.Join(t.TempDir(), "workspaces", "release")
	moved, err := RelocateWorktree(ctx, next, old)
	if err != nil {
		t.Fatal(err)
	}
	if !moved {
		t.Fatal("relocation reported nothing to move")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old checkout still exists: %v", err)
	}
	if info, err := os.Stat(next.Directory); err != nil || !info.IsDir() {
		t.Fatalf("new checkout missing: %v %v", info, err)
	}
	saved, err := ReadState(next)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.Directory != next.Directory || saved.Job == nil || saved.Job.Target != f.head {
		t.Fatalf("state did not follow the checkout: %+v", saved)
	}
	// The relocated checkout is still a working checkout of the same private
	// repository, not an orphaned directory.
	engine := &engine{config: next, git: checkout{next}, github: github{config: next}, log: f.engine.log, now: f.engine.now}
	if err := engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	head, err := engine.git.resolve(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if head == "" {
		t.Fatal("relocated checkout has no HEAD")
	}
	// A second call is a no-op.
	moved, err = RelocateWorktree(ctx, next, old)
	if err != nil || moved {
		t.Fatalf("second relocation = %v, %v", moved, err)
	}
}

func TestRelocateWorktreeMovesAStandaloneClone(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.engine.config.Directory
	localGit(t, filepath.Dir(old), "clone", f.engine.config.Remote, old)
	if err := writeState(f.engine.config, &State{
		Format: 1, Remote: f.engine.config.Remote, Branch: f.engine.config.Branch,
		Directory: old, Released: f.head, ReleasedAt: f.now,
	}); err != nil {
		t.Fatal(err)
	}
	next := f.engine.config
	next.Directory = filepath.Join(t.TempDir(), "workspaces", "release")
	moved, err := RelocateWorktree(ctx, next, old)
	if err != nil {
		t.Fatal(err)
	}
	if !moved {
		t.Fatal("standalone clone was not moved")
	}
	if _, err := os.Stat(filepath.Join(next.Directory, ".git")); err != nil {
		t.Fatalf("standalone checkout lost its Git directory: %v", err)
	}
	saved, err := ReadState(next)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.Directory != next.Directory {
		t.Fatalf("state = %+v", saved)
	}
}

func TestRelocateWorktreeRefusesAnUnknownState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	pendingState(t, f, &Job{Target: f.head, Started: f.now, Phase: "preflight", Tries: 1})
	next := f.engine.config
	next.Directory = filepath.Join(t.TempDir(), "workspaces", "release")
	if _, err := RelocateWorktree(ctx, next, filepath.Join(t.TempDir(), "someone-else")); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("unexpected result for an unknown workspace: %v", err)
	}
}

func TestRelocateWorktreeAdoptsACheckoutWhoseStateWriteWasLost(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.engine.config.Directory
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	pendingState(t, f, &Job{Target: f.head, Started: f.now.Add(-time.Hour), Phase: "preflight", Tries: 1})
	next := f.engine.config
	next.Directory = filepath.Join(t.TempDir(), "workspaces", "release")
	if moved, err := RelocateWorktree(ctx, next, old); err != nil || !moved {
		t.Fatalf("initial relocation = %v, %v", moved, err)
	}
	// Simulate a crash after the worktree moved but before its state was saved:
	// the state still names the old path, which is gone, while the destination
	// is a valid checkout.
	saved, err := ReadState(next)
	if err != nil {
		t.Fatal(err)
	}
	saved.Directory = old
	if err := writeState(f.engine.config, saved); err != nil {
		t.Fatal(err)
	}
	moved, err := RelocateWorktree(ctx, next, old)
	if err != nil {
		t.Fatal(err)
	}
	if !moved {
		t.Fatal("the completed move was not adopted")
	}
	adopted, err := ReadState(next)
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil || adopted.Directory != next.Directory || adopted.Job == nil {
		t.Fatalf("adopted state = %+v", adopted)
	}
}
