package repobot

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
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
	// A green head resolves every older failure.
	if headChecks.State == healthGreen {
		if saved != nil && saved.Head != "" {
			if err := updateState(cfg, forget); err != nil {
				return nil, err
			}
		}
		return health, nil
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
		// be found behind the head. Only a green head clears it.
		return health, nil
	}
	if cfg.InventoryOnly() {
		health.Detail = "No agent is configured for Repo Bot, so the failing branch is reported only."
		return health, nil
	}
	signature := failureSignature(checks)
	attempts := 0
	if saved != nil && saved.Signature == signature {
		attempts = saved.Attempts
	}
	health.Attempts = attempts
	// An open pull request is the durable work item. Do not spend another
	// agent attempt rewriting it on every observation of a moving branch.
	if url := openRepairPR(ctx, cfg, signature); url != "" {
		health.State = healthPending
		health.Pushed = url
		health.Detail = "An open repair pull request is waiting: " + url
		return health, nil
	}
	if attempts >= cfg.MaxRepairs {
		health.State = healthUnrepairable
		failing := strings.Join(names(checks.Failing), ", ")
		if failing == "" {
			failing = "the reported failure"
		}
		health.Detail = fmt.Sprintf("Spent %d of %d repair attempts on %s without a healthy branch.", attempts, cfg.MaxRepairs, failing)
		if saved != nil && saved.Failure != "" {
			health.Detail += " Last attempt: " + saved.Failure
		}
		return health, nil
	}
	attempts++
	health.Attempts = attempts
	// The budget is spent before the agent starts. An attempt that crashes the
	// process still cost the repository an agent run, and must not be free.
	if err := updateState(cfg, attempt(revision, signature, attempts, "", "")); err != nil {
		return nil, err
	}
	guard := repairGuardFor(verdict, signature, true)
	if cfg.RepairMode == "pr" {
		if heads, ok := verdict.(headReader); ok {
			// A pull request keeps its revision. Only the current head can
			// prove the failure is gone.
			guard = headResolutionGuard(verdict, heads, signature)
		} else {
			guard = repairGuardFor(verdict, signature, false)
		}
	}
	pushed, failure := repair(ctx, cfg, checks, revision, signature, agent, log, guard)
	if errors.Is(failure, errSuperseded) {
		// The branch moved between the check read and the preflight. No agent
		// ran, so this attempt is refunded; the next observation decides on the
		// newer head.
		if err := updateState(cfg, attempt(revision, signature, attempts-1, "", errSuperseded.Error())); err != nil {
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
		if err := updateState(cfg, attempt(revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if errors.Is(failure, errSupersededDuring) {
		// The branch moved while the agent or verification was working. The
		// agent did run, so the attempt is spent, but nothing built on the old
		// revision may be published.
		health.Detail = "A newer branch head superseded this repair before it could be published."
		if err := updateState(cfg, attempt(revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if errors.Is(failure, errSupersededLate) {
		health.Detail = "A newer branch head superseded the verified repair; nothing was published."
		if err := updateState(cfg, attempt(revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if failure != nil {
		health.Detail = truncate(failure.Error(), 2000)
		if err := updateState(cfg, attempt(revision, signature, attempts, "", health.Detail)); err != nil {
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
		if err := updateState(cfg, attempt(revision, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	health.State = healthRepaired
	health.Pushed = pushed
	if err := updateState(cfg, attempt(revision, signature, attempts, pushed, "")); err != nil {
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
// pending or failing, and abandons it only when the current head is green.
// Unlike the exact-revision guard, a moving or differently failing head is not
// enough to discard work that can still be reviewed and merged.
func headResolutionGuard(verdict checkReader, heads headReader, signature string) repairGuard {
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
		return true, "", nil
	}
}

// forget clears what this workspace remembers about a failing revision.
func forget(s *State) {
	s.Head, s.Signature, s.Attempts, s.Pushed, s.Failure = "", "", 0, "", ""
}

// attempt records one repair attempt against a failure signature. Head is the
// revision the attempt used, but the budget belongs to the signature.
func attempt(head, signature string, attempts int, pushed, failure string) func(*State) {
	return func(s *State) {
		s.Head, s.Signature, s.Attempts, s.Pushed, s.Failure = head, signature, attempts, pushed, failure
	}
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
	report(Progress{Phase: "publishing", Task: "Pushing " + short(committed) + " to " + cfg.Branch})
	if err := work.publish(ctx, committed); err != nil {
		if cause := repairCanceled(ctx); cause != nil {
			return "", cause
		}
		return "", fmt.Errorf("publish repair: %w", err)
	}
	return committed, nil
}

// openRepairPR returns the URL of an open pull request for this failure
// signature. A lookup failure is not fatal: the caller falls back to starting a
// new attempt, which will reuse the same branch if the PR is still open.
func openRepairPR(ctx context.Context, cfg Config, signature string) string {
	if cfg.RepairMode != "pr" || cfg.GitHubRepo() == "" || signature == "" {
		return ""
	}
	branch := "repo-bot/repair-" + short(signature)
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}
	if cfg.GitHub.Host != "" {
		env["GH_HOST"] = cfg.GitHub.Host
	}
	out, err := osrun.Run(ctx, "", env,
		"gh", "pr", "list", "--repo", cfg.GitHubRepo(), "--head", branch, "--state", "open", "--json", "url", "--jq", ".[0].url")
	if err != nil {
		return ""
	}
	url := strings.TrimSpace(out)
	if !strings.HasPrefix(url, "https://") {
		return ""
	}
	return url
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
