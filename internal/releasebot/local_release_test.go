package releasebot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A release branch is the release. Local unreleased work and the version bump
// stay on it and are published from it; the configured branch is not updated
// until after publication.
func TestLocalUnreleasedCommitsAreReleasedFromTheReleaseBranch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	base := f.head
	remoteHead := localGit(t, f.source, "rev-parse", "master")
	s := &State{Format: 1, Remote: f.engine.config.Remote, Branch: "master", Directory: f.engine.config.Directory, Released: base, ReleasedAt: f.now}
	if err := writeState(f.engine.config, s); err != nil {
		t.Fatal(err)
	}
	dir := f.engine.config.Directory
	writeTestFile(t, filepath.Join(dir, "fix"), "unreleased repair")
	localGit(t, dir, "add", "fix")
	localGit(t, dir, "commit", "-m", "repair left after release")
	localHead := localGit(t, dir, "rev-parse", "HEAD")
	var planCommit, workBranch string
	calls := 0
	f.engine.agent = scriptedAgent(func(ctx context.Context, prompt string) (Result, error) {
		calls++
		if strings.HasPrefix(prompt, "# Publishability") {
			job := fixtureState(t, f).Job
			workBranch = job.WorkBranch
			if workBranch == "" {
				t.Fatal("preparation has no release branch")
			}
			if current := localGit(t, dir, "branch", "--show-current"); current != workBranch {
				t.Fatalf("preparation is on %q, not the release branch %q", current, workBranch)
			}
			if got := localGit(t, dir, "show", "HEAD:fix"); got != "unreleased repair" {
				t.Fatalf("the release branch lost the local repair: %q", got)
			}
			// The version bump belongs on the release branch. It is not merged
			// into master before publication.
			writeTestFile(t, filepath.Join(dir, "VERSION"), "1.0.0")
			localGit(t, dir, "add", "VERSION")
			localGit(t, dir, "commit", "-m", "release version bump")
			planCommit = localGit(t, dir, "rev-parse", "HEAD")
			localGit(t, dir, "push", "origin", workBranch)
			f.head = planCommit
			plan := f.plan()
			plan.Commit = planCommit
			return Result{Status: "ready", Plan: plan}, nil
		}
		return f.published(t, true), nil
	})
	f.now = f.now.Add(25 * time.Hour)
	if err := f.engine.cycle(ctx, false); err != nil {
		t.Fatal(err)
	}
	s = fixtureState(t, f)
	if calls != 2 || s.Job != nil || s.Released != planCommit || s.Released == localHead || s.Released == base {
		t.Fatalf("release branch work was not released: calls=%d state=%+v", calls, s)
	}
	if got := localGit(t, f.source, "rev-parse", "master"); got != remoteHead {
		t.Fatalf("the configured branch moved before the merge-back: %s, want %s", got, remoteHead)
	}
	if got := localGit(t, f.engine.config.Remote, "show", planCommit+":fix"); got != "unreleased repair" {
		t.Fatalf("released commit lost the local repair: %q", got)
	}
	if got := localGit(t, f.engine.config.Remote, "rev-parse", "refs/heads/"+workBranch); got != planCommit {
		t.Fatalf("release branch is at %s, want %s", got, planCommit)
	}
}

// A prepared release branch is publishable without being merged into the
// configured branch first. The merge-back is a post-publication step.
func TestUnmergedReleaseBranchCanPublish(t *testing.T) {
	f := newFixture(t)
	remoteHead := localGit(t, f.source, "rev-parse", "master")
	var planCommit, workBranch string
	calls := 0
	f.engine.agent = scriptedAgent(func(ctx context.Context, prompt string) (Result, error) {
		calls++
		if strings.HasPrefix(prompt, "# Publishability") {
			job := fixtureState(t, f).Job
			workBranch = job.WorkBranch
			dir := f.engine.config.Directory
			if current := localGit(t, dir, "branch", "--show-current"); current != workBranch {
				t.Fatalf("preparation is on %q, not %q", current, workBranch)
			}
			localGit(t, dir, "commit", "--allow-empty", "-m", "release branch preparation")
			planCommit = localGit(t, dir, "rev-parse", "HEAD")
			localGit(t, dir, "push", "origin", workBranch)
			f.head = planCommit
			plan := f.plan()
			plan.Commit = planCommit
			return Result{Status: "ready", Plan: plan}, nil
		}
		return f.published(t, true), nil
	})
	f.now = f.now.Add(25 * time.Hour)
	if err := f.engine.cycle(context.Background(), false); err != nil {
		t.Fatalf("an unmerged release branch was not publishable: %v", err)
	}
	s := fixtureState(t, f)
	if calls != 2 || s.Released != planCommit {
		t.Fatalf("calls=%d state=%+v", calls, s)
	}
	if got := localGit(t, f.source, "rev-parse", "master"); got != remoteHead {
		t.Fatalf("publication moved the configured branch: %s, want %s", got, remoteHead)
	}
	if got := localGit(t, f.engine.config.Remote, "rev-parse", "refs/heads/"+workBranch); got != planCommit {
		t.Fatalf("release branch is at %s, want %s", got, planCommit)
	}
}
