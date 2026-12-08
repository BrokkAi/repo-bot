package repobot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/releasebot"
	"github.com/BrokkAi/repo-bot/internal/workspace"
)

func TestChecksDeduplicateRerunsByLatestID(t *testing.T) {
	fakeGitHub(t, map[string]string{
		"*/check-runs\\?*": `{"total_count":3,"check_runs":[` +
			`{"id":10,"name":"build","status":"completed","conclusion":"failure","details_url":"https://github.com/acme/orchard/actions/runs/555/job/10"},` +
			`{"id":20,"name":"build","status":"completed","conclusion":"success","details_url":"https://github.com/acme/orchard/actions/runs/555/job/20"},` +
			`{"id":15,"name":"lint","status":"completed","conclusion":"success"}` +
			`]}`,
		"*/commits/*/status": `{"state":"success","statuses":[]}`,
	})
	got, err := (githubClient{config: inventoryConfig(t)}).checks(context.Background(), headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != healthGreen || len(got.Failing) != 0 {
		t.Fatalf("stale failed check run masked newer passing rerun: %+v", got)
	}
	if len(got.Passing) != 2 {
		t.Fatalf("passing checks = %v, want 2", got.Passing)
	}
}

type rerunVerdict struct {
	mu     sync.Mutex
	result Checks
	reruns []int64
}

func (r *rerunVerdict) checks(context.Context, string) (Checks, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result, nil
}

func (r *rerunVerdict) rerunFailedJobs(_ context.Context, runID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reruns = append(r.reruns, runID)
	return nil
}

func TestTransientFailureRerunsFailedJobsBeforeSpawningAgent(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}

	v := &rerunVerdict{
		result: Checks{
			State: healthRed,
			Failing: []Check{{
				Name:       "macOS CI",
				Conclusion: "timed_out",
				RunID:      999,
				JobID:      123,
			}},
		},
	}
	agentCalls := 0
	agent := agentFunc(func(context.Context, string) (string, error) {
		agentCalls++
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("ok\n"), 0600)
	})

	// Poll 1: transient failure triggers rerun-failed-jobs, NO agent invoked.
	health, err := assess(context.Background(), cfg, v, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthPending || agentCalls != 0 || len(v.reruns) != 1 || v.reruns[0] != 999 {
		t.Fatalf("first poll should rerun failed jobs without agent: health=%+v agentCalls=%d reruns=%v", health, agentCalls, v.reruns)
	}
	saved, err := ReadState(cfg)
	if err != nil || saved == nil || saved.Failures["macOS CI"] == nil || saved.Failures["macOS CI"].LastRerunRunID != 999 {
		t.Fatalf("rerun state was not persisted durably: %+v, err=%v", saved, err)
	}

	// Poll 2: same run 999 still failing -> must NOT double-rerun 999; spawns agent.
	health, err = assess(context.Background(), cfg, v, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if agentCalls != 1 || len(v.reruns) != 1 || health.State != healthRepaired {
		t.Fatalf("second poll should proceed to repair without double-rerunning: health=%+v agentCalls=%d reruns=%v", health, agentCalls, v.reruns)
	}
}

func TestTwoFailingChecksInSameWorkflowRunTriggerOnlyOneRerun(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}

	v := &rerunVerdict{
		result: Checks{
			State: healthRed,
			Failing: []Check{
				{Name: "Clippy", Conclusion: "failure", RunID: 777},
				{Name: "Linux Test", Conclusion: "failure", RunID: 777},
			},
		},
	}
	agentCalls := 0
	agent := agentFunc(func(context.Context, string) (string, error) {
		agentCalls++
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("ok\n"), 0600)
	})

	// Poll 1: triggers ONE rerun for run 777 and marks both checks.
	if _, err := assess(context.Background(), cfg, v, agent, head, nil); err != nil {
		t.Fatal(err)
	}
	if len(v.reruns) != 1 || agentCalls != 0 {
		t.Fatalf("poll 1: reruns=%v agentCalls=%d, want 1 and 0", v.reruns, agentCalls)
	}
	// Poll 2: both still fail on run 777 -> MUST NOT rerun run 777 a second time.
	if _, err := assess(context.Background(), cfg, v, agent, head, nil); err != nil {
		t.Fatal(err)
	}
	if len(v.reruns) != 1 || agentCalls != 1 {
		t.Fatalf("poll 2 must not double-rerun shared runID: reruns=%v agentCalls=%d", v.reruns, agentCalls)
	}
}

func TestMultiCommitDeterministicFailureSkipsFlakeRerun(t *testing.T) {
	origin, first := originRepository(t)
	second := commitTo(t, origin, "second commit with same bug")
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}

	// Seed state showing "build" already failed & was rerun on first commit.
	if err := writeState(cfg, &State{
		Failures: map[string]*CheckFailure{
			"build": {Check: "build", Revision: first, LastRerunRunID: 100, Reruns: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	v := &rerunVerdict{
		result: Checks{
			State:   healthRed,
			Failing: []Check{{Name: "build", Conclusion: "failure", RunID: 200}},
		},
	}
	agentCalls := 0
	agent := agentFunc(func(context.Context, string) (string, error) {
		agentCalls++
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("ok\n"), 0600)
	})
	health, err := assess(context.Background(), cfg, v, agent, second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.reruns) != 0 || agentCalls != 1 || health.State != healthRepaired {
		t.Fatalf("multi-commit failure should skip flake rerun and repair directly: reruns=%v agentCalls=%d health=%+v", v.reruns, agentCalls, health)
	}
}

func TestPerCheckBudgetsSurviveUnrelatedFlakesInPRMode(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}

	buildSig := failureSignature(Checks{Failing: []Check{{Name: "build", Conclusion: "failure"}}})
	buildBranch := "repo-bot/repair-" + short(buildSig)
	ghDir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *"pr list"*"--head ` + buildBranch + `"*) echo '[{"number":41,"url":"https://github.com/acme/orchard/pull/41","statusCheckRollup":[]}]' ;;
  *"pr list"*"--jq"*) echo "" ;;
  *"pr list"*) echo '[]' ;;
  *"pr create"*) echo "https://github.com/acme/orchard/pull/42" ;;
  *) echo "unexpected gh: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// "build" already has an open PR; "web-test" starts failing alongside it.
	if err := writeState(cfg, &State{
		Failures: map[string]*CheckFailure{
			"build": {Check: "build", Revision: head, Signature: buildSig, Attempts: 1, Pushed: "https://github.com/acme/orchard/pull/41"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	red := &verdict{result: Checks{
		State: healthRed,
		Failing: []Check{
			{Name: "build", Conclusion: "failure"},
			{Name: "web-test", Conclusion: "failure"},
		},
	}}
	var seenPrompt string
	agent := agentFunc(func(_ context.Context, prompt string) (string, error) {
		seenPrompt = prompt
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("fixed\n"), 0600)
	})

	health, err := assess(context.Background(), cfg, red, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || health.Pushed != "https://github.com/acme/orchard/pull/42" {
		t.Fatalf("second failing check did not get its own PR: %+v", health)
	}
	if !strings.Contains(seenPrompt, "web-test") || strings.Contains(seenPrompt, "### build") {
		t.Fatalf("repair prompt was not scoped to web-test:\n%s", seenPrompt)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Failures["build"] == nil || saved.Failures["build"].Attempts != 1 {
		t.Fatalf("build budget was clobbered: %+v", saved.Failures)
	}
	if saved.Failures["web-test"] == nil || saved.Failures["web-test"].Attempts != 1 {
		t.Fatalf("web-test budget was not recorded: %+v", saved.Failures)
	}
}

func TestRecoveredCheckClosesObsoleteRepairPRAndKeepsOtherFailures(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Branch = "main"
	cfg.RepairMode = "pr"

	buildSig := failureSignature(Checks{Failing: []Check{{Name: "build", Conclusion: "failure"}}})
	lintSig := failureSignature(Checks{Failing: []Check{{Name: "lint", Conclusion: "failure"}}})
	buildBranch := "repo-bot/repair-" + short(buildSig)
	ghDir := t.TempDir()
	closedLog := filepath.Join(ghDir, "closed.log")
	script := `#!/bin/sh
case "$*" in
  *"pr list"*"--head ` + buildBranch + `"*) echo '[{"number":51,"url":"https://github.com/acme/orchard/pull/51","statusCheckRollup":[]}]' ;;
  *"pr close"*) echo "$*" >> "` + closedLog + `"; exit 0 ;;
  *) echo '[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := writeState(cfg, &State{
		Failures: map[string]*CheckFailure{
			"build": {Check: "build", Signature: buildSig, Attempts: 1, Pushed: "https://github.com/acme/orchard/pull/51"},
			"lint":  {Check: "lint", Signature: lintSig, Attempts: 2, Pushed: "https://github.com/acme/orchard/pull/52"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Head is pending: "build" already passed while "lint" is still pending.
	v := &verdict{result: Checks{State: healthPending, Passing: []string{"build"}}}
	agent := agentFunc(func(context.Context, string) (string, error) {
		t.Fatal("pending head with no failure must not launch agent")
		return "", nil
	})
	if _, err := assess(context.Background(), cfg, v, agent, headSHA, nil); err != nil {
		t.Fatal(err)
	}
	closed, err := os.ReadFile(closedLog)
	if err != nil || !strings.Contains(string(closed), "51") {
		t.Fatalf("recovered check PR #51 was not closed: %q err=%v", string(closed), err)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Failures["build"] != nil {
		t.Fatalf("recovered check build was not cleared: %+v", saved.Failures)
	}
	if saved.Failures["lint"] == nil || saved.Failures["lint"].Attempts != 2 {
		t.Fatalf("unrelated failure lint was cleared: %+v", saved.Failures)
	}
}

func TestReleaseVerifyIsDecoupledFromBranchVerify(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Verify = []string{"cargo", "test"}
	cfg.Release = &ReleaseConfig{Enabled: true}
	rc, ok := releaseConfig(cfg)
	if !ok {
		t.Fatal("release config disabled")
	}
	if len(rc.Verify) != 0 {
		t.Fatalf("branch repair verify leaked into post-publication release verify: %v", rc.Verify)
	}
	cfg.Release.Verify = []string{"./scripts/verify-release.sh"}
	rc, ok = releaseConfig(cfg)
	if !ok || len(rc.Verify) != 1 || rc.Verify[0] != "./scripts/verify-release.sh" {
		t.Fatalf("explicit release.verify was not applied: %v", rc.Verify)
	}
}

func TestReleaseEscalationRepairsOnReleaseWorkBranchNotMaster(t *testing.T) {
	origin, head := originRepository(t)
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	cfg.Release = &ReleaseConfig{Enabled: true}
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	// Create a release work branch on origin at head.
	workBranch := "brb/release-escalation-test"
	git(t, origin, "branch", workBranch, head)

	rc, ok := releaseConfig(cfg)
	if !ok {
		t.Fatal("release config disabled")
	}
	if err := os.MkdirAll(rc.StateDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	// Write pending release state naming WorkBranch.
	raw := `{"format":1,"remote":"` + origin + `","branch":"main","directory":"` + rc.Directory + `","job":{"target":"` + head + `","work_branch":"` + workBranch + `","failure":"macOS build failed","phase":"preflight"}}`
	if err := os.WriteFile(filepath.Join(rc.StateDirectory, "state.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	// Verify release state reads cleanly and repairOnto pushes to workBranch, not main.
	st, err := releasebot.ReadState(rc)
	if err != nil || st == nil || st.Job == nil || st.Job.WorkBranch != workBranch {
		t.Fatalf("release state = %+v, err=%v", st, err)
	}
	agent := agentFunc(func(context.Context, string) (string, error) {
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.ReleaseRepair), "fixed.txt"), []byte("repaired\n"), 0600)
	})
	repairCfg := cfg
	repairCfg.RepairMode = ""
	pushed, err := repairOnto(context.Background(), repairCfg, workBranch, head, "fix release", "fix release", false, "release", workspace.ReleaseRepair, nil, nil, agent)
	if err != nil {
		t.Fatalf("repairOnto failed: %v", err)
	}
	if !SHA(pushed) {
		t.Fatalf("expected commit SHA, got %q", pushed)
	}
	if got := gitOutput(t, origin, "rev-parse", "refs/heads/"+workBranch); got != pushed {
		t.Fatalf("work branch at %s, want %s", got, pushed)
	}
	if got := gitOutput(t, origin, "rev-parse", "refs/heads/main"); got != head {
		t.Fatalf("main moved to %s, must remain untouched at %s", got, head)
	}
}
