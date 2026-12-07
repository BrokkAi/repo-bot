package repobot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/repo-bot/internal/osrun"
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

// resetEphemeralCheckouts removes every checkout that must not survive a
// process restart, including the release engine's working copy and the
// per-duty directories older builds derived from the managed checkout. The
// durable record of a job is its state and the branches pushed to the remote,
// not a half-edited tree. The setup cache under the new workspace root is kept.
func resetEphemeralCheckouts(ctx context.Context, cfg Config, log *slog.Logger) {
	paths := []string{
		filepath.Join(workspaceRoot(cfg), "release"),
		cfg.Directory + "-release",
		cfg.Directory + "-repairs",
		cfg.Directory + "-setup",
	}
	removed := false
	for _, path := range paths {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			if log != nil {
				log.Warn("Could not remove ephemeral job workspace", "path", path, "error", err)
			}
			continue
		}
		removed = true
		if log != nil {
			log.Info("Removed ephemeral job workspace", "path", path)
		}
	}
	// The old release lock belonged to the legacy checkout path. The engine
	// takes a lock on its current path, so this one has no owner.
	_ = os.Remove(cfg.Directory + "-release.release-bot.lock")
	if !removed {
		return
	}
	pruneWorktrees(ctx, cfg.Directory, log)
	pruneWorktrees(ctx, filepath.Join(cfg.StateDirectory, "release", "repository.git"), log)
}

// pruneWorktrees drops registrations whose checkout has been removed. A
// missing repository is not an error: a fresh install has nothing to prune.
func pruneWorktrees(ctx context.Context, repository string, log *slog.Logger) {
	if _, err := os.Stat(repository); err != nil {
		return
	}
	env := map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	// A managed checkout has a .git entry (directory or gitfile) and is pruned
	// from inside it. The release engine's private repository is bare and is
	// addressed by --git-dir.
	var (
		err  error
		args = []string{"git"}
	)
	if _, gitErr := os.Stat(filepath.Join(repository, ".git")); gitErr == nil {
		_, err = osrun.Run(ctx, repository, env, append(args, "worktree", "prune")...)
	} else {
		_, err = osrun.Run(ctx, "", env, append(args, "--git-dir", repository, "worktree", "prune")...)
	}
	if err != nil && log != nil {
		log.Warn("Could not prune ephemeral worktree registrations", "repository", repository, "error", err)
	}
}
