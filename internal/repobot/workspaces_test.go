package repobot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyDerivedWorkspacesAreRemoved(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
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
	removeLegacyWorkspaces(ctx, cfg, nil)
	for _, dir := range []string{cfg.Directory + "-repairs", cfg.Directory + "-setup"} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("legacy workspace %s survived: %v", dir, err)
		}
	}
	list := gitOutput(t, cfg.Directory, "worktree", "list", "--porcelain")
	for _, dir := range []string{repair, setup} {
		if strings.Contains(list, dir) {
			t.Fatalf("Git still registers legacy workspace %s:\n%s", dir, list)
		}
	}
}
