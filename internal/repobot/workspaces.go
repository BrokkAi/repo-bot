package repobot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/repo-bot/internal/workspace"
)

// workspaceManager returns the allocator for this bot's job checkouts. The
// managed checkout at Directory stays the Git object store; jobs run in
// dedicated worktrees under WorkspaceDirectory.
func workspaceManager(cfg Config) *workspace.Manager {
	return workspace.New(workspaceRoot(cfg), cfg.Directory)
}

// workspaceRoot is where job checkouts live. A configuration that names none
// keeps them under the private state directory.
func workspaceRoot(cfg Config) string {
	if cfg.WorkspaceDirectory != "" {
		return cfg.WorkspaceDirectory
	}
	return filepath.Join(cfg.StateDirectory, "workspaces")
}

// removeLegacyWorkspaces deletes the per-duty directories older versions
// derived from the managed checkout. The release checkout is migrated with its
// state separately; these held only a setup cache and health repair worktrees,
// which the per-job model treats as discardable. Registrations left in the
// managed repository are pruned once the directories are gone.
func removeLegacyWorkspaces(ctx context.Context, cfg Config, log *slog.Logger) {
	removed := false
	for _, path := range []string{cfg.Directory + "-repairs", cfg.Directory + "-setup"} {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			if log != nil {
				log.Warn("Could not remove legacy job workspace", "path", path, "error", err)
			}
			continue
		}
		removed = true
		if log != nil {
			log.Info("Removed legacy job workspace", "path", path)
		}
	}
	if !removed {
		return
	}
	if _, err := os.Stat(cfg.Directory); err != nil {
		return
	}
	if _, err := (checkout{config: cfg}).git(ctx, "worktree", "prune"); err != nil && log != nil {
		log.Warn("Could not prune legacy worktree registrations", "error", err)
	}
}
