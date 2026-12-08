package releasebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/osrun"
)

type engine struct {
	config             Config
	git                checkout
	github             github
	agent              Agent
	log                *slog.Logger
	now                func() time.Time
	starting           bool
	observe            func(Progress)
	state              *State
	unreleased, recent int
	changesKnown       bool
	// deferred explains why the last check left unreleased commits waiting
	// because release_trigger_ignore excluded every changed path.
	deferred string
	// verified is the event for a receipt saved during the current cycle.
	verified *NotificationEvent
}

var ErrRetryBudgetExhausted = errors.New("release retry budget exhausted")

// RetryBudgetExhausted reports whether err means the engine spent its attempt
// budget on this job. A host that can repair the underlying cause resets the
// budget with Retry and runs again; one that cannot should stop and report it.
func RetryBudgetExhausted(err error) bool { return errors.Is(err, ErrRetryBudgetExhausted) }

// Run watches one repository. Once executes one poll/recovery attempt; force
// ignores cadence for a new release but never publishes without new commits.
func Run(ctx context.Context, cfg Config, log *slog.Logger, once, force bool) error {
	return RunWithAgent(ctx, cfg, log, once, force, nil)
}

// RunWithAgent runs like Run, but does the release work with agent when it is
// non-nil. A nil agent runs the configured ACP command, which is the production
// path; tests and hosts that own an agent session pass their own.
func RunWithAgent(ctx context.Context, cfg Config, log *slog.Logger, once, force bool, agent Agent) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if log == nil {
		log = slog.Default()
	}
	unlock, err := lockConfig(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	if agent == nil {
		agent = agentProcess{cfg, log}
	}
	e := engine{config: cfg, git: checkout{cfg}, github: github{config: cfg}, agent: agent, log: log, now: time.Now, starting: true}
	e.observe, _ = ctx.Value(progressKey{}).(func(Progress))
	return e.run(ctx, once, force)
}
func (e *engine) run(ctx context.Context, once, force bool) error {
	cfg, log := e.config, e.log
	// Check immediately, including on restart; polling only delays later checks.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cycleCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Timeout)+2*time.Duration(cfg.VerificationTimeout)+5*time.Minute)
		e.verified = nil
		err := e.cycle(cycleCtx, force)
		e.starting = false
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Notifications follow durable outcomes and never change them.
		if e.verified != nil {
			_ = e.notify(ctx, *e.verified)
			e.verified = nil
		}
		if err != nil {
			e.report(e.state, "paused", err.Error())
		}
		if errors.Is(err, ErrRetryBudgetExhausted) && e.state != nil && e.state.Job != nil {
			_ = e.notify(ctx, e.notificationFor("exhausted", e.state.Job))
		}
		var setup *agentSetupError
		if once || errors.As(err, &setup) || errors.Is(err, ErrRetryBudgetExhausted) {
			return err
		}
		if err != nil {
			log.Error("release cycle", "error", err)
		}
		if err == nil {
			task := "Waiting for the next release check"
			if e.deferred != "" {
				task = e.deferred
			}
			e.report(e.state, "waiting", task)
		}
		timer := time.NewTimer(time.Duration(cfg.Poll))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func (e *engine) bootstrap(ctx context.Context) (*State, error) {
	s := &State{Format: 1, Remote: e.config.Remote, Branch: e.config.Branch, Directory: e.config.Directory}
	if e.config.InitialRef != "" {
		base, err := e.git.resolve(ctx, e.config.InitialRef)
		if err != nil {
			return nil, err
		}
		s.Released = base
		return s, nil
	}
	if e.config.GitHubRepo() != "" {
		releases, err := e.github.releases(ctx)
		if err != nil {
			return nil, err
		}
		for _, release := range releases {
			commit, err := e.git.resolve(ctx, "refs/tags/"+release.Tag)
			if err != nil {
				continue
			}
			if e.git.contains(ctx, e.git.branchRef(), commit) == nil {
				s.Released = commit
				s.ReleasedAt = release.Published
				break
			}
		}
	}
	return s, nil
}
func due(cfg Config, s *State, total, recent int, now time.Time) string {
	if total == 0 {
		return ""
	}
	if s.ReleasedAt.IsZero() {
		return "no previous release timestamp"
	}
	age := now.Sub(s.ReleasedAt)
	// The deadline is measured from publication, never from startup or the
	// latest observed commit. Quiet periods apply only to early burst releases.
	if age >= time.Duration(cfg.Daily) {
		return "daily deadline"
	}
	if age < time.Duration(cfg.MinimumGap) {
		return ""
	}
	if cfg.Burst > 0 && recent >= cfg.Burst && now.Sub(s.ChangedAt) >= time.Duration(cfg.Quiet) {
		return "commit burst"
	}
	return ""
}
func (e *engine) cycle(ctx context.Context, force bool) error {
	s, err := ReadState(e.config)
	if err != nil {
		return err
	}
	e.state = s
	e.changesKnown = false
	e.deferred = ""
	e.report(s, "fetching", "Checking repository for changes")
	e.log.Info("Checking repository for changes")
	if e.starting {
		// A job checkout survives neither a crash nor a restart: wipe it and
		// create a brand-new spotless worktree from the fetched remote. When a
		// prepared plan already exists on the job's release branch, materialize
		// the clean worktree at that release branch's immutable tip so an
		// advancing default branch never invalidates a valid pushed release
		// commit while still rejecting any uncommitted local dirt.
		fetchBranch, checkoutRef := "", ""
		if s != nil && s.Job != nil && s.Job.WorkBranch != "" && s.Job.Plan != nil && !s.Job.NeedsPreparation {
			fetchBranch = s.Job.WorkBranch
			checkoutRef = "refs/heads/" + s.Job.WorkBranch
		}
		if err := e.git.recreateAt(ctx, fetchBranch, ""); err != nil {
			return err
		}
		if checkoutRef != "" {
			if tip := e.git.workBranchTip(ctx, fetchBranch); tip != "" {
				if err := e.git.advanceTo(ctx, tip); err != nil {
					return err
				}
			}
		}
	} else if err := e.git.open(ctx); err != nil {
		return err
	}
	if s == nil {
		s, err = e.bootstrap(ctx)
		if err != nil {
			return err
		}
	}
	e.state = s
	if s.Job != nil {
		stale, err := e.supersede(ctx, s)
		if err != nil {
			return err
		}
		if !stale {
			return e.resume(ctx, s)
		}
		// The dropped job's target is gone; start the next check from the
		// branch as it is now instead of reusing anything that described it.
	}
	now := e.now().UTC()
	head, err := e.git.releaseHead(ctx)
	if err != nil {
		return err
	}
	remoteHead, err := e.git.resolve(ctx, e.git.branchRef())
	if err != nil {
		return err
	}
	total, recent, err := e.git.changes(ctx, s.Released, head, now.Add(-time.Duration(e.config.BurstWindow)))
	if err != nil {
		return err
	}
	e.unreleased, e.recent, e.changesKnown = total, recent, true
	if s.Observed != head || s.ObservedRemote != remoteHead {
		s.Observed = head
		s.ObservedRemote = remoteHead
		s.ChangedAt = now
	}
	if err := e.save(s); err != nil {
		return err
	}
	if !force {
		ignored, err := e.onlyIgnoredChanges(ctx, s, total, head, remoteHead)
		if err != nil {
			return err
		}
		if ignored {
			e.deferred = "Waiting: unreleased changes touch only release_trigger_ignore paths"
			e.report(s, "waiting", e.deferred)
			e.log.Info("monitoring; changes touch only release_trigger_ignore paths", "unreleased_commits", total, "recent_commits", recent)
			return nil
		}
	}
	reason := due(e.config, s, total, recent, now)
	if force && total > 0 {
		reason = "forced cadence"
	}
	if reason == "" {
		if reason, err = e.triage(ctx, s, head, remoteHead, total, now); err != nil {
			return err
		}
	}
	if reason == "" {
		e.report(s, "waiting", "Waiting for release cadence or new commits")
		e.log.Info("monitoring", "unreleased_commits", total, "recent_commits", recent)
		return nil
	}
	// The host freezes the newest commit whose checks are green; the branch
	// head may be moving. Without a proved commit there is nothing to release.
	target := remoteHead
	start := ""
	if e.config.Target != "" {
		// Start exactly at the commit the host proved releasable.
		target, start = e.config.Target, e.config.Target
	} else {
		// Keep committed work left in this checkout, as before.
		if start, err = e.git.releaseHead(ctx); err != nil {
			return err
		}
	}
	e.report(s, "preparing", "Preparing release workspace: "+reason)
	// A new job starts from a clean checkout. Edits left behind by a job the
	// engine dropped as stale would otherwise refuse the switch forever.
	if err := e.git.discardWork(ctx); err != nil {
		return err
	}
	if err := e.git.advanceTo(ctx, start); err != nil {
		return err
	}
	workBranch, err := e.git.startBranch(ctx)
	if err != nil {
		return err
	}
	// Keep the proved baseline as the ancestry requirement: preparation may
	// merge the local work through a PR using squash or rebase.
	s.Job = &Job{Target: target, WorkBranch: workBranch, Started: now}
	if err := e.save(s); err != nil {
		return err
	}
	e.log.Info("release due", "reason", reason, "target", target, "work_branch", workBranch)
	return e.resume(ctx, s)
}

// onlyIgnoredChanges reports whether every path changed since the verified
// release, on the watched branch and in the preserved local head, matches
// release_trigger_ignore. Without a policy, unreleased commits or an
// established release (commit and time), and for an empty net diff, it is
// false, so first releases and the existing cadence are unchanged. A Git
// failure is returned rather than read as ignorable.
func (e *engine) onlyIgnoredChanges(ctx context.Context, s *State, total int, head, remoteHead string) (bool, error) {
	if len(e.config.ReleaseTriggerIgnore) == 0 || total == 0 || s.Released == "" || s.ReleasedAt.IsZero() {
		return false, nil
	}
	changed := 0
	for _, tip := range []string{remoteHead, head} {
		paths, err := e.git.changedPaths(ctx, s.Released, tip)
		if err != nil {
			return false, fmt.Errorf("inspect changed paths for release_trigger_ignore: %w", err)
		}
		for _, path := range paths {
			if !e.config.triggerIgnored(path) {
				return false, nil
			}
		}
		changed += len(paths)
		if head == remoteHead {
			break
		}
	}
	return changed > 0, nil
}

// supersede drops a pending job that no longer describes the repository. A job
// goes stale two ways: it outlives JobMaxAge, or another publisher tagged a
// commit it does not contain. Neither is an error — the next check starts from
// the branch as it stands now — but resuming the old target would publish a
// version the repository has already moved past.
func (e *engine) supersede(ctx context.Context, s *State) (bool, error) {
	j := s.Job
	if j == nil {
		return false, nil
	}
	reason := ""
	if !j.Started.IsZero() && e.now().Sub(j.Started) > time.Duration(e.config.JobMaxAge) {
		reason = fmt.Sprintf("pending job started %s", j.Started.UTC().Format(time.RFC3339))
	}
	if reason == "" {
		reason = e.supersededByTag(ctx, j)
	}
	if reason == "" {
		return false, nil
	}
	if e.log != nil {
		e.log.Info("Dropping stale release job", "reason", reason, "target", j.Target, "phase", j.Phase, "tries", j.Tries)
	}
	e.endPhase(s, "superseded")
	s.Job = nil
	if err := e.save(s); err != nil {
		return false, err
	}
	e.report(s, "waiting", "Dropped stale release job: "+reason)
	return true, nil
}

// supersededByTag names a tag on the branch that the pending job does not
// contain. The job's own proposed tag is excluded: publication may already have
// pushed it, and resume reconciles that case rather than dropping it.
func (e *engine) supersededByTag(ctx context.Context, j *Job) string {
	base := j.Target
	if j.Plan != nil && j.Plan.Commit != "" {
		base = j.Plan.Commit
	}
	if base == "" {
		return ""
	}
	branch, err := e.git.resolve(ctx, e.git.branchRef())
	if err != nil {
		// Without the branch head the tag check cannot tell what is included;
		// the age bound still limits the job.
		return ""
	}
	tags, err := e.git.tagRefs(ctx)
	if err != nil {
		if e.log != nil {
			e.log.Warn("Cannot list tags while checking a pending release", "error", err)
		}
		return ""
	}
	names := make([]string, 0, len(tags))
	for name := range tags {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if j.Plan != nil && name == j.Plan.Tag {
			continue
		}
		if j.Candidate != nil && name == j.Candidate.Tag {
			continue
		}
		commit := tags[name]
		if e.git.contains(ctx, branch, commit) != nil {
			// A tag outside this branch says nothing about this release.
			continue
		}
		if e.git.contains(ctx, base, commit) == nil {
			// The job's baseline, or its prepared commit, already includes it.
			continue
		}
		return fmt.Sprintf("tag %s is newer than the pending job", name)
	}
	return ""
}

func (e *engine) resume(ctx context.Context, s *State) error {
	j := s.Job
	if e.starting && legacySelectionFailure(j.Failure) {
		// Older versions counted selection errors as release attempts. Refund
		// only the last known setup failure, preserving earlier real failures.
		j.Tries = max(0, j.Tries-1)
		j.SetupFailure, j.Failure = j.Failure, ""
		j.RetryAt = time.Time{}
		if err := e.save(s); err != nil {
			return err
		}
		e.log.Info("Recovered attempt consumed by an invalid agent setting", "model", e.config.Agent.Model, "effort", e.config.Agent.Effort)
	}
	if e.now().Before(j.RetryAt) && !e.starting {
		e.report(s, "waiting", "Release retry eligible after "+j.RetryAt.Local().Format("15:04:05"))
		e.log.Info("retry scheduled", "at", j.RetryAt, "previous_error", j.Failure)
		return nil
	}
	if e.starting {
		e.log.Info("Resuming pending release on startup", "phase", j.Phase, "previous_error", j.Failure, "interruption", j.Interruption)
	}
	var candidates []*Result
	if j.Candidate != nil {
		candidates = append(candidates, j.Candidate)
	}
	if e.validatePlan(j.Plan) == nil && (j.Candidate == nil ||
		j.Candidate.Commit != j.Plan.Commit || j.Candidate.Tag != j.Plan.Tag ||
		!reflect.DeepEqual(j.Candidate.Plan, j.Plan)) {
		// Publication can finish before the agent delivers its receipt. Verify
		// the saved plan before launching another agent or checking availability,
		// even if an earlier retry moved back into preparation or left a receipt
		// for an older plan. Avoid repeating verification of an identical plan.
		candidate := &Result{Status: "released", Commit: j.Plan.Commit, Tag: j.Plan.Tag, Plan: j.Plan}
		if e.config.GitHubRepo() != "" {
			candidate.URL = "https://" + e.config.GitHub.Host + "/" + e.config.GitHubRepo() + "/releases/tag/" + url.PathEscape(j.Plan.Tag)
		}
		candidates = append(candidates, candidate)
	}
	for _, candidate := range candidates {
		e.report(s, "reconciling", "Verifying previous publication: "+candidate.Tag)
		e.log.Info("Reconciling previous publication", "tag", candidate.Tag)
		if err := e.verify(ctx, j.Target, *candidate); err == nil {
			return e.finish(ctx, s, *candidate)
		} else {
			if errors.Is(ctx.Err(), context.Canceled) {
				return e.interrupted(ctx, s, false)
			}
			// A speculative receipt may simply have no remote tag yet. Keep
			// the publisher's actionable failure for the preparation agent.
			if candidate == j.Candidate && j.Candidate != nil &&
				reflect.DeepEqual(j.Candidate.Plan, j.Plan) && j.Failure == err.Error() {
				// The publisher already retried this exact failure once without
				// changing it, so it needs a code or workflow repair that only
				// preparation may make.
				j.NeedsPreparation = true
				e.log.Info("Repeated publication verification failure; requesting preparation repair", "tag", candidate.Tag, "failure", j.Failure)
			}
			if candidate == j.Candidate || (j.Failure == "" && j.Phase != "ci" && j.Phase != "repairing") {
				j.Failure = err.Error()
			}
		}
	}
	if j.Tries >= e.config.Attempts {
		j.RetryAt = time.Time{}
		e.endPhase(s, "failed")
		if err := e.save(s); err != nil {
			return err
		}
		e.report(s, "blocked", j.Failure)
		return fmt.Errorf("%w; last failure: %s", ErrRetryBudgetExhausted, j.Failure)
	}
	j.Tries++
	j.AttemptStarted = e.now().UTC()
	j.PhaseStarted = time.Time{}
	j.Phases = nil
	j.Checks = nil
	j.Interruption = ""
	j.SetupFailure = ""
	j.RetryAt = e.now().Add(time.Duration(e.config.RetryDelay))
	// The target and consumed attempt are durable before any agent side effects.
	if err := e.save(s); err != nil {
		return err
	}
	e.report(s, "attempt", "Starting release attempt")
	r, err := e.publishAttempt(ctx, s)
	if err == nil && (r.Status != "released" || r.Commit == "" || r.Tag == "") {
		err = fmt.Errorf("agent has not released: %s", r.Detail)
	}
	if err == nil {
		j.Candidate = &r
		e.beginPhase(s, "verifying")
		if err := e.save(s); err != nil {
			return err
		}
		e.report(s, "verifying", "Verifying published release: "+r.Tag)
		err = e.verify(ctx, j.Target, r)
		if err == nil {
			return e.finish(ctx, s, r)
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return e.interrupted(ctx, s, true)
	}
	j.AttemptStarted = time.Time{}
	var setup *agentSetupError
	if errors.As(err, &setup) {
		j.Tries--
		j.SetupFailure = err.Error()
		j.RetryAt = time.Time{}
		e.endPhase(s, "failed")
		if saveErr := e.save(s); saveErr != nil {
			return saveErr
		}
		return err
	}
	detail := err.Error()
	if len(detail) > 64<<10 {
		detail = detail[len(detail)-(64<<10):]
	}
	j.AttemptStarted = time.Time{}
	j.Failure = detail
	j.RetryAt = e.now().Add(time.Duration(e.config.RetryDelay))
	e.endPhase(s, "failed")
	if saveErr := e.save(s); saveErr != nil {
		return saveErr
	}
	attemptErr := fmt.Errorf("release attempt %d/%d: %w", j.Tries, e.config.Attempts, err)
	if j.Tries >= e.config.Attempts {
		return errors.Join(ErrRetryBudgetExhausted, attemptErr)
	}
	return attemptErr
}

// Compatibility with the precise selector errors emitted before setup failures
// had their own persisted field. Never infer a refund from arbitrary tool errors.
func legacySelectionFailure(failure string) bool {
	failure = strings.TrimPrefix(failure, "preflight agent: ")
	for _, name := range []string{"Model", "Reasoning effort"} {
		if strings.HasPrefix(failure, "unknown "+name+" \"") && strings.Contains(failure, "\"; available values: ") {
			return true
		}
	}
	return false
}

func (e *engine) interrupted(ctx context.Context, s *State, refund bool) error {
	if refund {
		s.Job.Tries--
	}
	s.Job.AttemptStarted = time.Time{}
	e.endPhase(s, "interrupted")
	s.Job.Interruption = context.Cause(ctx).Error()
	s.Job.RetryAt = time.Time{}
	if err := e.save(s); err != nil {
		return err
	}
	e.log.Info("Release interrupted; saved for immediate resume", "reason", s.Job.Interruption, "phase", s.Job.Phase)
	return ctx.Err()
}
func (e *engine) verify(ctx context.Context, target string, r Result) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(e.config.VerificationTimeout))
	defer cancel()
	workBranch := ""
	if e.state != nil && e.state.Job != nil {
		workBranch = e.state.Job.WorkBranch
	}
	if err := e.git.verifyBranch(ctx, target, r, workBranch); err != nil {
		return err
	}
	if e.config.GitHubRepo() != "" {
		verifier := e.github
		verifier.config.GitHub.Workflows = append([]string{}, e.config.GitHub.Workflows...)
		if r.Plan != nil {
			verifier.config.GitHub.Workflows = append(verifier.config.GitHub.Workflows, r.Plan.GitHubWorkflows...)
		}
		var onJobs jobsObserver
		var tryRerun rerunDecider
		if e.state != nil && e.state.Job != nil {
			onJobs = e.recordWorkflowJobs
			tryRerun = e.makeRerunDecider(verifier)
		}
		if err := verifier.verifyWithHooks(ctx, r, onJobs, tryRerun); err != nil {
			return err
		}
	}
	if r.Plan == nil {
		return errors.New("publication has no validated destination plan")
	}
	if err := r.Plan.validateWithOptions(e.skipAuthProbes()); err != nil {
		return err
	}
	if r.Plan.Commit != r.Commit || r.Plan.Tag != r.Tag {
		return errors.New("receipt does not match its validated publication plan")
	}
	return e.git.withVerificationTree(ctx, r.Commit, func(tree checkout) error {
		run := func(env map[string]string, command ...string) error {
			if err := tree.checkVerificationTree(ctx, r.Commit); err != nil {
				return err
			}
			_, err := osrun.Run(ctx, tree.config.Directory, env, command...)
			return errors.Join(err, tree.checkVerificationTree(ctx, r.Commit))
		}
		planJSON, _ := json.Marshal(r.Plan)
		for _, destination := range r.Plan.Destinations {
			err := run(map[string]string{"RELEASE_COMMIT": r.Commit, "RELEASE_TAG": r.Tag, "RELEASE_TARGET": target, "RELEASE_DESTINATION": destination.Name, "RELEASE_URL": r.URL, "RELEASE_PLAN_JSON": string(planJSON)}, destination.Verify...)
			if err != nil {
				return fmt.Errorf("published destination %s: %w", destination.Name, err)
			}
		}
		if len(e.config.Verify) > 0 {
			err := run(map[string]string{"RELEASE_COMMIT": r.Commit, "RELEASE_TAG": r.Tag, "RELEASE_URL": r.URL, "RELEASE_TARGET": target, "RELEASE_REMOTE": e.config.Remote, "RELEASE_BRANCH": e.config.Branch}, e.config.Verify...)
			if err != nil {
				return fmt.Errorf("custom release verification: %w", err)
			}
		}
		return nil
	})
}

const defaultMaxJobReruns = 2

func (e *engine) maxJobReruns() int {
	if e.config.Workflow != nil && e.config.Workflow.MaxJobReruns > 0 {
		return e.config.Workflow.MaxJobReruns
	}
	return defaultMaxJobReruns
}

func (e *engine) recordWorkflowJobs(records []WorkflowJobRecord) {
	if e.state == nil || e.state.Job == nil || len(records) == 0 {
		return
	}
	if reflect.DeepEqual(e.state.Job.WorkflowJobs, records) {
		return
	}
	e.state.Job.WorkflowJobs = records
	if len(records) > 0 {
		e.state.Job.ActiveRunID = records[0].RunID
	}
	_ = e.save(e.state)
}

// makeRerunDecider builds a bounded, durable rerun-failed-jobs controller.
// Every rerun is persisted to state.json BEFORE invoking GitHub so restarts
// can never infinite-loop, and each (run_id, run_attempt) is triggered at most
// once.
func (e *engine) makeRerunDecider(gh github) rerunDecider {
	// Track recent in-process reruns so GitHub's brief eventual-consistency
	// lag before flipping status=queued does not cause a premature failure or
	// duplicate POST.
	gracePolls := make(map[string]int)
	return func(ctx context.Context, run workflowRun, failedJobs []workflowJob) (bool, error) {
		if e.state == nil || e.state.Job == nil || run.ID <= 0 || len(failedJobs) == 0 {
			return false, nil
		}
		job := e.state.Job
		if job.JobReruns == nil {
			job.JobReruns = make(map[string]int)
		}
		attemptKey := fmt.Sprintf("attempt:%d:%d", run.ID, run.Attempt)
		runKey := fmt.Sprintf("run:%d", run.ID)
		if job.JobReruns[attemptKey] > 0 {
			if gracePolls[attemptKey] > 0 && gracePolls[attemptKey] < 3 {
				gracePolls[attemptKey]++
				return true, nil
			}
			return false, nil
		}
		if job.JobReruns[runKey] >= e.maxJobReruns() {
			return false, nil
		}
		// Persist the consumed rerun budget BEFORE calling GitHub.
		job.JobReruns[runKey]++
		job.JobReruns[attemptKey] = 1
		if err := e.save(e.state); err != nil {
			return false, err
		}
		if err := gh.rerunFailedJobs(ctx, run.ID); err != nil {
			if e.log != nil {
				e.log.Warn("Could not rerun failed workflow jobs", "run_id", run.ID, "attempt", run.Attempt, "error", err)
			}
			return false, nil
		}
		gracePolls[attemptKey] = 1
		names := make([]string, 0, len(failedJobs))
		for _, fj := range failedJobs {
			names = append(names, fj.Name)
		}
		if e.log != nil {
			e.log.Info("Reran failed workflow jobs only", "workflow", run.Name, "run_id", run.ID, "attempt", run.Attempt, "failed_jobs", names)
		}
		e.report(e.state, e.state.Job.Phase, fmt.Sprintf("Rerunning failed jobs for %s (run %d)", run.Name, run.ID))
		return true, nil
	}
}

func (e *engine) finish(ctx context.Context, s *State, r Result) error {
	e.ensureMergeBack(ctx, s, &r)
	now := e.now().UTC()
	var event *NotificationEvent
	if s.Job != nil {
		n := e.notificationFor("verified", s.Job)
		n.Release, n.Commit, n.Tag = "release:"+r.Tag, r.Commit, r.Tag
		event = &n
	}
	e.endPhase(s, "done")
	s.recordVerified(r, now)
	s.Released = r.Commit
	s.ReleasedAt = now
	s.LastResult = &r
	s.Job = nil
	if err := e.save(s); err != nil {
		return err
	}
	e.verified = event
	e.changesKnown = false
	e.report(s, "complete", "Release verified: "+r.Tag)
	e.log.Info("release verified", "tag", r.Tag, "commit", r.Commit, "url", r.URL)
	return nil
}

// ensureMergeBack opens a pull request from the release work branch back to
// the configured default branch whenever the verified release commit is not yet
// contained in origin/<branch>. Best-effort: an already-verified immutable
// release is never rolled back if PR creation fails.
func (e *engine) ensureMergeBack(ctx context.Context, s *State, r *Result) {
	if e.config.GitHubRepo() == "" || s == nil || s.Job == nil || s.Job.WorkBranch == "" || s.Job.MergeBackPR != "" || r == nil || r.Commit == "" {
		return
	}
	if e.git.contains(ctx, e.git.branchRef(), r.Commit) == nil {
		return
	}
	e.report(s, "merging_back", "Opening merge-back PR for "+r.Tag)
	_, _ = e.git.git(ctx, "push", "origin", r.Commit+":refs/heads/"+s.Job.WorkBranch)
	title := fmt.Sprintf("Merge release %s back into %s", r.Tag, e.config.Branch)
	body := fmt.Sprintf("Release `%s` has been published and verified at `%s`.\n\nThis pull request merges the version bump and release fixes from `%s` back into `%s`.",
		r.Tag, r.Commit, s.Job.WorkBranch, e.config.Branch)
	prURL, err := e.github.ensureMergeBackPR(ctx, s.Job.WorkBranch, e.config.Branch, title, body)
	if err != nil {
		if e.log != nil {
			e.log.Warn("Could not open post-release merge-back pull request", "tag", r.Tag, "work_branch", s.Job.WorkBranch, "error", err)
		}
		return
	}
	if prURL != "" {
		s.Job.MergeBackPR = prURL
		if r.Detail == "" {
			r.Detail = "merge-back PR: " + prURL
		} else if !strings.Contains(r.Detail, prURL) {
			r.Detail += " (merge-back PR: " + prURL + ")"
		}
		if e.log != nil {
			e.log.Info("Opened post-release merge-back pull request", "tag", r.Tag, "pr", prURL)
		}
	}
}
