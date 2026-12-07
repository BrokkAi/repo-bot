package releasebot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pendingState saves a job whose baseline is f.head, the branch's current tip,
// so tests can change the branch and observe what the next cycle does with it.
func pendingState(t *testing.T, f *fixture, job *Job) {
	t.Helper()
	cfg := f.engine.config
	s := &State{Format: 1, Remote: cfg.Remote, Branch: cfg.Branch, Directory: cfg.Directory, Released: f.head, ReleasedAt: f.now.Add(-time.Hour), Job: job}
	if err := writeState(cfg, s); err != nil {
		t.Fatal(err)
	}
}

func TestPendingReleaseDroppedWhenANewerTagLands(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.engine.config.Triage = false
	f.engine.agent = scriptedAgent(func(context.Context, string) (Result, error) {
		t.Fatal("a superseded release must not run the agent")
		return Result{}, nil
	})
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	// Somebody else publishes a release after the target was frozen.
	writeTestFile(t, filepath.Join(f.source, "later"), "later")
	localGit(t, f.source, "add", "later")
	localGit(t, f.source, "commit", "-m", "later release")
	later := localGit(t, f.source, "rev-parse", "HEAD")
	localGit(t, f.source, "push", "origin", "master")
	localGit(t, f.source, "tag", "v1.1.0", later)
	localGit(t, f.source, "push", "origin", "v1.1.0")
	pendingState(t, f, &Job{Target: f.head, Started: f.now.Add(-time.Hour), Phase: "preflight", Tries: 1})
	if err := f.engine.cycle(ctx, false); err != nil {
		t.Fatal(err)
	}
	if s := fixtureState(t, f); s.Job != nil {
		t.Fatalf("job for a superseded target survived: %+v", s.Job)
	}
}

func TestPendingReleaseDroppedWhenItOutlivesJobMaxAge(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.engine.config.Triage = false
	f.engine.agent = scriptedAgent(func(context.Context, string) (Result, error) {
		t.Fatal("an expired release must not run the agent")
		return Result{}, nil
	})
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	pendingState(t, f, &Job{Target: f.head, Started: f.now.Add(-49 * time.Hour), Phase: "preflight", Tries: 2})
	if err := f.engine.cycle(ctx, false); err != nil {
		t.Fatal(err)
	}
	if s := fixtureState(t, f); s.Job != nil {
		t.Fatalf("expired job survived: %+v", s.Job)
	}
}

func TestSupersededByTagIgnoresIncludedAndForeignTags(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	base := localGit(t, f.source, "rev-parse", "HEAD~1")
	localGit(t, f.source, "tag", "v0.9.0", base)
	localGit(t, f.source, "push", "origin", "v0.9.0")
	if reason := f.engine.supersededByTag(ctx, &Job{Target: f.head}); reason != "" {
		t.Fatalf("a tag the target already contains superseded the job: %s", reason)
	}
	// A tag on a commit outside the covered branch says nothing about it.
	localGit(t, f.source, "switch", "-c", "other")
	writeTestFile(t, filepath.Join(f.source, "other"), "other")
	localGit(t, f.source, "add", "other")
	localGit(t, f.source, "commit", "-m", "other line")
	localGit(t, f.source, "tag", "v9.9.9")
	localGit(t, f.source, "push", "origin", "v9.9.9")
	localGit(t, f.source, "switch", "master")
	if err := f.engine.git.fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if reason := f.engine.supersededByTag(ctx, &Job{Target: f.head}); reason != "" {
		t.Fatalf("a tag outside the branch superseded the job: %s", reason)
	}
}

func TestNewJobStartsAtTheProvedCommit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.engine.config.Triage = false
	f.engine.agent = scriptedAgent(func(context.Context, string) (Result, error) {
		return Result{}, errors.New("stop after the target was frozen")
	})
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	proved := localGit(t, f.source, "rev-parse", "HEAD~1")
	f.engine.config.Target = proved
	cfg := f.engine.config
	s := &State{Format: 1, Remote: cfg.Remote, Branch: cfg.Branch, Directory: cfg.Directory, Released: proved, ReleasedAt: f.now.Add(-25 * time.Hour)}
	if err := writeState(cfg, s); err != nil {
		t.Fatal(err)
	}
	// The cadence is due; the job must start at the proved commit, not the
	// branch head that kept moving.
	if err := f.engine.cycle(ctx, false); err != nil && !strings.Contains(err.Error(), "stop after") {
		t.Fatal(err)
	}
	s = fixtureState(t, f)
	if s.Job == nil || s.Job.Target != proved {
		t.Fatalf("job did not freeze the proved commit: %+v", s.Job)
	}
	if head := localGit(t, cfg.Directory, "rev-parse", "HEAD"); head != proved {
		t.Fatalf("preparation started at %s, want %s", head, proved)
	}
}

func TestNewJobDiscardsLeftoverEdits(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.engine.config.Triage = false
	f.engine.agent = scriptedAgent(func(context.Context, string) (Result, error) {
		return Result{}, errors.New("stop after the target was frozen")
	})
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	proved := localGit(t, f.source, "rev-parse", "HEAD~1")
	f.engine.config.Target = proved
	cfg := f.engine.config
	leftover := filepath.Join(cfg.Directory, "leftover")
	writeTestFile(t, leftover, "stale preparation")
	s := &State{Format: 1, Remote: cfg.Remote, Branch: cfg.Branch, Directory: cfg.Directory, Released: proved, ReleasedAt: f.now.Add(-25 * time.Hour)}
	if err := writeState(cfg, s); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.cycle(ctx, false); err != nil && !strings.Contains(err.Error(), "stop after") {
		t.Fatal(err)
	}
	s = fixtureState(t, f)
	if s.Job == nil || s.Job.Target != proved {
		t.Fatalf("leftover edits blocked the new job: %+v", s.Job)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatal("edits from an abandoned job survived into the new one")
	}
}
