package releasebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRestartPreservesWorkBranchPreparedCommitWhileWipingDirt(t *testing.T) {
	f := newFixture(t)
	counts := filepath.Join(t.TempDir(), "checks")
	preparations, publications := 0, 0
	var preparedCommit, workBranch string

	f.engine.agent = scriptedAgent(func(ctx context.Context, prompt string) (Result, error) {
		if strings.HasPrefix(prompt, "# Publishability") {
			preparations++
			job := fixtureState(t, f).Job
			workBranch = job.WorkBranch
			// Create a release-branch-only version bump commit and push it.
			writeTestFile(t, filepath.Join(f.engine.config.Directory, "version.txt"), "1.0.0\n")
			localGit(t, f.engine.config.Directory, "add", "version.txt")
			localGit(t, f.engine.config.Directory, "commit", "-m", "Release 1.0.0")
			preparedCommit = localGit(t, f.engine.config.Directory, "rev-parse", "HEAD")
			localGit(t, f.engine.config.Directory, "push", "origin", preparedCommit+":refs/heads/"+workBranch)
			f.head = preparedCommit
			return Result{Status: "ready", Plan: countedPlan(f, counts)}, nil
		}
		publications++
		if publications == 1 {
			// Leave uncommitted dirt behind right before crashing.
			writeTestFile(t, filepath.Join(f.engine.config.Directory, "stray-dirty.txt"), "crash dirt")
			return Result{}, errors.New("simulated crash mid-publish")
		}
		// After restart, stray dirt must be gone and HEAD must be at the pushed
		// release branch commit even though master moved ahead.
		if _, err := os.Stat(filepath.Join(f.engine.config.Directory, "stray-dirty.txt")); !os.IsNotExist(err) {
			t.Fatal("restart did not wipe uncommitted dirty file")
		}
		if got := localGit(t, f.engine.config.Directory, "rev-parse", "HEAD"); got != preparedCommit {
			t.Fatalf("restarted checkout at %s, want prepared commit %s", got, preparedCommit)
		}
		return f.published(t, true), nil
	})

	if err := f.engine.cycle(context.Background(), false); err == nil {
		t.Fatal("first cycle should fail on simulated crash")
	}
	// Advance origin/master with unrelated commits while the daemon is down.
	localGit(t, f.source, "commit", "--allow-empty", "-m", "fast-moving master commit 1")
	localGit(t, f.source, "commit", "--allow-empty", "-m", "fast-moving master commit 2")
	localGit(t, f.source, "push", "origin", "master")

	restarted := *f.engine
	restarted.starting = true
	if err := restarted.cycle(context.Background(), false); err != nil {
		t.Fatalf("restart cycle failed: %v", err)
	}
	if preparations != 1 {
		t.Fatalf("preparations = %d, want 1 (master movement must not invalidate pushed release branch)", preparations)
	}
	if publications != 2 {
		t.Fatalf("publications = %d, want 2", publications)
	}
	data, err := os.ReadFile(counts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "build\n") != 1 {
		t.Fatalf("build check was not reused across restart: %s", data)
	}
}

func TestPerDestinationBuildCacheIsolation(t *testing.T) {
	f := newFixture(t)
	counts := filepath.Join(t.TempDir(), "counts")
	makePlan := func(secondEnv string) *PublicationPlan {
		mkCmd := func(dest, kind string) []string {
			return []string{"sh", "-c", `printf '%s:%s\n' "$1" "$2" >> "$3"`, "check", dest, kind, counts}
		}
		return &PublicationPlan{
			Commit: f.head,
			Tag:    "v1.0.0",
			Destinations: []Destination{
				{
					Name: "github", Kind: "github-release", Version: "1.0.0", Environment: "actions",
					Checks: []PublishabilityCheck{
						{Kind: "build", Command: mkCmd("github", "build"), Evidence: "ok"},
						{Kind: "authorization", Command: mkCmd("github", "auth"), Evidence: "ok"},
						{Kind: "version", Command: mkCmd("github", "version"), Evidence: "ok"},
					},
					Verify: []string{"test", "-f", f.registry},
				},
				{
					Name: "crates", Kind: "crates.io", Version: "1.0.0", Environment: secondEnv,
					Checks: []PublishabilityCheck{
						{Kind: "build", Command: mkCmd("crates", "build"), Evidence: "ok"},
						{Kind: "authorization", Command: mkCmd("crates", "auth"), Evidence: "ok"},
						{Kind: "version", Command: mkCmd("crates", "version"), Evidence: "ok"},
					},
					Verify: []string{"test", "-f", f.registry},
				},
			},
		}
	}

	calls := 0
	f.engine.agent = scriptedAgent(func(ctx context.Context, prompt string) (Result, error) {
		if strings.HasPrefix(prompt, "# Publishability") {
			return Result{Status: "ready", Plan: makePlan("crates-env-1")}, nil
		}
		calls++
		if calls == 1 {
			return Result{}, errors.New("temporary publish interruption")
		}
		return f.published(t, true), nil
	})

	if err := f.engine.cycle(context.Background(), false); err == nil {
		t.Fatal("first cycle should fail on publish interruption")
	}
	// Mutate ONLY destination 2's environment; destination 1's cached build
	// must survive while destination 2 re-runs.
	s := fixtureState(t, f)
	s.Job.Plan.Destinations[1].Environment = "crates-env-2"
	s.Job.RetryAt = time.Time{}
	if err := writeState(f.engine.config, s); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.cycle(context.Background(), false); err != nil {
		t.Fatalf("second cycle failed: %v", err)
	}
	raw, err := os.ReadFile(counts)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if got := strings.Count(text, "github:build\n"); got != 1 {
		t.Fatalf("github build ran %d times, want 1 (should stay cached):\n%s", got, text)
	}
	if got := strings.Count(text, "crates:build\n"); got != 2 {
		t.Fatalf("crates build ran %d times, want 2 (environment changed):\n%s", got, text)
	}
}

func TestEvaluateRunsForTagIgnoresUnrelatedAndEarlierPreflightRuns(t *testing.T) {
	probeFailed := workflowRun{
		ID: 10, Workflow: 99, Attempt: 1, SHA: "release-sha",
		Name: "Platform test probe", Path: ".github/workflows/probe.yml",
		Ref: "brb/release-1", Event: "workflow_dispatch", Status: "completed", Conclusion: "failure",
	}
	preflightFailed := workflowRun{
		ID: 11, Workflow: 1, Attempt: 1, SHA: "release-sha",
		Name: "GitHub Release", Path: ".github/workflows/release.yml",
		Ref: "brb/release-1", Event: "workflow_dispatch", Status: "completed", Conclusion: "failure",
	}
	tagPassed := workflowRun{
		ID: 12, Workflow: 1, Attempt: 1, SHA: "release-sha",
		Name: "GitHub Release", Path: ".github/workflows/release.yml",
		Ref: "v2.0.0", Event: "push", Status: "completed", Conclusion: "success",
	}
	if err := evaluateRunsForTag([]workflowRun{probeFailed, preflightFailed, tagPassed}, "release-sha", "v2.0.0", []string{"GitHub Release"}); err != nil {
		t.Fatalf("passing tag run was blocked by unrelated/earlier preflight failure: %v", err)
	}

	tagFailed := tagPassed
	tagFailed.ID = 13
	tagFailed.Conclusion = "failure"
	if err := evaluateRunsForTag([]workflowRun{probeFailed, tagFailed}, "release-sha", "v2.0.0", []string{"GitHub Release"}); err == nil {
		t.Fatal("failing tag run must still fail verification")
	}
}

func TestVerifyAutoRerunsFailedJobsOnlyAndBoundedAcrossRestarts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.engine.config.GitHub.Repo = "acme/mjolnir"
	f.engine.config.GitHub.Workflows = []string{"GitHub Release"}
	f.engine.config.Poll = Duration(5 * time.Millisecond)
	f.engine.config.VerificationTimeout = Duration(5 * time.Second)
	f.engine.config.Workflow = &WorkflowConfig{MaxJobReruns: 2}
	if err := f.engine.git.open(ctx); err != nil {
		t.Fatal(err)
	}
	result := f.published(t, true)
	result.Plan = f.plan()
	f.engine.state = &State{
		Format: 1, Remote: f.engine.config.Remote, Branch: f.engine.config.Branch,
		Directory: f.engine.config.Directory,
		Job:       &Job{Target: f.head, Phase: "verifying", Plan: result.Plan},
	}

	var mu sync.Mutex
	rerunCalls := 0
	succeedOnAttempt := 2
	currentAttempt := 1

	f.engine.github = github{
		config: f.engine.config,
		request: func(ctx context.Context, endpoint, _ string) (string, error) {
			mu.Lock()
			attempt := currentAttempt
			succeed := attempt >= succeedOnAttempt
			mu.Unlock()
			switch {
			case strings.Contains(endpoint, "/actions/runs?"):
				concl := "failure"
				if succeed {
					concl = "success"
				}
				runs := []workflowRun{{
					ID: 500, Workflow: 1, Attempt: attempt, SHA: f.head,
					Name: "GitHub Release", Path: ".github/workflows/release.yml",
					Ref: "v1.0.0", Event: "push", Status: "completed", Conclusion: concl,
				}}
				b, _ := json.Marshal(map[string]any{"total_count": 1, "workflow_runs": runs})
				return string(b), nil
			case strings.Contains(endpoint, "/actions/runs/500/jobs"):
				macConcl := "failure"
				if succeed {
					macConcl = "success"
				}
				jobs := []workflowJob{
					{ID: 1, RunID: 500, RunAttempt: attempt, Name: "Build Linux", Status: "completed", Conclusion: "success"},
					{ID: 2, RunID: 500, RunAttempt: attempt, Name: "Build macOS (aarch64)", Status: "completed", Conclusion: macConcl},
				}
				b, _ := json.Marshal(map[string]any{"total_count": 2, "jobs": jobs})
				return string(b), nil
			case strings.Contains(endpoint, "/releases/tags/"):
				return `{"id":1,"tag_name":"v1.0.0","draft":false,"published_at":"2026-12-07T00:00:00Z"}`, nil
			case strings.Contains(endpoint, "/assets?"):
				return `[]`, nil
			default:
				return "", fmt.Errorf("unexpected endpoint %s", endpoint)
			}
		},
		mutate: func(ctx context.Context, method, endpoint string, _ map[string]string) (string, error) {
			if method == "POST" && strings.HasSuffix(endpoint, "/actions/runs/500/rerun-failed-jobs") {
				mu.Lock()
				rerunCalls++
				currentAttempt++
				mu.Unlock()
				return `{}`, nil
			}
			return "", fmt.Errorf("unexpected mutate %s %s", method, endpoint)
		},
	}

	if err := f.engine.verify(ctx, f.head, result); err != nil {
		t.Fatalf("verify should have recovered via rerun-failed-jobs: %v", err)
	}
	if rerunCalls != 1 {
		t.Fatalf("rerunCalls = %d, want 1", rerunCalls)
	}
	if len(f.engine.state.Job.WorkflowJobs) != 2 {
		t.Fatalf("live workflow jobs not recorded: %+v", f.engine.state.Job.WorkflowJobs)
	}

	// Now verify the rerun budget is strictly bounded across restarts.
	mu.Lock()
	succeedOnAttempt = 99
	currentAttempt = 1
	rerunCalls = 0
	mu.Unlock()
	f.engine.state.Job.JobReruns = nil
	err := f.engine.verify(ctx, f.head, result)
	if err == nil || !strings.Contains(err.Error(), "Build macOS (aarch64)") {
		t.Fatalf("expected persistent failure naming failed job, got: %v", err)
	}
	if rerunCalls != 2 {
		t.Fatalf("rerunCalls = %d, want exactly MaxJobReruns=2", rerunCalls)
	}
	// Reload state as a restarted daemon: must NOT trigger a 3rd rerun.
	if err := f.engine.verify(ctx, f.head, result); err == nil {
		t.Fatal("restarted verify must stay failed when budget is exhausted")
	}
	if rerunCalls != 2 {
		t.Fatalf("restarted verify exceeded rerun budget: rerunCalls = %d", rerunCalls)
	}
}

func TestWorkflowModeSelectiveRepairRerunsOnlyBrokenJobsAndPromotesDraft(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.engine.config.GitHub.Repo = "acme/mjolnir"
	f.engine.config.Poll = Duration(5 * time.Millisecond)
	f.engine.config.VerificationTimeout = Duration(5 * time.Second)
	f.engine.config.Workflow = &WorkflowConfig{
		Workflow:                "release.yml",
		ProbeWorkflow:           "probe.yml",
		JobInput:                "jobs",
		MaxJobReruns:            1,
		PromoteOnGreen:          true,
		SkipPreflightAuthProbes: true,
	}

	var mu sync.Mutex
	var (
		fullDispatches   int
		probeDispatches  int
		probeJobsInput   string
		rerunCalls       int
		draftPromoted    bool
		mergeBackPRCalls int
		prepSHA          string
		repairedSHA      string
		fullAttempt      = 1
		fullDispatched   bool
		probeDispatched  bool
		prepCalls        int
		repairCalls      int
	)

	f.engine.agent = scriptedAgent(func(ctx context.Context, prompt string) (Result, error) {
		job := fixtureState(t, f).Job
		if strings.HasPrefix(prompt, "# Prepare release commit") {
			prepCalls++
			writeTestFile(t, filepath.Join(f.engine.config.Directory, "version.txt"), "2.0.0\n")
			localGit(t, f.engine.config.Directory, "add", "version.txt")
			localGit(t, f.engine.config.Directory, "commit", "-m", "Release 2.0.0")
			sha := localGit(t, f.engine.config.Directory, "rev-parse", "HEAD")
			localGit(t, f.engine.config.Directory, "push", "origin", sha+":refs/heads/"+job.WorkBranch)
			mu.Lock()
			prepSHA = sha
			mu.Unlock()
			return Result{
				Status: "ready",
				Plan: &PublicationPlan{
					Commit:          sha,
					Tag:             "v2.0.0",
					GitHubWorkflows: []string{"GitHub Release"},
					Destinations: []Destination{{
						Name: "github", Kind: "github-release", Version: "2.0.0", Environment: "actions",
						Checks: []PublishabilityCheck{
							{Kind: "build", Command: []string{"true"}, Evidence: "workflow"},
							{Kind: "version", Command: []string{"true"}, Evidence: "available"},
						},
						Verify: []string{"test", "-f", f.registry},
					}},
				},
			}, nil
		}
		if strings.HasPrefix(prompt, "# Surgical release job repair") {
			repairCalls++
			if !strings.Contains(prompt, "macOS aarch64 CI") || !strings.Contains(prompt, "darwin temp symlink mismatch") {
				t.Fatalf("repair prompt missing broken job name or log:\n%s", prompt)
			}
			writeTestFile(t, filepath.Join(f.engine.config.Directory, "macos_fix.txt"), "canonicalized\n")
			localGit(t, f.engine.config.Directory, "add", "macos_fix.txt")
			localGit(t, f.engine.config.Directory, "commit", "-m", "Fix macOS daemon test")
			sha := localGit(t, f.engine.config.Directory, "rev-parse", "HEAD")
			localGit(t, f.engine.config.Directory, "push", "origin", sha+":refs/heads/"+job.WorkBranch)
			mu.Lock()
			repairedSHA = sha
			mu.Unlock()
			return Result{Status: "ready", Commit: sha, Tag: "v2.0.0"}, nil
		}
		return Result{}, fmt.Errorf("unexpected agent prompt:\n%s", prompt)
	})

	f.engine.github = github{
		config: f.engine.config,
		request: func(ctx context.Context, endpoint, _ string) (string, error) {
			mu.Lock()
			pSHA, rSHA := prepSHA, repairedSHA
			fDisp, pDisp := fullDispatched, probeDispatched
			fAtt := fullAttempt
			promoted := draftPromoted
			mu.Unlock()
			switch {
			case strings.Contains(endpoint, "/actions/runs?"):
				var runs []workflowRun
				if strings.Contains(endpoint, pSHA) && pSHA != "" && fDisp {
					runs = append(runs, workflowRun{
						ID: 1001, Workflow: 1, Attempt: fAtt, SHA: pSHA,
						Name: "GitHub Release", Path: ".github/workflows/release.yml",
						Ref: fixtureState(t, f).Job.WorkBranch, Event: "workflow_dispatch",
						Status: "completed", Conclusion: "failure",
					})
				}
				if strings.Contains(endpoint, rSHA) && rSHA != "" {
					if pDisp {
						runs = append(runs, workflowRun{
							ID: 1002, Workflow: 2, Attempt: 1, SHA: rSHA,
							Name: "Platform test probe", Path: ".github/workflows/probe.yml",
							Ref: fixtureState(t, f).Job.WorkBranch, Event: "workflow_dispatch",
							Status: "completed", Conclusion: "success",
						})
					}
					if promoted {
						runs = append(runs, workflowRun{
							ID: 1003, Workflow: 1, Attempt: 1, SHA: rSHA,
							Name: "GitHub Release", Path: ".github/workflows/release.yml",
							Ref: "v2.0.0", Event: "push",
							Status: "completed", Conclusion: "success",
						})
					}
				}
				b, _ := json.Marshal(map[string]any{"total_count": len(runs), "workflow_runs": runs})
				return string(b), nil
			case strings.Contains(endpoint, "/actions/runs/1001/jobs"):
				jobs := []workflowJob{
					{ID: 11, RunID: 1001, RunAttempt: fAtt, Name: "Linux CI", Status: "completed", Conclusion: "success"},
					{ID: 12, RunID: 1001, RunAttempt: fAtt, Name: "Windows CI", Status: "completed", Conclusion: "success"},
					{ID: 13, RunID: 1001, RunAttempt: fAtt, Name: "macOS aarch64 CI", Status: "completed", Conclusion: "failure"},
				}
				b, _ := json.Marshal(map[string]any{"total_count": 3, "jobs": jobs})
				return string(b), nil
			case strings.Contains(endpoint, "/actions/runs/1002/jobs"):
				jobs := []workflowJob{
					{ID: 21, RunID: 1002, RunAttempt: 1, Name: "macOS aarch64 CI", Status: "completed", Conclusion: "success"},
				}
				b, _ := json.Marshal(map[string]any{"total_count": 1, "jobs": jobs})
				return string(b), nil
			case strings.Contains(endpoint, "/actions/runs/1003/jobs"):
				jobs := []workflowJob{
					{ID: 31, RunID: 1003, RunAttempt: 1, Name: "Finalize Release", Status: "completed", Conclusion: "success"},
				}
				b, _ := json.Marshal(map[string]any{"total_count": 1, "jobs": jobs})
				return string(b), nil
			case strings.Contains(endpoint, "/releases?per_page=50"):
				return fmt.Sprintf(`[{"id":77,"tag_name":"v2.0.0","draft":%v}]`, !promoted), nil
			case strings.Contains(endpoint, "/releases/tags/v2.0.0"):
				return fmt.Sprintf(`{"id":77,"tag_name":"v2.0.0","draft":%v,"published_at":"2026-12-07T00:00:00Z"}`, !promoted), nil
			case strings.Contains(endpoint, "/releases/77/assets"):
				return `[{"name":"mjolnir.tar.gz","state":"uploaded","size":1024}]`, nil
			default:
				return "", fmt.Errorf("unexpected endpoint %s", endpoint)
			}
		},
		mutate: func(ctx context.Context, method, endpoint string, body map[string]string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case method == "POST" && strings.Contains(endpoint, "/actions/workflows/release.yml/dispatches"):
				fullDispatches++
				fullDispatched = true
				return `{}`, nil
			case method == "POST" && strings.Contains(endpoint, "/actions/workflows/probe.yml/dispatches"):
				probeDispatches++
				probeDispatched = true
				probeJobsInput = body["inputs[jobs]"]
				return `{}`, nil
			case method == "POST" && strings.HasSuffix(endpoint, "/actions/runs/1001/rerun-failed-jobs"):
				rerunCalls++
				fullAttempt++
				return `{}`, nil
			case method == "PATCH" && strings.HasSuffix(endpoint, "/releases/77"):
				draftPromoted = true
				writeTestFile(t, f.registry, "published")
				return `{}`, nil
			case method == "POST" && strings.HasSuffix(endpoint, "/pulls"):
				mergeBackPRCalls++
				return "https://github.com/acme/mjolnir/pull/2001", nil
			default:
				return "", fmt.Errorf("unexpected mutate %s %s", method, endpoint)
			}
		},
		jobLog: func(ctx context.Context, runID, jobID int64) (string, error) {
			return "FAIL TestWorktreePath: darwin temp symlink mismatch /var vs /private/var", nil
		},
	}

	if err := f.engine.cycle(ctx, false); err != nil {
		t.Fatalf("workflow release cycle failed: %v", err)
	}
	if prepCalls != 1 || repairCalls != 1 {
		t.Fatalf("agent calls: prep=%d repair=%d, want 1 and 1", prepCalls, repairCalls)
	}
	if fullDispatches != 1 {
		t.Fatalf("full release.yml dispatched %d times, want 1 (must not rerun full matrix for macOS fix)", fullDispatches)
	}
	if rerunCalls != 1 {
		t.Fatalf("rerun-failed-jobs called %d times, want 1", rerunCalls)
	}
	if probeDispatches != 1 || probeJobsInput != "macOS aarch64 CI" {
		t.Fatalf("targeted probe dispatch: count=%d jobs=%q, want 1 and macOS aarch64 CI", probeDispatches, probeJobsInput)
	}
	if !draftPromoted {
		t.Fatal("draft release was not promoted")
	}
	if mergeBackPRCalls != 1 {
		t.Fatalf("merge-back PR calls = %d, want 1", mergeBackPRCalls)
	}
	s := fixtureState(t, f)
	if s.Job != nil || s.Released != repairedSHA || s.LastResult == nil || s.LastResult.Tag != "v2.0.0" {
		t.Fatalf("unexpected final state: %+v", s)
	}
	if !strings.Contains(s.LastResult.Detail, "https://github.com/acme/mjolnir/pull/2001") {
		t.Fatalf("merge-back PR URL missing from receipt detail: %q", s.LastResult.Detail)
	}
}

func TestWorkflowModeRestartDuringCIResumesWithoutDoubleDispatch(t *testing.T) {
	f := newFixture(t)
	f.engine.config.GitHub.Repo = "acme/mjolnir"
	f.engine.config.Poll = Duration(5 * time.Millisecond)
	f.engine.config.VerificationTimeout = Duration(5 * time.Second)
	f.engine.config.Workflow = &WorkflowConfig{
		Workflow:                "release.yml",
		SkipPreflightAuthProbes: true,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	dispatches := 0
	polls := 0
	var prepSHA string
	runFinished := false

	f.engine.agent = scriptedAgent(func(ctx context.Context, prompt string) (Result, error) {
		job := fixtureState(t, f).Job
		writeTestFile(t, filepath.Join(f.engine.config.Directory, "version.txt"), "3.0.0\n")
		localGit(t, f.engine.config.Directory, "add", "version.txt")
		localGit(t, f.engine.config.Directory, "commit", "-m", "Release 3.0.0")
		sha := localGit(t, f.engine.config.Directory, "rev-parse", "HEAD")
		localGit(t, f.engine.config.Directory, "push", "origin", sha+":refs/heads/"+job.WorkBranch)
		mu.Lock()
		prepSHA = sha
		mu.Unlock()
		return Result{
			Status: "ready",
			Plan: &PublicationPlan{
				Commit:          sha,
				Tag:             "v3.0.0",
				GitHubWorkflows: []string{"GitHub Release"},
				Destinations: []Destination{{
					Name: "github", Kind: "github-release", Version: "3.0.0", Environment: "actions",
					Checks: []PublishabilityCheck{
						{Kind: "build", Command: []string{"true"}, Evidence: "workflow"},
						{Kind: "version", Command: []string{"true"}, Evidence: "available"},
					},
					Verify: []string{"test", "-f", f.registry},
				}},
			},
		}, nil
	})

	makeGH := func() github {
		return github{
			config: f.engine.config,
			request: func(ctx context.Context, endpoint, _ string) (string, error) {
				mu.Lock()
				sha := prepSHA
				done := runFinished
				if strings.Contains(endpoint, "/actions/runs?") {
					polls++
					if polls == 2 && !done {
						// Interrupt while the workflow is still in_progress.
						cancel()
					}
				}
				mu.Unlock()
				switch {
				case strings.Contains(endpoint, "/actions/runs?"):
					var runs []workflowRun
					if dispatches > 0 {
						status, concl := "in_progress", ""
						if done {
							status, concl = "completed", "success"
						}
						runs = append(runs, workflowRun{
							ID: 2001, Workflow: 1, Attempt: 1, SHA: sha,
							Name: "GitHub Release", Path: ".github/workflows/release.yml",
							Ref: fixtureState(t, f).Job.WorkBranch, Event: "workflow_dispatch",
							Status: status, Conclusion: concl,
						})
						if done {
							runs = append(runs, workflowRun{
								ID: 2002, Workflow: 1, Attempt: 1, SHA: sha,
								Name: "GitHub Release", Path: ".github/workflows/release.yml",
								Ref: "v3.0.0", Event: "push",
								Status: "completed", Conclusion: "success",
							})
						}
					}
					b, _ := json.Marshal(map[string]any{"total_count": len(runs), "workflow_runs": runs})
					return string(b), nil
				case strings.Contains(endpoint, "/jobs"):
					return `{"total_count":1,"jobs":[{"id":1,"run_id":2001,"name":"Build","status":"completed","conclusion":"success"}]}`, nil
				case strings.Contains(endpoint, "/releases/tags/v3.0.0"):
					return `{"id":88,"tag_name":"v3.0.0","draft":false,"published_at":"2026-12-07T00:00:00Z"}`, nil
				case strings.Contains(endpoint, "/assets?"):
					return `[]`, nil
				default:
					return "", fmt.Errorf("unexpected endpoint %s", endpoint)
				}
			},
			mutate: func(ctx context.Context, method, endpoint string, _ map[string]string) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(endpoint, "/dispatches") {
					dispatches++
					return `{}`, nil
				}
				if strings.HasSuffix(endpoint, "/pulls") {
					return "https://github.com/acme/mjolnir/pull/3001", nil
				}
				return "", fmt.Errorf("unexpected mutate %s %s", method, endpoint)
			},
		}
	}

	f.engine.github = makeGH()
	if err := f.engine.cycle(ctx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interruption during CI poll, got: %v", err)
	}
	// Simulate daemon restart after the in-flight CI run finished.
	mu.Lock()
	runFinished = true
	mu.Unlock()
	writeTestFile(t, f.registry, "published")
	restarted := *f.engine
	restarted.starting = true
	restarted.github = makeGH()
	if err := restarted.cycle(context.Background(), false); err != nil {
		t.Fatalf("restarted cycle failed: %v", err)
	}
	if dispatches != 1 {
		t.Fatalf("workflow was dispatched %d times across restart, want 1", dispatches)
	}
	if fixtureState(t, f).Job != nil || fixtureState(t, f).Released != prepSHA {
		t.Fatalf("restarted release did not finish cleanly: %+v", fixtureState(t, f))
	}
}
