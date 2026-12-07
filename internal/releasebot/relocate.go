package releasebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BrokkAi/repo-bot/internal/osrun"
)

// RelocateWorktree moves this engine's checkout from oldDirectory to the
// directory named by cfg, updating the saved state so a pending release resumes
// in the new place. It is for an engine that is not running: the caller must
// hold the bot's own lock and call it before starting a release cycle.
//
// It returns false when there is nothing to move. A state that belongs to a
// different directory than oldDirectory is refused rather than guessed at.
func RelocateWorktree(ctx context.Context, cfg Config, oldDirectory string) (bool, error) {
	if err := cfg.Validate(); err != nil {
		return false, err
	}
	if oldDirectory == "" || oldDirectory == cfg.Directory {
		return false, nil
	}
	// The engine's own lock is on the destination directory. Taking it here
	// means a concurrent release cycle cannot start while the checkout and its
	// state are being moved.
	unlock, err := lockConfig(cfg)
	if err != nil {
		return false, err
	}
	defer unlock()
	data, err := os.ReadFile(filepath.Join(cfg.StateDirectory, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return false, fmt.Errorf("invalid release state: %w", err)
	}
	if s.Format != 1 || s.Remote != cfg.Remote || s.Branch != cfg.Branch {
		return false, errors.New("release state belongs to another repository")
	}
	if s.Directory == cfg.Directory {
		return false, nil
	}
	if s.Directory != oldDirectory {
		return false, fmt.Errorf("release state belongs to %s, not %s", s.Directory, oldDirectory)
	}
	newExists := false
	if _, err := os.Stat(cfg.Directory); err == nil {
		newExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	oldExists := false
	if _, err := os.Stat(oldDirectory); err == nil {
		oldExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if newExists && oldExists {
		return false, fmt.Errorf("both %s and %s exist; refusing to guess which is the release workspace", oldDirectory, cfg.Directory)
	}
	if newExists && !oldExists {
		// The move finished but the state update did not (a crash between the
		// two). Adopt the destination only when it is demonstrably this
		// engine's checkout; otherwise a stale state could be pointed at an
		// unrelated directory.
		if err := (checkout{config: cfg}).open(ctx); err != nil {
			return false, fmt.Errorf("adopt moved release workspace %s: %w", cfg.Directory, err)
		}
		s.Directory = cfg.Directory
		if err := writeState(cfg, &s); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Directory), 0700); err != nil {
		return false, err
	}
	if oldExists {
		if info, err := os.Stat(oldDirectory); err != nil {
			return false, err
		} else if !info.IsDir() {
			return false, fmt.Errorf("release workspace %s is not a directory", oldDirectory)
		}
		gitMeta, err := os.Stat(filepath.Join(oldDirectory, ".git"))
		switch {
		case err == nil && gitMeta.Mode().IsRegular():
			// A linked worktree of the engine's private repository. Git must
			// move it so the repository's registration follows.
			repository := filepath.Join(cfg.StateDirectory, "repository.git")
			if _, err := os.Stat(repository); err != nil {
				return false, fmt.Errorf("release repository %s: %w", repository, err)
			}
			if _, err := osrun.Run(ctx, "", map[string]string{"GIT_TERMINAL_PROMPT": "0"}, "git", "--git-dir", repository, "worktree", "move", oldDirectory, cfg.Directory); err != nil {
				return false, fmt.Errorf("move release worktree %s to %s: %w", oldDirectory, cfg.Directory, err)
			}
		case err == nil:
			// A standalone clone owns its .git directory; renaming it keeps the
			// clone intact.
			if err := os.Rename(oldDirectory, cfg.Directory); err != nil {
				return false, fmt.Errorf("move release checkout %s to %s: %w", oldDirectory, cfg.Directory, err)
			}
		default:
			return false, fmt.Errorf("release workspace %s has no usable Git metadata: %w", oldDirectory, err)
		}
	}
	// No other state names the workspace, so the move is the only change.
	s.Directory = cfg.Directory
	if err := writeState(cfg, &s); err != nil {
		return false, err
	}
	return true, nil
}
