package releasebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// workflowModeEnabled reports whether Go-driven GitHub Actions workflow
// orchestration is configured for this repository.
func (e *engine) workflowModeEnabled() bool {
	return e.config.Workflow != nil && strings.TrimSpace(e.config.Workflow.Workflow) != "" && e.config.GitHubRepo() != ""
}

// workflowPublishAttempt drives a release through explicit, restart-safe Go
// phases instead of a long LLM polling session:
//
//  1. preflight  — bounded LLM prepares version bump/changelog on WorkBranch
//     and pushes it (no GitHub Actions polling inside the LLM).
//  2. ci         — Go dispatches/watches the release workflow (or only the
//     broken job(s) on a repair commit), auto-reruns failed jobs
//     for flakes/timeouts via rerun-failed-jobs leaving passing
//     jobs untouched, and collects failed job logs when persistent.
//  3. repairing  — bounded LLM fixes ONLY the persistent failing job(s) on a
//     freshly wiped worktree at WorkBranch and pushes a new commit.
//  4. publish    — Go pushes the release tag (and undrafts a draft release when
//     promote_on_green is set) without re-running a second matrix.
func (e *engine) workflowPublishAttempt(ctx context.Context, s *State) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(e.config.Timeout))
	defer cancel()
	job := s.Job
	wf := e.config.Workflow

	// Phase 1: Preparation (only when we don't have a valid plan yet).
	if job.Plan == nil || job.NeedsPreparation || e.validatePlan(job.Plan) != nil {
		if err := e.git.recreateAt(ctx, job.WorkBranch, ""); err != nil {
			return Result{}, err
		}
		if err := e.checkoutWorkBranch(ctx, job); err != nil {
			return Result{}, err
		}
		e.beginPhase(s, "preflight")
		job.NeedsPreparation = true
		job.ValidatedAt = time.Time{}
		if err := e.save(s); err != nil {
			return Result{}, err
		}
		e.report(s, "preparing", "Preparing release commit on "+job.WorkBranch)
		prepared, err := e.agent.Execute(ctx, workflowPreparePrompt(e.config, s))
		if err != nil {
			return Result{}, fmt.Errorf("preflight agent: %w", err)
		}
		if prepared.Status != "ready" {
			return Result{}, errors.New("preflight requires status ready; publication is not authorized in this phase")
		}
		if err := e.validatePlan(prepared.Plan); err != nil {
			return Result{}, err
		}
		if err := e.git.contains(ctx, prepared.Plan.Commit, job.Target); err != nil {
			return Result{}, fmt.Errorf("prepared commit does not contain release target %s: %w", job.Target, err)
		}
		// Ensure the prepared commit is pushed on WorkBranch so GitHub Actions
		// and restarts can always materialize it purely from origin.
		if _, err := e.git.git(ctx, "push", "origin", prepared.Plan.Commit+":refs/heads/"+job.WorkBranch); err != nil {
			return Result{}, fmt.Errorf("push prepared release branch %s: %w", job.WorkBranch, err)
		}
		job.Plan = prepared.Plan
		job.NeedsPreparation = false
		job.BrokenJobs = nil
		job.ActiveRunID = 0
		job.WorkflowJobs = nil
		job.Failure = ""
		e.beginPhase(s, "ci")
		if err := e.save(s); err != nil {
			return Result{}, err
		}
	}

	// If a previous repairing agent pushed a newer commit to origin/<WorkBranch>
	// before crashing, adopt that immutable tip and verify the broken jobs on it
	// rather than repeating the repair session.
	if job.Phase == "repairing" && job.WorkBranch != "" {
		if tip := e.git.workBranchTip(ctx, job.WorkBranch); tip != "" && tip != job.Plan.Commit && e.git.contains(ctx, tip, job.Plan.Commit) == nil {
			job.Plan.Commit = tip
			job.ActiveRunID = 0
			job.WorkflowJobs = nil
			job.Failure = ""
			e.beginPhase(s, "ci")
			if err := e.save(s); err != nil {
				return Result{}, err
			}
		}
	}

	// Phase 2 & 3: Go-driven CI + selective repair loop (bounded by maxRepairRounds).
	const maxWorkflowRepairsPerAttempt = 3
	repairsThisAttempt := 0
	for {
		if job.Phase == "publish" {
			break
		}
		if job.Phase == "repairing" {
			if repairsThisAttempt >= maxWorkflowRepairsPerAttempt {
				return Result{}, fmt.Errorf("release workflow jobs still failing after %d repair rounds: %s", repairsThisAttempt, strings.Join(job.BrokenJobs, ", "))
			}
			repairsThisAttempt++
			if err := e.runWorkflowJobRepair(ctx, s); err != nil {
				return Result{}, err
			}
			continue
		}

		// Phase "ci" (or resumed from validating/preflight).
		e.beginPhase(s, "ci")
		if err := e.save(s); err != nil {
			return Result{}, err
		}
		outcome, err := e.runWorkflowCI(ctx, s)
		if err != nil {
			return Result{}, err
		}
		switch outcome {
		case ciPassed:
			job.ValidatedAt = e.now().UTC()
			e.beginPhase(s, "publish")
			if err := e.save(s); err != nil {
				return Result{}, err
			}
		case ciNeedsRepair:
			e.beginPhase(s, "repairing")
			if err := e.save(s); err != nil {
				return Result{}, err
			}
		}
	}

	// Phase 4: Publish (push tag; undraft release when PromoteOnGreen is set).
	e.beginPhase(s, "publish")
	if err := e.save(s); err != nil {
		return Result{}, err
	}
	e.report(s, "publishing", "Publishing release "+job.Plan.Tag)
	if err := e.pushReleaseTag(ctx, job.Plan.Commit, job.Plan.Tag); err != nil {
		return Result{}, err
	}
	if wf.PromoteOnGreen {
		if err := e.promoteDraftRelease(ctx, job.Plan.Tag); err != nil {
			return Result{}, err
		}
	}
	releaseURL := "https://" + e.config.GitHub.Host + "/" + e.config.GitHubRepo() + "/releases/tag/" + url.PathEscape(job.Plan.Tag)
	return Result{
		Status: "released",
		Tag:    job.Plan.Tag,
		Commit: job.Plan.Commit,
		URL:    releaseURL,
		Plan:   job.Plan,
	}, nil
}

type ciOutcome int

const (
	ciPassed ciOutcome = iota
	ciNeedsRepair
)

func (e *engine) checkoutWorkBranch(ctx context.Context, job *Job) error {
	if job.WorkBranch == "" {
		return nil
	}
	base := e.git.workBranchTip(ctx, job.WorkBranch)
	if base == "" {
		base = job.Target
	}
	if base == "" {
		return nil
	}
	if _, err := e.git.git(ctx, "switch", "-C", job.WorkBranch, base); err != nil {
		return err
	}
	return nil
}

func (e *engine) runWorkflowCI(ctx context.Context, s *State) (ciOutcome, error) {
	job := s.Job
	wf := e.config.Workflow
	sha := job.Plan.Commit

	// Decide whether to run ONLY the broken job(s) or the full workflow.
	targeted := len(job.BrokenJobs) > 0 && (wf.ProbeWorkflow != "" || wf.JobInput != "")
	targetWorkflow := wf.Workflow
	var dispatchInputs map[string]string
	if targeted {
		if wf.ProbeWorkflow != "" {
			targetWorkflow = wf.ProbeWorkflow
		}
		if wf.JobInput != "" {
			dispatchInputs = map[string]string{wf.JobInput: strings.Join(job.BrokenJobs, ",")}
		}
		e.report(s, "ci", fmt.Sprintf("Running only broken job(s): %s", strings.Join(job.BrokenJobs, ", ")))
	} else {
		e.report(s, "ci", fmt.Sprintf("Running release workflow %s at %s", targetWorkflow, shortSHA(sha)))
	}

	tryRerun := e.makeRerunDecider(e.github)
	dispatchKey := fmt.Sprintf("dispatch:%s:%s:%s", sha, targetWorkflow, strings.Join(job.BrokenJobs, ","))

	for {
		runs, err := e.github.listRuns(ctx, sha)
		if err != nil {
			return ciNeedsRepair, err
		}
		run, found := latestMatchingWorkflowRun(runs, sha, targetWorkflow, job.WorkBranch)
		if !found {
			if job.JobReruns == nil {
				job.JobReruns = make(map[string]int)
			}
			if job.JobReruns[dispatchKey] == 0 {
				// Record dispatch marker BEFORE calling GitHub so a crash
				// immediately after dispatch can never double-dispatch.
				job.JobReruns[dispatchKey] = 1
				if err := e.save(s); err != nil {
					return ciNeedsRepair, err
				}
				if err := e.github.dispatchWorkflow(ctx, targetWorkflow, job.WorkBranch, dispatchInputs); err != nil {
					return ciNeedsRepair, fmt.Errorf("dispatch workflow %s: %w", targetWorkflow, err)
				}
				if e.log != nil {
					e.log.Info("Dispatched release workflow", "workflow", targetWorkflow, "ref", job.WorkBranch, "commit", sha, "targeted_jobs", job.BrokenJobs)
				}
			}
			if err := sleepOrCancel(ctx, min(15*time.Second, time.Duration(e.config.Poll))); err != nil {
				return ciNeedsRepair, err
			}
			continue
		}

		jobs, jobsErr := e.github.listJobs(ctx, run.ID)
		if jobsErr == nil && len(jobs) > 0 {
			e.recordWorkflowJobs(jobRecordsFromWorkflow(run, jobs, max(0, run.Attempt-1)))
		}
		if run.Status != "completed" {
			if err := sleepOrCancel(ctx, min(30*time.Second, time.Duration(e.config.Poll))); err != nil {
				return ciNeedsRepair, err
			}
			continue
		}

		// Record every passing job on this commit.
		if jobsErr == nil {
			_, passedJobs := selectFailedJobs(jobs)
			if len(passedJobs) > 0 {
				if job.PassingJobs == nil {
					job.PassingJobs = make(map[string]string)
				}
				for _, pj := range passedJobs {
					job.PassingJobs[pj.Name] = sha
				}
			}
		}

		if run.Conclusion == "success" {
			if !targeted {
				job.LastFullSHA = sha
			}
			job.BrokenJobs = nil
			job.Failure = ""
			if err := e.save(s); err != nil {
				return ciNeedsRepair, err
			}
			return ciPassed, nil
		}

		// Workflow run failed: inspect jobs and try rerun-failed-jobs first!
		var failedJobs []workflowJob
		if jobsErr == nil {
			failedJobs, _ = selectFailedJobs(jobs)
		}
		if len(failedJobs) > 0 {
			triggered, rErr := tryRerun(ctx, run, failedJobs)
			if rErr != nil {
				return ciNeedsRepair, rErr
			}
			if triggered {
				if err := sleepOrCancel(ctx, min(15*time.Second, time.Duration(e.config.Poll))); err != nil {
					return ciNeedsRepair, err
				}
				continue
			}
		}

		// Confirmed persistent failure: collect failed job names & bounded logs.
		var broken []string
		var logSections []string
		budgetBytes := 12 << 10
		for i, fj := range failedJobs {
			broken = append(broken, fj.Name)
			if i < 3 && budgetBytes > 512 {
				if logText, lErr := e.github.failedJobLog(ctx, run.ID, fj.ID); lErr == nil && strings.TrimSpace(logText) != "" {
					if len(logText) > budgetBytes {
						logText = logText[len(logText)-budgetBytes:]
					}
					budgetBytes -= len(logText)
					logSections = append(logSections, fmt.Sprintf("### %s (job %d, %s)\n%s", fj.Name, fj.ID, fj.Conclusion, logText))
				}
			}
		}
		sort.Strings(broken)
		job.BrokenJobs = broken
		summary := fmt.Sprintf("Workflow %s run %d failed at %s (jobs: %s)", run.Name, run.ID, shortSHA(sha), strings.Join(broken, ", "))
		if len(logSections) > 0 {
			summary += "\n\n" + strings.Join(logSections, "\n\n")
		}
		job.Failure = summary
		if err := e.save(s); err != nil {
			return ciNeedsRepair, err
		}
		return ciNeedsRepair, nil
	}
}

func (e *engine) runWorkflowJobRepair(ctx context.Context, s *State) error {
	job := s.Job
	prevCommit := job.Plan.Commit
	// Wipe and materialize a spotless worktree at the release branch tip so
	// zero dirty files from any earlier run can contaminate the repair.
	if err := e.git.recreateAt(ctx, job.WorkBranch, ""); err != nil {
		return err
	}
	if err := e.checkoutWorkBranch(ctx, job); err != nil {
		return err
	}
	e.report(s, "repairing", fmt.Sprintf("Repairing broken release job(s): %s", strings.Join(job.BrokenJobs, ", ")))
	if _, err := e.agent.Execute(ctx, workflowRepairPrompt(e.config, s)); err != nil {
		return fmt.Errorf("workflow repair agent: %w", err)
	}
	newCommit, err := e.git.resolve(ctx, "HEAD")
	if err != nil {
		return err
	}
	if newCommit == prevCommit {
		return errors.New("repair agent made no commit on release branch " + job.WorkBranch)
	}
	if status, err := e.git.git(ctx, "status", "--porcelain"); err != nil {
		return err
	} else if status != "" {
		return errors.New("repair agent left uncommitted files in release checkout")
	}
	if _, err := e.git.git(ctx, "push", "origin", newCommit+":refs/heads/"+job.WorkBranch); err != nil {
		return fmt.Errorf("push repaired release branch %s: %w", job.WorkBranch, err)
	}
	job.Plan.Commit = newCommit
	job.ActiveRunID = 0
	job.WorkflowJobs = nil
	job.Failure = ""
	e.beginPhase(s, "ci")
	return e.save(s)
}

func (e *engine) pushReleaseTag(ctx context.Context, commit, tag string) error {
	if _, err := e.git.git(ctx, "check-ref-format", "refs/tags/"+tag); err != nil {
		return err
	}
	// Check if tag already exists on origin at the exact commit (idempotent).
	if tags, err := e.git.tagRefs(ctx); err == nil {
		if existing, ok := tags[tag]; ok {
			if existing == commit {
				return nil
			}
			return fmt.Errorf("remote tag %s already exists at %s, refusing to overwrite with %s", tag, existing, commit)
		}
	}
	if _, err := e.git.git(ctx, "tag", "-f", tag, commit); err != nil {
		return fmt.Errorf("create tag %s: %w", tag, err)
	}
	if _, err := e.git.git(ctx, "push", "origin", "refs/tags/"+tag); err != nil {
		return fmt.Errorf("push tag %s: %w", tag, err)
	}
	return nil
}

func (e *engine) promoteDraftRelease(ctx context.Context, tag string) error {
	text, err := e.github.api(ctx, e.github.path()+"/releases?per_page=50", `[.[]|select(.tag_name==`+jsonQuote(tag)+`)|{id,tag_name,draft}]`)
	if err != nil {
		return err
	}
	var releases []struct {
		ID    int64  `json:"id"`
		Tag   string `json:"tag_name"`
		Draft bool   `json:"draft"`
	}
	if err := json.Unmarshal([]byte(text), &releases); err != nil {
		return err
	}
	for _, rel := range releases {
		if rel.Tag == tag {
			if !rel.Draft {
				return nil
			}
			return e.github.publishDraftRelease(ctx, rel.ID)
		}
	}
	return fmt.Errorf("no draft GitHub release found for tag %s to promote", tag)
}

func latestMatchingWorkflowRun(runs []workflowRun, sha, workflow, branch string) (workflowRun, bool) {
	var best workflowRun
	found := false
	for _, run := range runs {
		if run.SHA != sha {
			continue
		}
		if run.Name != workflow && run.Path != workflow && filepath.Base(run.Path) != workflow {
			continue
		}
		if branch != "" && run.Ref != "" && run.Ref != branch {
			continue
		}
		if !found || run.ID > best.ID || (run.ID == best.ID && run.Attempt > best.Attempt) {
			best = run
			found = true
		}
	}
	return best, found
}

func sleepOrCancel(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = 50 * time.Millisecond
	}
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func workflowPreparePrompt(cfg Config, s *State) string {
	var b strings.Builder
	b.WriteString("# Prepare release commit (Go-driven workflow mode)\n\n")
	b.WriteString("You are preparing the release commit on the isolated release branch `" + s.Job.WorkBranch + "` cut from `" + s.Job.Target + "`.\n\n")
	b.WriteString("- Read AGENTS.md, RELEASING.md/RELEASE.md, manifests, and release scripts.\n")
	b.WriteString("- Bump the version, update changelog/lockfiles as required by the repository, commit on `" + s.Job.WorkBranch + "`, and push `" + s.Job.WorkBranch + "`.\n")
	b.WriteString("- Do NOT create/push release tags, publish packages, or dispatch/poll GitHub Actions workflows: the Go daemon orchestrates CI, job reruns, and publication after you return.\n")
	b.WriteString("- Never disable, skip, weaken, or delete any test, check, or assertion.\n")
	b.WriteString("- End your response with one line:\n\n")
	b.WriteString(`RELEASE_RESULT {"status":"ready","plan":{"commit":"FULL_COMMIT_SHA","tag":"PROPOSED_TAG","github_workflows":["..."],"destinations":[{"name":"...","kind":"...","version":"...","environment":"...","checks":[{"kind":"build","command":["..."],"evidence":"..."},{"kind":"version","command":["..."],"evidence":"..."}],"verify":["..."]}]},"detail":"summary"}` + "\n")
	return b.String()
}

func workflowRepairPrompt(cfg Config, s *State) string {
	var b strings.Builder
	b.WriteString("# Surgical release job repair\n\n")
	fmt.Fprintf(&b, "The release branch `%s` at commit `%s` failed ONLY the following job(s): %s.\n\n",
		s.Job.WorkBranch, s.Job.Plan.Commit, strings.Join(s.Job.BrokenJobs, ", "))
	b.WriteString("All other jobs passed and will be left alone while your fix is verified.\n\n")
	b.WriteString("## Failure details and logs\n\n```\n")
	b.WriteString(s.Job.Failure)
	b.WriteString("\n```\n\n")
	b.WriteString("## Rules\n\n")
	b.WriteString("- Fix ONLY the root cause of the failing job(s) listed above. Make the smallest change needed.\n")
	b.WriteString("- Commit your fix cleanly on `" + s.Job.WorkBranch + "` and push `" + s.Job.WorkBranch + "`.\n")
	b.WriteString("- Do NOT dispatch or poll GitHub Actions workflows, do NOT create/push tags, and do NOT open a PR into `" + cfg.Branch + "`. The Go daemon will rerun only the broken job(s) after you return.\n")
	b.WriteString("- Never disable, skip, weaken, or delete any test, check, or assertion.\n")
	b.WriteString("- End your response with one line: RELEASE_RESULT {\"status\":\"ready\",\"commit\":\"NEW_COMMIT_SHA\",\"tag\":\"" + s.Job.Plan.Tag + "\",\"detail\":\"what was fixed\"}\n")
	return b.String()
}
