package repobot

import (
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
