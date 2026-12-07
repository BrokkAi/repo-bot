package repobot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/repo-bot/internal/workspace"
)

type verdict struct {
	result Checks
	err    error
	reads  int
}

func (v *verdict) checks(context.Context, string) (Checks, error) {
	v.reads++
	return v.result, v.err
}

type agentFunc func(context.Context, string) (string, error)

func (f agentFunc) Execute(ctx context.Context, prompt string) (string, error) { return f(ctx, prompt) }

const failingHead = "1111111111111111111111111111111111111111"

func TestGreenBranchSpendsNoAttemptAndForgetsAnOlderFailure(t *testing.T) {
	cfg := testWorkspace(t)
	if err := writeState(cfg, &State{Head: failingHead, Attempts: 3, Failure: "gave up"}); err != nil {
		t.Fatal(err)
	}
	called := false
	agent := agentFunc(func(context.Context, string) (string, error) { called = true; return "", nil })
	health, err := assess(context.Background(), cfg, &verdict{result: Checks{State: healthGreen}}, agent, failingHead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthGreen || called {
		t.Fatalf("a green branch must not start an agent: %+v", health)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Head != "" || saved.Attempts != 0 {
		t.Fatalf("a healthy branch must leave no spent budget behind: %+v", saved)
	}
}

func TestPendingChecksAreNotRepaired(t *testing.T) {
	cfg := testWorkspace(t)
	agent := agentFunc(func(context.Context, string) (string, error) {
		t.Fatal("a branch whose checks are still running must not be repaired")
		return "", nil
	})
	health, err := assess(context.Background(), cfg, &verdict{result: Checks{State: healthPending}}, agent, failingHead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthPending {
		t.Fatalf("unexpected health %+v", health)
	}
}

func TestRepairBudgetIsSpentPerFailure(t *testing.T) {
	cfg := testWorkspace(t)
	origin, head := originRepository(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.MaxRepairs = 2
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	attempts := 0
	agent := agentFunc(func(context.Context, string) (string, error) {
		attempts++
		return "", errors.New("agent gave up")
	})
	for i := 1; i <= 2; i++ {
		health, err := assess(context.Background(), cfg, red, agent, head, nil)
		if err != nil {
			t.Fatal(err)
		}
		if health.State != healthRed || health.Attempts != i {
			t.Fatalf("attempt %d reported %+v", i, health)
		}
	}
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthUnrepairable || attempts != 2 {
		t.Fatalf("an exhausted budget must stop the agent: %+v after %d attempts", health, attempts)
	}
	if !strings.Contains(health.Detail, "agent gave up") {
		t.Fatalf("the operator must be told why: %q", health.Detail)
	}
	// The same failure on a newer revision is the same problem, not a new
	// budget.
	other := commitTo(t, origin, "Second commit")
	health, err = assess(context.Background(), cfg, red, agent, other, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthUnrepairable || attempts != 2 {
		t.Fatalf("a new head with the same failure must keep the budget: %+v after %d attempts", health, attempts)
	}
	// A different failure is a new problem and starts its own budget.
	redLint := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "lint", Conclusion: "failure"}}}}
	third := commitTo(t, origin, "Third commit")
	health, err = assess(context.Background(), cfg, redLint, agent, third, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRed || health.Attempts != 1 || attempts != 3 {
		t.Fatalf("a different failure must get a fresh budget: %+v after %d attempts", health, attempts)
	}
}

func TestStaleHeadIsSupersededWithoutStartingTheAgent(t *testing.T) {
	cfg := testWorkspace(t)
	origin, head := originRepository(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	_ = commitTo(t, origin, "Branch moved")
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	called := false
	agent := agentFunc(func(context.Context, string) (string, error) {
		called = true
		return "", nil
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("an agent must not start for a head the branch has already moved past")
	}
	if health.State != healthRed || health.Attempts != 0 || !strings.Contains(health.Detail, "superseded") {
		t.Fatalf("stale head health = %+v", health)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.Attempts != 0 || saved.Signature == "" {
		t.Fatalf("a superseded preflight must refund the attempt: %+v", saved)
	}
}

func TestHeadMovedDuringRepairIsNotPushed(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	var moved string
	agent := agentFunc(func(context.Context, string) (string, error) {
		moved = commitTo(t, origin, "Moved during repair")
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0o600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRed || health.Pushed != "" || !strings.Contains(health.Detail, "superseded the verified repair") {
		t.Fatalf("late movement health = %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != moved {
		t.Fatalf("a stale repair was pushed: branch at %s, want %s", published, moved)
	}
	if saved, err := ReadState(cfg); err != nil || saved == nil || saved.Attempts != 1 {
		t.Fatalf("late movement state = %+v, error = %v", saved, err)
	}
}

func TestBranchMovementCancelsAnInFlightRepair(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	cfg.Poll = Duration(10 * time.Millisecond)
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	var moved string
	agent := agentFunc(func(ctx context.Context, _ string) (string, error) {
		moved = commitTo(t, origin, "Green commits landed during repair")
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
			t.Fatal("a repair of a superseded revision was not canceled")
			return "", nil
		}
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRed || health.Pushed != "" || !strings.Contains(health.Detail, "superseded") {
		t.Fatalf("in-flight movement = %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != moved {
		t.Fatalf("a stale repair was published: branch at %s, want %s", published, moved)
	}
	if saved, err := ReadState(cfg); err != nil || saved == nil || saved.Attempts != 1 {
		t.Fatalf("in-flight movement state = %+v, error = %v", saved, err)
	}
}

func TestUnchangedBranchDoesNotCancelARepair(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	cfg.Poll = Duration(5 * time.Millisecond)
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	agent := agentFunc(func(context.Context, string) (string, error) {
		// Give the head watcher time to read the remote more than once while
		// the branch stays exactly where the repair started.
		time.Sleep(30 * time.Millisecond)
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0o600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || !SHA(health.Pushed) {
		t.Fatalf("an unchanged branch must not cancel a repair: %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != health.Pushed {
		t.Fatalf("branch is at %s, expected the repair %s", published, health.Pushed)
	}
}

func TestARepairDoesNotCancelItsOwnPublish(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	cfg.Poll = Duration(5 * time.Millisecond)
	// The post-receive hook runs after the push updates the branch but before
	// git push returns. Watching the branch during that window used to make
	// the repair mistake its own commit for a competing one and cancel its
	// own push.
	hook := filepath.Join(origin, ".git", "hooks", "post-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nsleep 0.2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	agent := agentFunc(func(context.Context, string) (string, error) {
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0o600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || !SHA(health.Pushed) {
		t.Fatalf("a repair that publishes its own commit must not be canceled: %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != health.Pushed {
		t.Fatalf("branch is at %s, expected the repair %s", published, health.Pushed)
	}
}

func TestPRModePublishesAPullRequest(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	cfg.RepairMode = "pr"
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	gh := filepath.Join(bin, "gh")
	script := `#!/bin/sh
case "$1 $2" in
  "pr list") exit 0 ;;
  "pr create") echo "https://example.test/pr/7"; exit 0 ;;
esac
exit 1
`
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	agent := agentFunc(func(context.Context, string) (string, error) {
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0o600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || health.Pushed != "https://example.test/pr/7" {
		t.Fatalf("PR repair = %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != head {
		t.Fatalf("PR mode must not fast-forward main: %s", published)
	}
	branches := gitOutput(t, origin, "show-ref", "--heads")
	if !strings.Contains(branches, "refs/heads/repo-bot/repair-") {
		t.Fatalf("repair branch was not pushed: %s", branches)
	}
	if saved, err := ReadState(cfg); err != nil || saved == nil || saved.Pushed != health.Pushed {
		t.Fatalf("PR state = %+v, error = %v", saved, err)
	}
}

func TestProtectedBranchEndsTheRepairRatherThanRetrying(t *testing.T) {
	cfg := testWorkspace(t)
	origin, head := originRepository(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.MaxRepairs = 3
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	agent := agentFunc(func(context.Context, string) (string, error) {
		return "", errors.New("publish repair: GH006: Protected branch update failed")
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthUnrepairable {
		t.Fatalf("a push the repository itself refuses cannot be retried into success: %+v", health)
	}
}

func TestInventoryOnlyConfigurationReportsWithoutRepairing(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Agent.Command = nil
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	health, err := assess(context.Background(), cfg, red, nil, failingHead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRed || health.Failing[0] != "build" {
		t.Fatalf("unexpected health %+v", health)
	}
	if saved, _ := ReadState(cfg); saved != nil {
		t.Fatal("reporting a failure must not spend a repair budget")
	}
}

// TestRepairPublishesAVerifiedFixOntoTheBranch drives the whole duty against a
// real repository: the agent's edit is committed on the exact failing revision
// and fast-forwarded onto the branch only after verification passes.
func TestRepairPublishesAVerifiedFixOntoTheBranch(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	var seen string
	agent := agentFunc(func(_ context.Context, prompt string) (string, error) {
		seen = prompt
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || !SHA(health.Pushed) {
		t.Fatalf("a verified repair must be published: %+v", health)
	}
	if !strings.Contains(seen, "build") {
		t.Fatal("the agent must be told which check failed")
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != health.Pushed {
		t.Fatalf("branch is at %s, expected the repair %s", published, health.Pushed)
	}
	if parent := gitOutput(t, origin, "rev-parse", "refs/heads/main^"); parent != head {
		t.Fatalf("the repair must sit on the failing revision %s, not %s", head, parent)
	}
}

func TestRunRepairsTheResolvedDefaultBranch(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = ""
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	answers := repositoryAnswers()
	answers["repos/acme/orchard/branches/main"] = `{"commit":{"sha":"` + head + `"}}`
	answers["*/check-runs\\?*"] = `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"failure"}]}`
	answers["*/commits/*/status"] = `{"state":"success","statuses":[]}`
	fakeGitHub(t, answers)
	agent := agentFunc(func(_ context.Context, prompt string) (string, error) {
		if !strings.Contains(prompt, "main") {
			t.Fatal("repair prompt omitted the resolved branch")
		}
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0600)
	})
	result, err := Run(t.Context(), cfg, Request{}, agent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Health == nil || result.Health.State != healthRepaired || !SHA(result.Health.Pushed) {
		t.Fatalf("default branch repair = %+v", result.Health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != result.Health.Pushed {
		t.Fatalf("default branch at %s, expected %s", published, result.Health.Pushed)
	}
	cfg.Branch = "main"
	if saved, err := ReadState(cfg); err != nil || saved == nil || saved.Attempts != 1 || saved.Pushed != result.Health.Pushed {
		t.Fatalf("repair state = %+v, error = %v", saved, err)
	}
}

func TestUnverifiedRepairIsNotPublished(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	cfg.Verify = []string{"false"}
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	agent := agentFunc(func(context.Context, string) (string, error) {
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("repaired\n"), 0600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRed || health.Pushed != "" {
		t.Fatalf("a repair that fails verification must stay unpublished: %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != head {
		t.Fatalf("branch moved to %s despite failed verification", published)
	}
}

func TestAgentThatChangesNothingPublishesNothing(t *testing.T) {
	origin, head := originRepository(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.GitHub.Repo = "acme/orchard"
	red := &verdict{result: Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}}
	agent := agentFunc(func(context.Context, string) (string, error) { return "nothing to do", nil })
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRed || health.Pushed != "" {
		t.Fatalf("unexpected health %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != head {
		t.Fatalf("branch moved to %s without a repair", published)
	}
}

func originRepository(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "origin")
	git(t, "", "init", "--initial-branch=main", dir)
	git(t, dir, "config", "user.email", "origin@example.test")
	git(t, dir, "config", "user.name", "Origin")
	git(t, dir, "config", "receive.denyCurrentBranch", "ignore")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("orchard\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "--all")
	git(t, dir, "commit", "--message", "First commit")
	return dir, gitOutput(t, dir, "rev-parse", "HEAD")
}

// commitTo adds one commit to the origin's branch and returns its revision.
func commitTo(t *testing.T, origin, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(origin, strings.ReplaceAll(message, " ", "-")+".txt"), []byte(message+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, origin, "add", "--all")
	git(t, origin, "commit", "--message", message)
	return gitOutput(t, origin, "rev-parse", "HEAD")
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	gitOutput(t, dir, args...)
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestPRModeRepairSurvivesBranchMovement pins the policy that matters for a
// fast-moving branch: a pull request names the revision it fixes, so unrelated
// commits landing during the attempt must not cancel it. The next observation
// starts a fresh repair if the new head fails differently.
func TestPRModeRepairSurvivesBranchMovement(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	ghDir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *"pr list"*) echo "" ;;
  *"pr create"*) echo "https://github.com/acme/orchard/pull/7" ;;
  *) echo "unexpected gh: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	red := &verdict{result: failingBuild()}
	moved := ""
	agent := agentFunc(func(context.Context, string) (string, error) {
		moved = commitTo(t, origin, "Unrelated change during the repair")
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("fixed\n"), 0600)
	})
	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || health.Pushed != "https://github.com/acme/orchard/pull/7" {
		t.Fatalf("PR repair did not survive the base moving: %+v", health)
	}
	if got := gitOutput(t, origin, "rev-parse", "refs/heads/main"); got != moved {
		t.Fatalf("base is at %s, want %s", got, moved)
	}
	refs := gitOutput(t, origin, "for-each-ref", "--format=%(refname:short)", "refs/heads/repo-bot/")
	if !strings.Contains(refs, "repo-bot/repair-") {
		t.Fatalf("repair branch was not pushed: %q", refs)
	}
}
