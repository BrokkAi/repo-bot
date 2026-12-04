package repobot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/osrun"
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
// workspace still has attempts left for that exact revision. Reading the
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
	pushed, failure := repair(ctx, cfg, checks, head, signature, agent, log)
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
func repair(ctx context.Context, cfg Config, checks Checks, head, signature string, agent Agent, log *slog.Logger) (string, error) {
	return repairAt(ctx, cfg, head, repairPrompt(cfg, cfg.Branch, head, checks.Failing, ""),
		fmt.Sprintf("Repair failing checks on %s\n\nFailing at %s: %s.\n", cfg.Branch, short(head), strings.Join(names(checks.Failing), ", ")),
		true, signature, log, agent)
}

// repairAt is the one repair path: a private worktree at revision, one agent
// attempt, the operator's verification, then a fast-forward publish. prompt and
// message describe the work, so a failing branch and a failing release share
// the same guarantees.
var (
	errSuperseded     = errors.New("the branch head moved before the repair started")
	errSupersededLate = errors.New("the branch head moved while the repair was being verified")
)

func repairAt(ctx context.Context, cfg Config, revision, prompt, message string, checkLatest bool, repairKey string, log *slog.Logger, agent Agent) (string, error) {
	report := observe(ctx)
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.Timeout))
		defer cancel()
	}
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
	work, err := clone.repairWorktree(ctx, revision)
	if err != nil {
		return "", err
	}
	if agent == nil {
		agent = agentProcess{config: work.config, log: log}
	}
	report(Progress{Phase: "repairing", Task: "Repairing " + short(revision)})
	if _, err := agent.Execute(ctx, prompt+"\n\n"+instructions(cfg, work.config.Directory)); err != nil {
		return "", fmt.Errorf("repair agent: %w", err)
	}
	if len(cfg.Verify) > 0 {
		report(Progress{Phase: "verifying", Task: strings.Join(cfg.Verify, " ")})
		if out, err := osrun.Run(ctx, work.config.Directory, nil, cfg.Verify...); err != nil {
			return "", fmt.Errorf("repair failed verification: %w: %s", err, truncate(out, 2000))
		}
	}
	committed, err := work.commit(ctx, revision, message)
	if err != nil || committed == "" {
		return "", err
	}
	if cfg.DryRun {
		return "", errors.New("dry run: the repair was committed locally and not published")
	}
	if checkLatest && cfg.RepairMode != "pr" {
		if _, err := work.git(ctx, "fetch", "--prune", "origin", "+refs/heads/"+cfg.Branch+":refs/remotes/origin/"+cfg.Branch); err != nil {
			return "", err
		}
		latest, err := work.branchHead(ctx)
		if err != nil {
			return "", err
		}
		if latest != revision {
			return "", fmt.Errorf("%w: %s is now at %s", errSupersededLate, cfg.Branch, short(latest))
		}
	}
	if cfg.RepairMode == "pr" {
		report(Progress{Phase: "publishing", Task: "Opening a repair pull request"})
		url, err := work.publishPR(ctx, committed, repairKey, message)
		if err != nil {
			return "", fmt.Errorf("publish repair pull request: %w", err)
		}
		return url, nil
	}
	report(Progress{Phase: "publishing", Task: "Pushing " + short(committed) + " to " + cfg.Branch})
	if err := work.publish(ctx, committed); err != nil {
		return "", fmt.Errorf("publish repair: %w", err)
	}
	return committed, nil
}

// branchHead is the branch tip as the last fetch saw it.
func (g checkout) branchHead(ctx context.Context) (string, error) {
	head, err := g.git(ctx, "rev-parse", "refs/remotes/origin/"+g.config.Branch)
	if err != nil {
		return "", fmt.Errorf("resolve the branch head: %w", err)
	}
	return head, nil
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
