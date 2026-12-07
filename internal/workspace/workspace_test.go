package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRepo(t *testing.T) (string, []string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "--initial-branch=main")
	run("config", "user.email", "fixture@example.invalid")
	run("config", "user.name", "Fixture")
	var revisions []string
	for _, body := range []string{"one\n", "two\n"} {
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		run("add", "--all")
		run("commit", "-m", strings.TrimSpace(body))
		revisions = append(revisions, run("rev-parse", "HEAD"))
	}
	return dir, revisions
}

func TestAcquireCreatesAWorktreeAtTheRevision(t *testing.T) {
	repo, revisions := gitRepo(t)
	manager := New(filepath.Join(t.TempDir(), "workspaces"), repo)
	first, err := manager.Acquire(context.Background(), Health, "first", revisions[0], Options{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Acquire(context.Background(), Health, "second", revisions[1], Options{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Dir == second.Dir {
		t.Fatalf("two jobs share %q", first.Dir)
	}
	for lease, want := range map[Lease]string{first: revisions[0], second: revisions[1]} {
		head, err := manager.git(context.Background(), lease.Dir, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if head != want {
			t.Fatalf("%s is at %s, want %s", lease.Dir, head, want)
		}
	}
	info, err := os.Stat(filepath.Join(first.Dir, ".git"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected a linked worktree, got %v %v", info, err)
	}
}

func TestAcquireNeverAdoptsAnotherJob(t *testing.T) {
	repo, revisions := gitRepo(t)
	manager := New(filepath.Join(t.TempDir(), "workspaces"), repo)
	lease, err := manager.Acquire(context.Background(), Health, "attempt", revisions[0], Options{})
	if err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(lease.Dir, "leftover.txt")
	if err := os.WriteFile(leftover, []byte("another job's work"), 0600); err != nil {
		t.Fatal(err)
	}
	// A second acquire without Reuse is a new job, even when it reuses the ID.
	again, err := manager.Acquire(context.Background(), Health, "attempt", revisions[1], Options{})
	if err != nil {
		t.Fatal(err)
	}
	if again.Dir != lease.Dir {
		t.Fatalf("workspace moved from %q to %q", lease.Dir, again.Dir)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("new job inherited %s: %v", leftover, err)
	}
	head, err := manager.git(context.Background(), again.Dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if head != revisions[1] {
		t.Fatalf("workspace is at %s, want %s", head, revisions[1])
	}
	// A directory with no owner file is not adopted either.
	if err := os.MkdirAll(filepath.Join(manager.Root, string(Health), "foreign"), 0755); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(manager.Root, string(Health), "foreign", "foreign.txt")
	if err := os.WriteFile(foreign, []byte("unowned"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Acquire(context.Background(), Health, "foreign", revisions[0], Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(foreign); !os.IsNotExist(err) {
		t.Fatalf("unowned workspace was adopted: %v", err)
	}
}

func TestReuseResetsTrackedFilesAndKeepsTheSetupCache(t *testing.T) {
	repo, revisions := gitRepo(t)
	manager := New(filepath.Join(t.TempDir(), "workspaces"), repo)
	first, err := manager.Acquire(context.Background(), Setup, "cache", revisions[0], Options{Reuse: true, KeepUntracked: true})
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(first.Dir, "cache.bin")
	if err := os.WriteFile(cache, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Dir, "README.md"), []byte("edited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := manager.Acquire(context.Background(), Setup, "cache", revisions[1], Options{Reuse: true, KeepUntracked: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Dir != first.Dir {
		t.Fatalf("setup workspace moved from %q to %q", first.Dir, second.Dir)
	}
	if data, err := os.ReadFile(cache); err != nil || string(data) != "keep me" {
		t.Fatalf("setup cache was removed: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(second.Dir, "README.md")); err != nil || string(data) != "two\n" {
		t.Fatalf("tracked edits survived the reset: %q %v", data, err)
	}
}

func TestDropAndPruneRemoveOnlyEphemeralWorkspaces(t *testing.T) {
	repo, revisions := gitRepo(t)
	manager := New(filepath.Join(t.TempDir(), "workspaces"), repo)
	ctx := context.Background()
	health, err := manager.Acquire(ctx, Health, "attempt", revisions[0], Options{})
	if err != nil {
		t.Fatal(err)
	}
	repair, err := manager.Acquire(ctx, ReleaseRepair, "round", revisions[0], Options{})
	if err != nil {
		t.Fatal(err)
	}
	setup, err := manager.Acquire(ctx, Setup, "cache", revisions[0], Options{Reuse: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Drop(ctx, health); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(health.Dir); !os.IsNotExist(err) {
		t.Fatalf("dropped workspace still exists: %v", err)
	}
	if err := manager.Prune(ctx, Health, ReleaseRepair); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(repair.Dir); !os.IsNotExist(err) {
		t.Fatalf("pruned release repair still exists: %v", err)
	}
	if _, err := os.Stat(setup.Dir); err != nil {
		t.Fatalf("persistent setup workspace was pruned: %v", err)
	}
	list, err := manager.git(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(list, health.Dir) || strings.Contains(list, repair.Dir) {
		t.Fatalf("Git still registers a removed workspace:\n%s", list)
	}
}

func TestPruneClearsARegistrationWhoseDirectoryIsGone(t *testing.T) {
	repo, revisions := gitRepo(t)
	manager := New(filepath.Join(t.TempDir(), "workspaces"), repo)
	ctx := context.Background()
	lease, err := manager.Acquire(ctx, Health, "gone", revisions[0], Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash or an external rm: the Git registration survives the
	// directory that named it.
	if err := os.RemoveAll(lease.Dir); err != nil {
		t.Fatal(err)
	}
	if err := manager.Prune(ctx, Health); err != nil {
		t.Fatal(err)
	}
	list, err := manager.git(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(list, lease.Dir) {
		t.Fatalf("prune left an orphaned registration:\n%s", list)
	}
}

func TestPruneWorksBeforeTheRepositoryExists(t *testing.T) {
	root := t.TempDir()
	manager := New(root, filepath.Join(t.TempDir(), "not-cloned-yet"))
	stale := filepath.Join(root, string(Health), "stale")
	if err := os.MkdirAll(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "leftover"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Prune(context.Background(), Health); err != nil {
		t.Fatalf("first-run prune failed without a managed repository: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale workspace survived: %v", err)
	}
}
