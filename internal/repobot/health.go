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
	checks, err := verdict.checks(ctx, head)
	if err != nil {
		return nil, fmt.Errorf("read branch checks: %w", err)
	}
	health := &BranchHealth{State: checks.State, Head: head}
	for _, c := range checks.Failing {
		health.Failing = append(health.Failing, c.Name)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		return nil, err
	}
	if checks.State != healthRed {
		// The branch is not failing, so nothing is owed on this revision and an
		// older revision's spent budget is no longer anyone's business.
		if saved != nil && saved.Head != "" {
			if err := updateState(cfg, forget); err != nil {
				return nil, err
			}
		}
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
	if err := updateState(cfg, attempt(head, signature, attempts, "", "")); err != nil {
		return nil, err
	}
	pushed, failure := repair(ctx, cfg, checks, head, signature, agent, log, repairGuardFor(verdict, signature, cfg.RepairMode != "pr"))
	if errors.Is(failure, errSuperseded) {
		// The branch moved between the check read and the preflight. No agent
		// ran, so this attempt is refunded; the next observation decides on the
		// newer head.
		if err := updateState(cfg, attempt(head, signature, attempts-1, "", errSuperseded.Error())); err != nil {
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
		if err := updateState(cfg, attempt(head, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if errors.Is(failure, errSupersededDuring) {
		// The branch moved while the agent or verification was working. The
		// agent did run, so the attempt is spent, but nothing built on the old
		// revision may be published.
		health.Detail = "A newer branch head superseded this repair before it could be published."
		if err := updateState(cfg, attempt(head, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if errors.Is(failure, errSupersededLate) {
		health.Detail = "A newer branch head superseded the verified repair; nothing was published."
		if err := updateState(cfg, attempt(head, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	if failure != nil {
		health.Detail = truncate(failure.Error(), 2000)
		if err := updateState(cfg, attempt(head, signature, attempts, "", health.Detail)); err != nil {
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
		if err := updateState(cfg, attempt(head, signature, attempts, "", health.Detail)); err != nil {
			return nil, err
		}
		return health, nil
	}
	health.State = healthRepaired
	health.Pushed = pushed
	if err := updateState(cfg, attempt(head, signature, attempts, pushed, "")); err != nil {
		return nil, err
	}
	return health, nil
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
