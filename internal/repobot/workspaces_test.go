package repobot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEphemeralCheckoutsAreRemovedOnStartupButTheSetupCacheIsKept(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.WorkspaceDirectory = filepath.Join(t.TempDir(), "workspaces")
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := (checkout{config: cfg}).open(ctx); err != nil {
		t.Fatal(err)
	}
	repair := filepath.Join(cfg.Directory+"-repairs", "branch")
	setup := filepath.Join(cfg.Directory+"-setup", "job")
	for _, dir := range []string{repair, setup} {
		git(t, cfg.Directory, "worktree", "add", "--detach", "--", dir, head)
		if err := writeFile(filepath.Join(dir, "leftover.txt"), "old workspace"); err != nil {
			t.Fatal(err)
		}
	}
	release := filepath.Join(cfg.WorkspaceDirectory, "release")
	if err := os.MkdirAll(release, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(release, "leftover.txt"), "release workspace"); err != nil {
		t.Fatal(err)
	}
	legacyRelease := cfg.Directory + "-release"
	if err := os.MkdirAll(legacyRelease, 0700); err != nil {
		t.Fatal(err)
	}
	lock := cfg.Directory + "-release.release-bot.lock"
	if err := writeFile(lock, ""); err != nil {
		t.Fatal(err)
	}
	setupCache := filepath.Join(cfg.WorkspaceDirectory, "setup", "cache")
	if err := os.MkdirAll(setupCache, 0700); err != nil {
		t.Fatal(err)
	}

	resetEphemeralCheckouts(ctx, cfg, nil)
	for _, path := range []string{release, legacyRelease, cfg.Directory + "-repairs", cfg.Directory + "-setup", lock} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("ephemeral path %s survived: %v", path, err)
		}
	}
	if _, err := os.Stat(setupCache); err != nil {
		t.Fatalf("setup cache was removed: %v", err)
	}
	list := gitOutput(t, cfg.Directory, "worktree", "list", "--porcelain")
	for _, dir := range []string{repair, setup} {
		if strings.Contains(list, dir) {
			t.Fatalf("Git still registers legacy workspace %s:\n%s", dir, list)
		}
	}
}
