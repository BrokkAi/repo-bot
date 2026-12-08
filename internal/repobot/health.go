package repobot

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/osrun"
	"github.com/BrokkAi/repo-bot/internal/workspace"
)

// checkReader is the branch verdict this duty works from. The GitHub client
// supplies it in production; tests supply a verdict of their own.
type checkReader interface {
	checks(context.Context, string) (Checks, error)
}

// actionsRerunner requests GitHub Actions to rerun only the failed jobs of a
// workflow run. Implemented by githubClient; optional for synthetic tests.
type actionsRerunner interface {
	rerunFailedJobs(context.Context, int64) error
}

// historyReader lists recent branch commits and their combined verdicts. It
// lets the duty find a failure that is newer than the pending head.
type historyReader interface {
	branchHistory(context.Context, string, string) ([]historyNode, string, bool, error)
}

// headReader reports the current branch head, which is the only revision that
// can prove a repair is no longer needed on a moving branch.
type headReader interface {
	head(context.Context) (Inventory, error)
}

// failureHistory is what the GitHub client provides: the checks of a revision
// plus the recent history and the current head.
type failureHistory interface {
	checkReader
	historyReader
}

// Branch health states. "repaired" means this run published a commit; the next
// inventory is what proves the branch actually recovered.
const (
	healthGreen        = "green"
	healthPending      = "pending"
	healthUnreported   = "unreported"
	healthRed          = "red"
	healthRepaired     = "repaired"
	healthUnrepairable = "unrepairable"
)

// assess reports the branch's health and repairs a failing branch when this
// workspace still has attempts left for that failure signature. Reading the
// verdict is the run's work and its failure is the run's failure; a repair that
// does not land is reported as health, because the inventory is still true.
func assess(ctx context.Context, cfg Config, verdict checkReader, agent Agent, head string, log *slog.Logger) (*BranchHealth, error) {
	cfg, err := cfg.resolved()
	if err != nil {
		return nil, err
	}
	headChecks, err := verdict.checks(ctx, head)
	if err != nil {
		return nil, fmt.Errorf("read branch checks: %w", err)
	}
	health := &BranchHealth{State: headChecks.State, Head: head}
	for _, c := range headChecks.Failing {
		health.Failing = append(health.Failing, c.Name)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		return nil, err
	}
	// A green head resolves every older failure and closes obsolete repair PRs.
	if headChecks.State == healthGreen {
		if cfg.RepairMode == "pr" && saved != nil {
			closeRecoveredRepairPRs(ctx, cfg, saved, nil, head, log)
		}
		if saved != nil && (saved.Head != "" || len(saved.Failures) > 0) {
			if err := updateState(cfg, forget); err != nil {
				return nil, err
			}
		}
		return health, nil
	}
	// Even when the head is pending or has other failing checks, any individual
	// check that is now passing on the head has recovered: clear its budget and
	// close its obsolete repair PR.
	if saved != nil && len(saved.Failures) > 0 && len(headChecks.Passing) > 0 {
		passingSet := make(map[string]bool, len(headChecks.Passing))
		for _, name := range headChecks.Passing {
			passingSet[name] = true
		}
		var recovered []string
		for name := range saved.Failures {
			if passingSet[name] {
				recovered = append(recovered, name)
			}
		}
		if len(recovered) > 0 {
			sort.Strings(recovered)
			if cfg.RepairMode == "pr" {
				closeRecoveredRepairPRs(ctx, cfg, saved, recovered, head, log)
			}
			if err := updateState(cfg, forgetChecks(recovered)); err != nil {
				return nil, err
			}
			if saved, err = ReadState(cfg); err != nil {
				return nil, err
			}
		}
	}
	// On a moving branch the head is usually pending while the last known
	// failure is on a commit behind it. A pull request can repair that commit
	// without waiting for the head to stand still, so find it.
	checks := headChecks
	revision := head
	if headChecks.State != healthRed && cfg.RepairMode == "pr" {
		if history, ok := verdict.(failureHistory); ok {
			failed, failedChecks, found, err := newestFailedCommit(ctx, history, cfg.Branch, head, log)
			if err != nil {
				return nil, err
			}
			if found {
				checks = failedChecks
				revision = failed
				health.State = healthRed
				health.Failing = nil
				for _, c := range checks.Failing {
					health.Failing = append(health.Failing, c.Name)
				}
				health.Detail = fmt.Sprintf("The branch head %s is %s; repairing the newest failed commit %s.", short(head), headChecks.State, short(failed))
			}
		}
	}
	if checks.State != healthRed {
		// Pending or unreported: keep any budget for a failure that may still
		// be found behind the head. Only a green head or a passing check clears it.
		return health, nil
	}
	if cfg.InventoryOnly() {
		health.Detail = "No agent is configured for Repo Bot, so the failing branch is reported only."
		return health, nil
	}

	// Before spawning a coding agent, check whether any failing Actions job can
	// be resolved cheaply by rerunning ONLY the failed jobs (handling flakes,
	// runner timeouts, and transient outages without touching passing jobs or
	// spending an agent attempt).
	if rerunner, ok := verdict.(actionsRerunner); ok {
		if reran, rerunDetail, rerunErr := tryRerunFailedChecks(ctx, cfg, saved, checks.Failing, revision, rerunner, log); rerunErr != nil {
			return nil, rerunErr
		} else if reran {
			health.State = healthPending
			health.Detail = rerunDetail
			return health, nil
		}
	}

	// Select the target failure and budget. In PR mode, track and repair checks
	// independently so an unrelated flake cannot reset another check's budget
	// or open duplicate PRs. In direct-push mode, the repair must make the
	// entire head green at once so the combined failure signature applies.
	targetChecks := checks
	targetCheckName := ""
	signature := failureSignature(checks)
	attempts := 0
	lastFailure := ""
	if cfg.RepairMode == "pr" && len(checks.Failing) > 0 {
		selected, selectedSig, selectedAttempts, selectedLastFailure, waitingPR, exhausted := selectPRRepairTarget(ctx, cfg, saved, checks.Failing)
		if waitingPR != "" {
			health.State = healthPending
			health.Pushed = waitingPR
			health.Attempts = selectedAttempts
			health.Detail = "An open repair pull request is waiting: " + waitingPR
			return health, nil
		}
		if exhausted {
			health.State = healthUnrepairable
			health.Attempts = selectedAttempts
			failing := strings.Join(names(checks.Failing), ", ")
			if failing == "" {
				failing = "the reported failure"
			}
			health.Detail = fmt.Sprintf("Spent %d of %d repair attempts on %s without a healthy branch.", selectedAttempts, cfg.MaxRepairs, failing)
			if selectedLastFailure != "" {
				health.Detail += " Last attempt: " + selectedLastFailure
			}
			return health, nil
		}
		targetCheckName = selected.Name
		targetChecks = Checks{State: healthRed, Failing: []Check{selected}}
		signature = selectedSig
		attempts = selectedAttempts
		lastFailure = selectedLastFailure
	} else {
		if saved != nil && saved.Signature == signature {
			attempts = saved.Attempts
			lastFailure = saved.Failure
		}
		// An open pull request is the durable work item.
		if url := openRepairPR(ctx, cfg, signature); url != "" {
			health.State = healthPending
			health.Pushed = url
			health.Attempts = attempts
			health.Detail = "An open repair pull request is waiting: " + url
			return health, nil
		}
	}
	health.Attempts = attempts
	if attempts >= cfg.MaxRepairs {
		health.State = healthUnrepairable
		failing := strings.Join(names(targetChecks.Failing), ", ")
		if failing == "" {
			failing = "the reported failure"
		}
		health.Detail = fmt.Sprintf("Spent %d of %d repair attempts on %s without a healthy branch.", attempts, cfg.MaxRepairs, failing)
		if lastFailure != "" {
			health.Detail += " Last attempt: " + lastFailure
		}
		return health, nil
	}
	attempts++
	health.Attempts = attempts
	// The budget is spent before the agent starts. An attempt that crashes the
	// process still cost the repository an agent run, and must not be free.
	if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, "", "")); err != nil {
		return nil, err
	}
	guard := repairGuardFor(verdict, signature, true)
	if cfg.RepairMode == "pr" {
		if heads, ok := verdict.(headReader); ok {
			// A pull request keeps its revision. The current head proves the
			// repair is no longer needed as soon as the branch is green or the
			// specific failing check(s) pass on head.
			guard = headResolutionGuard(verdict, heads, signature, names(targetChecks.Failing))
		} else {
			guard = repairGuardFor(verdict, signature, false)
		}
	}
	pushed, failure := repair(ctx, cfg, targetChecks, revision, signature, agent, log, guard)
	if errors.Is(failure, errSuperseded) {
		// The branch moved between the check read and the preflight. No agent
		// ran, so this attempt is refunded; the next observation decides on the
		// newer head.
		if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts-1, "", errSuperseded.Error())); err != nil {
			return nil, err
		}
		health.Attempts = attempts - 1
		health.Detail = "A newer branch head superseded this repair before the agent started."
		return health, nil
	}
	if errors.Is(failure, errRepairObsolete) {
		// The checks turned green or reported a different failure while the
		// repair was running. The agent did run, so the attempt stays recorded,
		// but nothing is verified or published.
		health.Detail = strings.TrimPrefix(failure.Error(), errRepairObsolete.Error()+": ")
		if health.Detail == failure.Error() || health.Detail == "" {
			health.Detail = "The repair was abandoned because the branch no longer needs it."
		}
		if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if errors.Is(failure, errSupersededDuring) {
		// The branch moved while the agent or verification was working. The
		// agent did run, so the attempt is spent, but nothing built on the old
		// revision may be published.
		health.Detail = "A newer branch head superseded this repair before it could be published."
		if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if errors.Is(failure, errSupersededLate) {
		health.Detail = "A newer branch head superseded the verified repair; nothing was published."
		if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if failure != nil {
		health.Detail = truncate(failure.Error(), 2000)
		if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		if rejectedByProtection(failure) {
			// No further attempt on this revision can land, whatever the agent
			// writes, so the budget is not spent one attempt at a time.
			health.State = healthUnrepairable
		}
		return health, nil
	}
	if pushed == "" {
		health.Detail = "The agent left the branch unchanged; nothing was published."
		if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	health.State = healthRepaired
	health.Pushed = pushed
	if err := updateState(cfg, attemptCheck(targetCheckName, revision, signature, attempts, pushed, "")); err != nil {
		return nil, err
	}
	return health, nil
}

// failedCommitPages bounds the history scan. Three pages is 300 commits, far
// beyond a failure that is still worth repairing on a busy branch.
const failedCommitPages = 3

// failedCommitWindow bounds how old a red commit may be. A failure older than
// this has almost certainly been superseded by later work.
const failedCommitWindow = 24 * time.Hour

// newestFailedCommit finds the newest commit whose combined verdict is FAILURE,
// stopping at a newer green commit because that means the branch recovered.
// The head itself is skipped: the caller has already read its checks.
func newestFailedCommit(ctx context.Context, reader failureHistory, branch, head string, log *slog.Logger) (string, Checks, bool, error) {
	if branch == "" {
		return "", Checks{}, false, nil
	}
	cursor := ""
	for page := 0; page < failedCommitPages; page++ {
		nodes, next, more, err := reader.branchHistory(ctx, branch, cursor)
		if err != nil {
			return "", Checks{}, false, err
		}
		for _, node := range nodes {
			if !SHA(node.OID) || node.OID == head || node.Rollup == nil {
				continue
			}
			if at, err := time.Parse(time.RFC3339, node.CommittedAt); err == nil && time.Since(at) > failedCommitWindow {
				return "", Checks{}, false, nil
			}
			switch node.Rollup.State {
			case "SUCCESS":
				// Every commit newer than the failure has been passed; this one
				// is green, so the branch recovered.
				return "", Checks{}, false, nil
			case "FAILURE":
				checks, err := reader.checks(ctx, node.OID)
				if err != nil {
					return "", Checks{}, false, err
				}
				if checks.State != healthRed {
					// The rollup and the check runs disagree (a re-run or a
					// stale rollup). Wait for the check runs to settle instead
					// of repairing a revision the API does not call red.
					return "", Checks{}, false, nil
				}
				if log != nil {
					log.Info("Found a failed commit behind the pending head", "commit", short(node.OID), "head", short(head), "failing", names(checks.Failing))
				}
				return node.OID, checks, true, nil
			}
		}
		if !more || next == "" {
			break
		}
		cursor = next
	}
	return "", Checks{}, false, nil
}

// headResolutionGuard keeps a pull-request repair alive while the head is
// pending or failing, and abandons it when the current head is green or every
// targeted check is already passing on the current head.
func headResolutionGuard(verdict checkReader, heads headReader, signature string, targetChecks []string) repairGuard {
	return func(ctx context.Context, _ string) (bool, string, error) {
		inventory, err := heads.head(ctx)
		if err != nil {
			return false, "", err
		}
		checks, err := verdict.checks(ctx, inventory.Head)
		if err != nil {
			return false, "", err
		}
		if checks.State == healthGreen {
			return false, fmt.Sprintf("The branch is now green at %s; the repair was abandoned.", short(inventory.Head)), nil
		}
		if len(targetChecks) > 0 && len(checks.Passing) > 0 {
			passing := make(map[string]bool, len(checks.Passing))
			for _, name := range checks.Passing {
				passing[name] = true
			}
			allPassed := true
			for _, target := range targetChecks {
				if !passing[target] {
					allPassed = false
					break
				}
			}
			if allPassed {
				return false, fmt.Sprintf("Target check(s) %s are now passing at %s; the repair was abandoned.", strings.Join(targetChecks, ", "), short(inventory.Head)), nil
			}
		}
		return true, "", nil
	}
}

// forget clears what this workspace remembers about failing revisions.
func forget(s *State) {
	s.Head, s.Signature, s.Attempts, s.Pushed, s.Failure = "", "", 0, "", ""
	s.Failures = nil
}

// forgetChecks clears only the named recovered checks, leaving other active
// failing checks and their budgets intact.
func forgetChecks(recovered []string) func(*State) {
	return func(s *State) {
		if s.Failures == nil {
			return
		}
		for _, name := range recovered {
			delete(s.Failures, name)
		}
		if len(s.Failures) == 0 {
			s.Failures = nil
		}
	}
}

// attemptCheck records one repair attempt both on the per-check failure record
// (when checkName is non-empty) and on the top-level legacy summary fields.
func attemptCheck(checkName, head, signature string, attempts int, pushed, failure string) func(*State) {
	return func(s *State) {
		s.Head, s.Signature, s.Attempts, s.Pushed, s.Failure = head, signature, attempts, pushed, failure
		if checkName == "" {
			return
		}
		if s.Failures == nil {
			s.Failures = make(map[string]*CheckFailure)
		}
		cf := s.Failures[checkName]
		if cf == nil {
			cf = &CheckFailure{Check: checkName}
			s.Failures[checkName] = cf
		}
		cf.Revision = head
		cf.Signature = signature
		cf.Attempts = attempts
		if pushed != "" {
			cf.Pushed = pushed
		}
		cf.Failure = failure
		cf.Updated = time.Now().UTC()
	}
}

// tryRerunFailedChecks checks whether any failing GitHub Actions check should
// be retried via rerun-failed-jobs before launching a coding agent. Transient
// conclusions (timed_out, startup_failure, stale) get up to 2 reruns; a normal
// failure gets 1 flake rerun only on its first failing revision (never if the
// same check already failed on an earlier commit). Rerun counts are persisted
// BEFORE calling GitHub so crashes can never infinite-loop.
func tryRerunFailedChecks(ctx context.Context, cfg Config, saved *State, failing []Check, revision string, rerunner actionsRerunner, log *slog.Logger) (bool, string, error) {
	// Index already-rerun workflow run IDs across all tracked checks so two
	// failing checks belonging to the same workflow run can never trigger
	// duplicate reruns across consecutive polls.
	alreadyReranRun := make(map[int64]bool)
	if saved != nil {
		for _, cf := range saved.Failures {
			if cf != nil && cf.LastRerunRunID > 0 {
				alreadyReranRun[cf.LastRerunRunID] = true
			}
		}
	}
	reranRuns := make(map[int64]bool)
	var reranNames []string
	var reranIDs []int64
	for _, c := range failing {
		if c.RunID <= 0 || reranRuns[c.RunID] || alreadyReranRun[c.RunID] {
			continue
		}
		var cf *CheckFailure
		if saved != nil && saved.Failures != nil {
			cf = saved.Failures[c.Name]
		}
		transient := transientConclusion(c.Conclusion)
		maxReruns := 1
		if transient {
			maxReruns = 2
		}
		currentReruns := 0
		if cf != nil {
			currentReruns = cf.Reruns
		}
		if currentReruns >= maxReruns {
			continue
		}
		// For a regular code/test failure (not transient infra), skip flake
		// rerun if we already saw this exact check fail on a different earlier
		// commit — multi-commit failures are deterministic.
		if !transient && cf != nil && cf.Revision != "" && cf.Revision != revision {
			continue
		}
		// Persist the rerun marker atomically for EVERY failing check sharing
		// this runID BEFORE calling GitHub.
		runID := c.RunID
		var sharing []Check
		for _, other := range failing {
			if other.RunID == runID {
				sharing = append(sharing, other)
			}
		}
		if err := updateState(cfg, func(s *State) {
			if s.Failures == nil {
				s.Failures = make(map[string]*CheckFailure)
			}
			now := time.Now().UTC()
			for _, sc := range sharing {
				sig := failureSignature(Checks{Failing: []Check{sc}})
				entry := s.Failures[sc.Name]
				if entry == nil {
					entry = &CheckFailure{Check: sc.Name, Signature: sig}
					s.Failures[sc.Name] = entry
				}
				entry.Conclusion = sc.Conclusion
				entry.Revision = revision
				entry.LastRerunRunID = runID
				entry.Reruns++
				entry.Updated = now
			}
		}); err != nil {
			return false, "", err
		}
		if err := rerunner.rerunFailedJobs(ctx, runID); err != nil {
			if log != nil {
				log.Warn("Could not rerun failed workflow jobs", "check", c.Name, "run_id", runID, "error", err)
			}
			continue
		}
		reranRuns[runID] = true
		alreadyReranRun[runID] = true
		for _, sc := range sharing {
			reranNames = append(reranNames, sc.Name)
		}
		reranIDs = append(reranIDs, runID)
		if log != nil {
			log.Info("Reran failed workflow jobs before repair", "check", c.Name, "run_id", runID, "conclusion", c.Conclusion)
		}
	}
	if len(reranIDs) == 0 {
		return false, "", nil
	}
	return true, fmt.Sprintf("Reran failed jobs for %s (run %d) to check for a transient failure before repairing.", strings.Join(reranNames, ", "), reranIDs[0]), nil
}

// selectPRRepairTarget chooses one failing check to repair in PR mode.
// Each check keeps an independent budget and PR branch keyed by its own
// signature, so a second flaky check never resets or duplicates an existing
// repair PR. Checks whose open repair PR is pending/green are skipped so other
// failing checks can still make progress.
func selectPRRepairTarget(ctx context.Context, cfg Config, saved *State, failing []Check) (selected Check, sig string, attempts int, lastFailure string, waitingPR string, exhausted bool) {
	sorted := append([]Check(nil), failing...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var firstWaitingPR string
	var firstWaitingAttempts int
	var maxExhaustedAttempts int
	var maxExhaustedFailure string

	for _, c := range sorted {
		cSig := failureSignature(Checks{Failing: []Check{c}})
		cAttempts := 0
		cLastFailure := ""
		if saved != nil {
			if saved.Failures != nil {
				if cf := saved.Failures[c.Name]; cf != nil {
					cAttempts = cf.Attempts
					cLastFailure = cf.Failure
				}
			}
			// Migrate legacy single-signature state when this check matches.
			if cAttempts == 0 && saved.Signature == cSig && saved.Attempts > 0 {
				cAttempts = saved.Attempts
				cLastFailure = saved.Failure
			}
		}
		if pr := openRepairPRInfo(ctx, cfg, cSig); pr != nil && pr.URL != "" {
			if !pr.ChecksFailing {
				if firstWaitingPR == "" {
					firstWaitingPR = pr.URL
					firstWaitingAttempts = cAttempts
				}
				continue
			}
			// The open repair PR's own CI failed; allow a follow-up attempt if
			// budget remains instead of letting the broken PR sit forever.
		}
		if cAttempts >= cfg.MaxRepairs {
			if cAttempts >= maxExhaustedAttempts {
				maxExhaustedAttempts = cAttempts
				maxExhaustedFailure = cLastFailure
			}
			continue
		}
		return c, cSig, cAttempts, cLastFailure, "", false
	}
	if firstWaitingPR != "" {
		return Check{}, "", firstWaitingAttempts, "", firstWaitingPR, false
	}
	return Check{}, "", maxExhaustedAttempts, maxExhaustedFailure, "", true
}

// repair runs one agent attempt against the exact failing revision in a private
// worktree and publishes the result only when the operator's verification
// passes. It reports the published commit, or an empty name when the agent
// changed nothing.
func repair(ctx context.Context, cfg Config, checks Checks, head, signature string, agent Agent, log *slog.Logger, guard repairGuard) (string, error) {
	// A direct push must stand on the exact failing revision. A pull request
	// names the revision it fixes and is updated by the next attempt for the
	// same failure, so unrelated commits on the base must not cancel it.
	checkLatest := cfg.RepairMode != "pr"
	return repairAt(ctx, cfg, head, repairPrompt(cfg, cfg.Branch, head, checks.Failing, ""),
		fmt.Sprintf("Repair failing checks on %s\n\nFailing at %s: %s.\n", cfg.Branch, short(head), strings.Join(names(checks.Failing), ", ")),
		checkLatest, signature, workspace.Health, guard, log, agent)
}

var (
	errSuperseded       = errors.New("the branch head moved before the repair started")
	errSupersededDuring = errors.New("the branch head moved while the repair was running")
	errSupersededLate   = errors.New("the branch head moved while the repair was being verified")
	errRepairObsolete   = errors.New("the repair is no longer needed")
)

// repairGuard reports whether a repair is still needed for the revision it was
// started on. It returns needed=false and a human-readable detail when the
// failure is gone or has changed.
type repairGuard func(context.Context, string) (needed bool, detail string, err error)

// repairAt is the one repair path: a private workspace at revision, one agent
// attempt kept honest by watching the branch head, the operator's verification,
// then a fast-forward push or a pull request. prompt and message describe the
// work, so a failing branch and a failing release share the same guarantees.
// kind names the workspace family; branch health and release escalation use
// different families so the two duties can repair at the same time without
// sharing a checkout.
func repairAt(ctx context.Context, cfg Config, revision, prompt, message string, checkLatest bool, repairKey string, kind workspace.Kind, guard repairGuard, log *slog.Logger, agent Agent) (string, error) {
	return repairOnto(ctx, cfg, cfg.Branch, revision, prompt, message, checkLatest, repairKey, kind, guard, log, agent)
}

func repairOnto(ctx context.Context, cfg Config, targetBranch, revision, prompt, message string, checkLatest bool, repairKey string, kind workspace.Kind, guard repairGuard, log *slog.Logger, agent Agent) (string, error) {
	report := observe(ctx)
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.Timeout))
		defer cancel()
	}
	// A direct push must never outlive its base. The watcher below cancels this
	// context as soon as the branch head moves, so an agent working on an
	// already-superseded revision stops instead of running out its timeout. A
	// pull request may outlive its base: it is based on the revision it names.
	ctx, cancelRepair := context.WithCancelCause(ctx)
	defer cancelRepair(nil)

	report(Progress{Phase: "repairing", Task: "Preparing a checkout at " + short(revision)})
	clone := checkout{config: cfg}
	if err := clone.open(ctx); err != nil {
		return "", err
	}
	if checkLatest {
		latest, err := clone.branchHead(ctx)
		if err != nil {
			return "", err
		}
		if latest != revision {
			return "", fmt.Errorf("%w: %s is now at %s", errSuperseded, cfg.Branch, short(latest))
		}
	}
	stopHeadWatch := func() {}
	if checkLatest && cfg.Branch != "" && SHA(revision) {
		stopHeadWatch = watchBranchHead(ctx, clone, cfg.Branch, revision, cancelRepair, repairHeadInterval(time.Duration(cfg.Poll)), log)
	}
	defer stopHeadWatch()
	stopCheckWatch := func() {}
	if guard != nil && SHA(revision) {
		stopCheckWatch = watchRepairChecks(ctx, guard, revision, cancelRepair, repairHeadInterval(time.Duration(cfg.Poll)), log)
	}
	defer stopCheckWatch()
	workspaces := workspaceManager(cfg)
	lease, err := workspaces.Acquire(ctx, kind, strings.ToLower(rand.Text()), revision, workspace.Options{})
	if err != nil {
		if cause := repairCanceled(ctx); cause != nil {
			return "", cause
		}
		return "", err
	}
	defer func() {
		// Dropping is cleanup, not repair work: let it finish even when the
		// attempt was canceled, but not forever.
		dropCtx, dropCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer dropCancel()
		if err := workspaces.Drop(dropCtx, lease); err != nil && log != nil {
			log.Warn("Could not remove repair workspace", "workspace", lease.Dir, "error", err)
		}
	}()
	work := clone
	work.config.Directory = lease.Dir
	if agent == nil {
		agent = agentProcess{config: work.config, log: log}
	}
	report(Progress{Phase: "repairing", Task: "Repairing " + short(revision)})
	if _, err := agent.Execute(ctx, prompt+"\n\n"+instructions(cfg, work.config.Directory)); err != nil {
		if cause := repairCanceled(ctx); cause != nil {
			return "", cause
		}
		return "", fmt.Errorf("repair agent: %w", err)
	}
	if cause := repairCanceled(ctx); cause != nil {
		return "", cause
	}
	stopCheckWatch()
	if err := repairStillNeeded(ctx, guard, revision); err != nil {
		return "", err
	}
	if len(cfg.Verify) > 0 {
		report(Progress{Phase: "verifying", Task: strings.Join(cfg.Verify, " ")})
		if out, err := osrun.Run(ctx, work.config.Directory, nil, cfg.Verify...); err != nil {
			if cause := repairCanceled(ctx); cause != nil {
				return "", cause
			}
			return "", fmt.Errorf("repair failed verification: %w: %s", err, truncate(out, 2000))
		}
	}
	if err := repairStillNeeded(ctx, guard, revision); err != nil {
		return "", err
	}
	committed, err := work.commit(ctx, revision, message)
	if err != nil {
		if cause := repairCanceled(ctx); cause != nil {
			return "", cause
		}
		return "", err
	}
	if committed == "" {
		return "", nil
	}
	if cause := repairCanceled(ctx); cause != nil {
		return "", cause
	}
	if cfg.DryRun {
		return "", errors.New("dry run: the repair was committed locally and not published")
	}
	if checkLatest {
		// A repair that took long enough for the branch to move is stale in
		// either publication mode. A direct push would be refused by Git; a
		// pull request would still point at the revision the branch has
		// already left behind, so nobody should be asked to review it.
		if _, err := work.git(ctx, "fetch", "--prune", "origin", "+refs/heads/"+cfg.Branch+":refs/remotes/origin/"+cfg.Branch); err != nil {
			if cause := repairCanceled(ctx); cause != nil {
				return "", cause
			}
			return "", err
		}
		latest, err := work.branchHead(ctx)
		if err != nil {
			if cause := repairCanceled(ctx); cause != nil {
				return "", cause
			}
			return "", err
		}
		if latest != revision {
			return "", fmt.Errorf("%w: %s is now at %s", errSupersededLate, cfg.Branch, short(latest))
		}
	}
	if err := repairStillNeeded(ctx, guard, revision); err != nil {
		return "", err
	}
	// The bot's own push moves the branch. Stop the head watcher before
	// publishing so it cannot mistake that push for outside movement and
	// cancel a repair that is already landing.
	stopHeadWatch()
	if cfg.RepairMode == "pr" {
		report(Progress{Phase: "publishing", Task: "Opening a repair pull request"})
		url, err := work.publishPR(ctx, committed, repairKey, message)
		if err != nil {
			if cause := repairCanceled(ctx); cause != nil {
				return "", cause
			}
			return "", fmt.Errorf("publish repair pull request: %w", err)
		}
		return url, nil
	}
	if targetBranch == "" {
		targetBranch = cfg.Branch
	}
	report(Progress{Phase: "publishing", Task: "Pushing " + short(committed) + " to " + targetBranch})
	if err := work.publishBranch(ctx, committed, targetBranch); err != nil {
		if cause := repairCanceled(ctx); cause != nil {
			return "", cause
		}
		return "", fmt.Errorf("publish repair: %w", err)
	}
	return committed, nil
}

type repairPR struct {
	Number        int
	URL           string
	ChecksFailing bool
}

// openRepairPR returns the URL of an open pull request for this failure
// signature.
func openRepairPR(ctx context.Context, cfg Config, signature string) string {
	if pr := openRepairPRInfo(ctx, cfg, signature); pr != nil {
		return pr.URL
	}
	return ""
}

// openRepairPRInfo inspects an open repair PR for this failure signature,
// including whether the PR's own status checks failed. A lookup failure is not
// fatal; plain URL output from minimal test doubles is also accepted.
func openRepairPRInfo(ctx context.Context, cfg Config, signature string) *repairPR {
	if cfg.RepairMode != "pr" || cfg.GitHubRepo() == "" || signature == "" {
		return nil
	}
	branch := "repo-bot/repair-" + short(signature)
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}
	if cfg.GitHub.Host != "" {
		env["GH_HOST"] = cfg.GitHub.Host
	}
	out, err := osrun.Run(ctx, "", env,
		"gh", "pr", "list", "--repo", cfg.GitHubRepo(), "--head", branch, "--state", "open", "--json", "number,url,statusCheckRollup")
	if err != nil {
		return nil
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "https://") {
		return &repairPR{URL: trimmed}
	}
	var prs []struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
		Rollup []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			State      string `json:"state"`
		} `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal([]byte(trimmed), &prs); err != nil || len(prs) == 0 || !strings.HasPrefix(prs[0].URL, "https://") {
		return nil
	}
	pr := &repairPR{Number: prs[0].Number, URL: prs[0].URL}
	for _, item := range prs[0].Rollup {
		if strings.EqualFold(item.Status, "COMPLETED") && failingConclusion(strings.ToLower(item.Conclusion)) {
			pr.ChecksFailing = true
			break
		}
		if strings.EqualFold(item.State, "FAILURE") || strings.EqualFold(item.State, "ERROR") {
			pr.ChecksFailing = true
			break
		}
	}
	return pr
}

// closeRecoveredRepairPRs closes obsolete open repair PRs whose failing check
// has recovered on head. Passing recovered==nil means the entire branch is
// green and every tracked repair PR should be closed. Best-effort: failures
// are logged and never block a healthy observation.
func closeRecoveredRepairPRs(ctx context.Context, cfg Config, saved *State, recovered []string, head string, log *slog.Logger) {
	if cfg.RepairMode != "pr" || cfg.GitHubRepo() == "" || saved == nil {
		return
	}
	sigs := make(map[string]string) // signature -> check label
	if recovered == nil {
		for name, cf := range saved.Failures {
			if cf != nil && cf.Signature != "" && cf.Pushed != "" {
				sigs[cf.Signature] = name
			}
		}
		if saved.Signature != "" && strings.HasPrefix(saved.Pushed, "https://") {
			if _, exists := sigs[saved.Signature]; !exists {
				sigs[saved.Signature] = cfg.Branch
			}
		}
	} else {
		for _, name := range recovered {
			if cf := saved.Failures[name]; cf != nil && cf.Signature != "" && cf.Pushed != "" {
				sigs[cf.Signature] = name
			}
		}
	}
	if len(sigs) == 0 {
		return
	}
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}
	if cfg.GitHub.Host != "" {
		env["GH_HOST"] = cfg.GitHub.Host
	}
	for sig, label := range sigs {
		pr := openRepairPRInfo(ctx, cfg, sig)
		if pr == nil || pr.URL == "" {
			continue
		}
		target := pr.URL
		if pr.Number > 0 {
			target = fmt.Sprintf("%d", pr.Number)
		}
		comment := fmt.Sprintf("Closing obsolete repair PR: `%s` is passing again on `%s` at `%s`.", label, cfg.Branch, short(head))
		if _, err := osrun.Run(ctx, "", env, "gh", "pr", "close", target, "--repo", cfg.GitHubRepo(), "--delete-branch", "--comment", comment); err != nil {
			if log != nil {
				log.Debug("Could not close obsolete repair PR", "pr", target, "error", err)
			}
			continue
		}
		if log != nil {
			log.Info("Closed obsolete repair PR after recovery", "pr", pr.URL, "check", label, "head", short(head))
		}
	}
}

// repairGuardFor builds the guard for a branch failure. Green checks always make
// the repair obsolete. A direct push also stops when the failure on its exact
// revision changes; a pull request keeps working through a changed or flaky
// check set, because the next observation will start a fresh repair for a
// genuinely different failure instead of throwing away this attempt.
func repairGuardFor(verdict checkReader, signature string, exactFailure bool) repairGuard {
	return func(ctx context.Context, revision string) (bool, string, error) {
		checks, err := verdict.checks(ctx, revision)
		if err != nil {
			return false, "", err
		}
		switch {
		case checks.State == healthGreen:
			return false, fmt.Sprintf("The checks on %s are now green; the repair was abandoned.", short(revision)), nil
		case exactFailure && checks.State == healthRed && failureSignature(checks) != signature:
			return false, fmt.Sprintf("The failing checks on %s changed; the repair was abandoned.", short(revision)), nil
		default:
			return true, "", nil
		}
	}
}

// watchRepairChecks cancels a repair when the checks on its base revision turn
// green or report a different failure, even if the head has not moved. A
// transient read failure is retried on the next tick; the explicit checks
// before verification and publication remain the final guard.
func watchRepairChecks(ctx context.Context, guard repairGuard, revision string, cancel context.CancelCauseFunc, interval time.Duration, log *slog.Logger) func() {
	if guard == nil || interval <= 0 {
		return func() {}
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				needed, detail, err := guard(watchCtx, revision)
				if err != nil {
					if log != nil && watchCtx.Err() == nil {
						log.Debug("check branch failure during repair", "error", err)
					}
					continue
				}
				if !needed {
					if watchCtx.Err() != nil {
						// The head watcher or the caller already has a more
						// specific cause; do not overwrite it.
						return
					}
					cancel(fmt.Errorf("%w: %s", errRepairObsolete, detail))
					return
				}
			}
		}
	}()
	return func() {
		stopWatch()
		<-done
	}
}

// repairStillNeeded asks the guard once more, so a check re-run that lands
// between watcher ticks is not verified or published.
func repairStillNeeded(ctx context.Context, guard repairGuard, revision string) error {
	if guard == nil {
		return nil
	}
	if cause := repairCanceled(ctx); cause != nil {
		return cause
	}
	needed, detail, err := guard(ctx, revision)
	if err != nil {
		if cause := repairCanceled(ctx); cause != nil {
			return cause
		}
		return err
	}
	if !needed {
		return fmt.Errorf("%w: %s", errRepairObsolete, detail)
	}
	return nil
}

// repairHeadInterval is how often an in-flight repair rechecks its base: both
// the branch-head watcher and the failure watcher use it. It follows a short
// poll interval, and caps a long one so a repair cannot keep working on a stale
// base for the whole poll.
func repairHeadInterval(poll time.Duration) time.Duration {
	if poll <= 0 || poll > time.Minute {
		return time.Minute
	}
	return poll
}

// watchBranchHead cancels a repair as soon as the remote branch no longer
// points at the revision the repair started from. It cancels with
// errSupersededDuring; a transient remote read failure is retried on the next
// tick, and the explicit check before publishing remains the final guard.
func watchBranchHead(ctx context.Context, clone checkout, branch, revision string, cancel context.CancelCauseFunc, interval time.Duration, log *slog.Logger) func() {
	if interval <= 0 {
		return func() {}
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				latest, err := clone.remoteHead(watchCtx, branch)
				if err != nil {
					if log != nil && watchCtx.Err() == nil {
						log.Debug("check branch head during repair", "error", err)
					}
					continue
				}
				if latest != revision {
					cancel(fmt.Errorf("%w: %s is now at %s", errSupersededDuring, branch, short(latest)))
					return
				}
			}
		}
	}()
	return func() {
		stopWatch()
		<-done
	}
}

// repairCanceled returns the cause when one of the repair watchers stopped this
// attempt, or nil for any other error or cancellation.
func repairCanceled(ctx context.Context) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, errSupersededDuring) || errors.Is(cause, errRepairObsolete) {
		return cause
	}
	return nil
}

// branchHead is the branch tip as the last fetch saw it.
func (g checkout) branchHead(ctx context.Context) (string, error) {
	head, err := g.git(ctx, "rev-parse", "refs/remotes/origin/"+g.config.Branch)
	if err != nil {
		return "", fmt.Errorf("resolve the branch head: %w", err)
	}
	return head, nil
}

// remoteHead reads the branch tip from the remote without changing the clone.
// It is the cheap periodic read an in-flight repair uses.
func (g checkout) remoteHead(ctx context.Context, branch string) (string, error) {
	out, err := g.git(ctx, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 || !SHA(fields[0]) {
		return "", fmt.Errorf("remote branch %s has no usable head", branch)
	}
	return fields[0], nil
}

func names(checks []Check) []string {
	out := make([]string, 0, len(checks))
	for _, c := range checks {
		out = append(out, c.Name)
	}
	return out
}

func short(revision string) string {
	if len(revision) > 8 {
		return revision[:8]
	}
	return revision
}
