// Package workspace allocates the private checkouts that repo-bot jobs run in.
//
// The bot owns one managed Git repository and a root directory for jobs. Every
// checkout is a linked worktree of that repository at <root>/<kind>/<id>, and a
// sibling owner file records which job the directory belongs to. A new job can
// never inherit another job's edits: an unrecognized directory is removed and
// recreated, not adopted. Ephemeral kinds are pruned at startup, so a crash
// leaves no checkout that can wedge the next run.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/repo-bot/internal/osrun"
)

// Kind names the duty that owns a checkout. It is also the directory name, so
// it must be a single safe path component.
type Kind string

const (
	// Setup is the cached worktree the repository's setup steps run in. It is
	// reused across runs so a custom step can leave a cache behind.
	Setup Kind = "setup"
	// Health is one branch-health repair attempt. Each attempt gets a fresh
	// workspace and drops it when the attempt ends.
	Health Kind = "health"
	// ReleaseRepair is one repair round started by a failed release. It is
	// separate from Health because the two duties may run at the same time.
	ReleaseRepair Kind = "release-repair"
)

// Lease is one job's private checkout.
type Lease struct {
	Kind     Kind
	ID       string
	Revision string
	Dir      string
}

// Options controls what Acquire does with an existing directory.
type Options struct {
	// Reuse keeps a directory owned by the same kind and ID, resetting tracked
	// files to the requested revision. Without it an existing directory is
	// removed and recreated.
	Reuse bool
	// KeepUntracked leaves untracked files in place when a reused workspace is
	// reset. Setup uses it so a step can cache files between runs.
	KeepUntracked bool
}

// Manager hands out and reclaims workspaces under one root. Repo is the
// managed Git repository the worktrees belong to.
type Manager struct {
	Root string
	Repo string
}

// mu serializes worktree creation, removal and pruning. Managers are cheap and
// duties create their own, so a per-manager lock would not keep two concurrent
// jobs from racing on the same Git repository.
var mu sync.Mutex

func New(root, repo string) *Manager {
	return &Manager{Root: root, Repo: repo}
}

type owner struct {
	Kind     Kind      `json:"kind"`
	ID       string    `json:"id"`
	Revision string    `json:"revision"`
	Created  time.Time `json:"created"`
}

// Path returns the directory an ID maps to without touching the filesystem.
func (m *Manager) Path(kind Kind, id string) (string, error) {
	if !component(string(kind)) || !component(id) {
		return "", fmt.Errorf("invalid workspace %q/%q", kind, id)
	}
	return filepath.Join(m.Root, string(kind), id), nil
}

func component(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\`) && filepath.IsLocal(name)
}

// Acquire returns a checkout at revision for the job named by kind and id. An
// existing directory with a different owner is replaced, never adopted.
func (m *Manager) Acquire(ctx context.Context, kind Kind, id, revision string, opts Options) (Lease, error) {
	if revision == "" {
		return Lease{}, errors.New("workspace needs a revision")
	}
	dir, err := m.Path(kind, id)
	if err != nil {
		return Lease{}, err
	}
	mu.Lock()
	defer mu.Unlock()
	lease := Lease{Kind: kind, ID: id, Revision: revision, Dir: dir}

	sameOwner := false
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			if err := os.RemoveAll(dir); err != nil {
				return Lease{}, err
			}
		} else if saved, ownerErr := readOwner(ownerPath(dir)); ownerErr == nil && saved != nil &&
			saved.Kind == kind && saved.ID == id {
			sameOwner = true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Lease{}, err
	}

	if sameOwner && opts.Reuse {
		if err := m.reset(ctx, dir, revision, opts); err != nil {
			if removeErr := m.remove(ctx, dir); removeErr != nil {
				return Lease{}, fmt.Errorf("reset workspace %s: %w (also could not replace it: %v)", dir, err, removeErr)
			}
			return m.create(ctx, lease)
		}
		if err := writeOwner(ownerPath(dir), owner{Kind: kind, ID: id, Revision: revision, Created: time.Now().UTC()}); err != nil {
			return Lease{}, err
		}
		return lease, nil
	}
	if err := m.remove(ctx, dir); err != nil {
		return Lease{}, err
	}
	return m.create(ctx, lease)
}

func (m *Manager) create(ctx context.Context, lease Lease) (Lease, error) {
	if err := os.MkdirAll(filepath.Dir(lease.Dir), 0700); err != nil {
		return Lease{}, err
	}
	created := false
	defer func() {
		if created {
			return
		}
		// A worktree that was created but could not be verified or recorded
		// must not survive as an unowned directory.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = m.remove(cleanupCtx, lease.Dir)
	}()
	if _, err := m.git(ctx, m.Repo, "worktree", "add", "--detach", "--", lease.Dir, lease.Revision); err != nil {
		return Lease{}, fmt.Errorf("create workspace %s: %w", lease.Dir, err)
	}
	head, err := m.git(ctx, lease.Dir, "rev-parse", "HEAD")
	if err != nil {
		return Lease{}, err
	}
	if head != lease.Revision {
		return Lease{}, fmt.Errorf("workspace %s is at %s, not %s", lease.Dir, head, lease.Revision)
	}
	if err := writeOwner(ownerPath(lease.Dir), owner{Kind: lease.Kind, ID: lease.ID, Revision: lease.Revision, Created: time.Now().UTC()}); err != nil {
		return Lease{}, err
	}
	created = true
	return lease, nil
}

func (m *Manager) reset(ctx context.Context, dir, revision string, opts Options) error {
	if _, err := m.git(ctx, dir, "reset", "--hard", revision); err != nil {
		return err
	}
	if opts.KeepUntracked {
		return nil
	}
	_, err := m.git(ctx, dir, "clean", "-fdx")
	return err
}

// Drop removes a lease and its registration. It is safe to call on a directory
// that is already gone or was never registered.
func (m *Manager) Drop(ctx context.Context, lease Lease) error {
	mu.Lock()
	defer mu.Unlock()
	return m.remove(ctx, lease.Dir)
}

func (m *Manager) remove(ctx context.Context, dir string) error {
	_, statErr := os.Stat(dir)
	if errors.Is(statErr, os.ErrNotExist) {
		_ = os.Remove(ownerPath(dir))
		return nil
	}
	if statErr != nil {
		return statErr
	}
	// On a fresh install there is no managed repository yet, so there is no
	// registration to remove. The directory is still the bot's to discard.
	if _, err := os.Stat(m.Repo); errors.Is(err, os.ErrNotExist) {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return rmErr
		}
		_ = os.Remove(ownerPath(dir))
		return nil
	} else if err != nil {
		return err
	}
	if _, err := m.git(ctx, m.Repo, "worktree", "remove", "--force", "--", dir); err != nil {
		// A directory left by an older layout, or one whose worktree
		// registration is already gone, cannot be removed by Git. Removing the
		// tree and pruning the stale registration is the recovery.
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("remove workspace %s: %w (git: %v)", dir, rmErr, err)
		}
		if _, pruneErr := m.git(ctx, m.Repo, "worktree", "prune"); pruneErr != nil {
			return fmt.Errorf("prune worktrees after removing %s: %w", dir, pruneErr)
		}
	}
	_ = os.Remove(ownerPath(dir))
	return nil
}

// Prune removes every workspace of the given ephemeral kinds. Call it before
// starting duties: an ephemeral workspace is never part of a durable job. One
// stubborn directory does not stop the rest from being cleaned.
func (m *Manager) Prune(ctx context.Context, kinds ...Kind) error {
	mu.Lock()
	defer mu.Unlock()
	var errs []error
	for _, kind := range kinds {
		dir := filepath.Join(m.Root, string(kind))
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasSuffix(name, ".owner.json") {
				if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
				continue
			}
			if err := m.remove(ctx, filepath.Join(dir, name)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// A crash can leave a Git registration whose directory is already gone.
	// One prune at the end clears those without touching a live worktree.
	if _, err := os.Stat(m.Repo); err == nil {
		if _, pruneErr := m.git(ctx, m.Repo, "worktree", "prune"); pruneErr != nil {
			errs = append(errs, pruneErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (m *Manager) git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := osrun.Run(ctx, dir, map[string]string{"GIT_TERMINAL_PROMPT": "0"}, append([]string{"git"}, args...)...)
	return strings.TrimSpace(out), err
}

func ownerPath(dir string) string { return dir + ".owner.json" }

func readOwner(path string) (*owner, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var saved owner
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, err
	}
	return &saved, nil
}

func writeOwner(path string, saved owner) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}
