package repobot

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/botapi"
	"github.com/BrokkAi/repo-bot/internal/releasebot"
	"github.com/BrokkAi/repo-bot/internal/workspace"
)

// defaultEscalations is how many repair-and-retry rounds a failed release gets
// after the engine spends its own attempt budget. The repair is the last
// resort, so it is worth several rounds rather than one.
const defaultEscalations = 5

// releaseConfig builds the release engine's configuration for this workspace.
// It reports false when the duty is not enabled.
//
// The engine keeps its state in its own directory under this bot's state
// directory. It writes state.json and takes a daemon lock of its own, so
// sharing the bot's directory would let the two state files overwrite each
// other.
func releaseConfig(cfg Config) (releasebot.Config, bool) {
	if !cfg.releaseEnabled() {
		return releasebot.Config{}, false
	}
	rc := releasebot.DefaultConfig()
	rc.Remote = cfg.Remote
	rc.Branch = cfg.Branch
	// The engine keeps a working copy of its own. Sharing this bot's checkout
	// would put its work branch and the repair worktrees in one repository, and
	// the two would fight over the same HEAD. Like every other job, it lives
	// under the workspace root rather than beside the managed checkout.
	rc.Directory = filepath.Join(workspaceRoot(cfg), "release")
	rc.StateDirectory = filepath.Join(cfg.StateDirectory, "release")
	rc.Agent = cfg.Agent
	rc.InstructionFiles = cfg.InstructionFiles
	rc.GitHub.Repo = cfg.GitHub.Repo
	if cfg.GitHub.Host != "" {
		rc.GitHub.Host = cfg.GitHub.Host
	}
	enabled := cfg.Release
	if len(enabled.Verify) > 0 {
		rc.Verify = enabled.Verify
	}
	if enabled.InitialRef != "" {
		rc.InitialRef = enabled.InitialRef
	}
	if enabled.Attempts > 0 {
		rc.Attempts = enabled.Attempts
	}
	if enabled.Timeout > 0 {
		rc.Timeout = releasebot.Duration(enabled.Timeout)
	}
	if enabled.JobMaxAge > 0 {
		rc.JobMaxAge = releasebot.Duration(enabled.JobMaxAge)
	}
	// A cadence field is only overridden when the operator set it, so the
	// engine's defaults keep working for a configuration that names none.
	if enabled.Daily > 0 {
		rc.Daily = releasebot.Duration(enabled.Daily)
	}
	if enabled.MinimumGap > 0 {
		rc.MinimumGap = releasebot.Duration(enabled.MinimumGap)
	}
	if enabled.Quiet > 0 {
		rc.Quiet = releasebot.Duration(enabled.Quiet)
	}
	if enabled.BurstWindow > 0 {
		rc.BurstWindow = releasebot.Duration(enabled.BurstWindow)
	}
	if enabled.Burst > 0 {
		rc.Burst = enabled.Burst
	}
	if enabled.Triage != nil {
		rc.Triage = *enabled.Triage
	}
	if len(enabled.Preflight) > 0 {
		rc.Preflight = enabled.Preflight
	}
	if len(enabled.Workflows) > 0 {
		rc.GitHub.Workflows = enabled.Workflows
	}
	if len(enabled.Assets) > 0 {
		rc.GitHub.Assets = enabled.Assets
	}
	if enabled.Workflow != nil {
		wf := *enabled.Workflow
		rc.Workflow = &wf
	}
	return rc, true
}

// escalations is how many repair-and-retry rounds this workspace allows.
func escalations(cfg Config) int {
	if cfg.Release == nil || cfg.Release.Escalation <= 0 {
		return defaultEscalations
	}
	return cfg.Release.Escalation
}

// releaseDuty is the work shipRelease does, separated so a test can drive the
// escalation without a model or a remote. A nil field means the production
// implementation.
type releaseDuty struct {
	// target is the proved commit a new job freezes. An existing job keeps
	// its own target, so this is only consulted when one starts.
	target string
	// check performs one release check against the engine.
	check func(context.Context, releasebot.Config, *slog.Logger) error
	// repair publishes a fix for the reported failure, or an empty commit when
	// it changed nothing.
	repair func(context.Context, Config, *slog.Logger) (string, error)
	// reset clears the engine's spent attempt budget. A repair published a new
	// commit, so the next check must prepare again instead of resuming the
	// stale plan it was going to publish before the repair.
	reset func(releasebot.Config) error
}

func (d releaseDuty) withDefaults() releaseDuty {
	if d.check == nil {
		target := d.target
		d.check = func(ctx context.Context, rc releasebot.Config, log *slog.Logger) error {
			rc.Target = target
			return releasebot.RunWithAgent(ctx, rc, log, true, false, nil)
		}
	}
	if d.repair == nil {
		d.repair = repairFailedRelease
	}
	if d.reset == nil {
		d.reset = releasebot.RetryForRepair
	}
	return d
}

// shipRelease runs the release duty with the production implementation.
func shipRelease(ctx context.Context, cfg Config, log *slog.Logger, target string) (*botapi.ReleaseReport, error) {
	return shipReleased(ctx, cfg, log, releaseDuty{target: target})
}

// releaseHistoryPages bounds how much of the branch history a target search
// reads. Each page is 100 commits; a search stops at the last release anyway.
const releaseHistoryPages = 30

// releaseTarget is the newest unreleased commit whose checks are green. That
// is what a release freezes, so a fast-moving or briefly failing branch does
// not wait for the tip: it releases the last commit it actually proved.
func releaseTarget(ctx context.Context, cfg Config, gh githubClient, head string) (string, error) {
	released := ""
	if rc, ok := releaseConfig(cfg); ok {
		if state, err := releasebot.ReadState(rc); err == nil && state != nil {
			released = state.Released
		}
	}
	if released != "" && head == released {
		return "", nil
	}
	// A head that is green, or whose repository reports no checks at all, is
	// its own proof; anything else needs the history search below.
	headChecks, err := gh.checks(ctx, head)
	if err != nil {
		return "", err
	}
	if headChecks.State == healthGreen || headChecks.State == healthUnreported {
		return head, nil
	}
	releasedAt := commitTime(ctx, cfg, released)
	cursor := ""
	for page := 0; page < releaseHistoryPages; page++ {
		nodes, next, more, err := gh.branchHistory(ctx, cfg.Branch, cursor)
		if err != nil {
			return "", err
		}
		if commit, done := firstGreen(nodes, released, releasedAt); done {
			return commit, nil
		}
		if !more {
			break
		}
		cursor = next
	}
	return "", nil
}

// firstGreen reports the first commit whose rollup is SUCCESS and whether the
// scan is done: found, or already at or past the last released commit.
func firstGreen(nodes []historyNode, released string, releasedAt time.Time) (string, bool) {
	for _, node := range nodes {
		if released != "" && node.OID == released {
			return "", true
		}
		if !releasedAt.IsZero() {
			if at, err := time.Parse(time.RFC3339, node.CommittedAt); err == nil && at.Before(releasedAt) {
				return "", true
			}
		}
		if node.Rollup != nil && node.Rollup.State == "SUCCESS" {
			return node.OID, true
		}
	}
	return "", false
}

// commitTime is the commit's committer time, which stops the search at the
// revision the last release covered.
func commitTime(ctx context.Context, cfg Config, rev string) time.Time {
	if rev == "" {
		return time.Time{}
	}
	out, err := (checkout{config: cfg}).git(ctx, "show", "-s", "--format=%ct", rev)
	if err != nil {
		return time.Time{}
	}
	seconds, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

// pendingRelease reports whether a release job already exists. Such a job keeps
// its own bounded lifecycle: the engine's attempt budget and its stale-job
// check end it, not this observation.
func pendingRelease(cfg Config) bool {
	rc, ok := releaseConfig(cfg)
	if !ok {
		return false
	}
	state, err := releasebot.ReadState(rc)
	return err == nil && state != nil && state.Job != nil
}

// shipReleased runs the release duty: one release check, then a bounded number
// of repair-and-retry rounds when the engine spends its attempt budget.
//
// A release that fails for a reason only a change to the repository can fix
// would otherwise wait for a person. The escalation is that person's job done
// by the bot: repair the branch under the usual guarantees, reset the engine's
// budget, and try again. It stops as soon as a round publishes nothing, so an
// unfixable release ends with the failures it collected rather than an endless
// series of agent runs.
func shipReleased(ctx context.Context, cfg Config, log *slog.Logger, duty releaseDuty) (*botapi.ReleaseReport, error) {
	rc, ok := releaseConfig(cfg)
	if !ok {
		return nil, nil
	}
	duty = duty.withDefaults()
	// The engine's state is the record of a pending or published release. The
	// read before the run is what tells a publication of this run from an older
	// one; a missing or unreadable record is not an error here, because the run
	// is about to establish it.
	before, _ := releasebot.ReadState(rc)
	report := observe(ctx)
	// The release engine reports its own phases and tasks. Forwarding them
	// keeps the live display honest during a long preparation or preflight
	// instead of repeating the duty's opening label for the whole run.
	checkCtx := releasebot.WithProgress(ctx, releaseProgress(report))
	rounds := escalations(cfg)

	var (
		runErr   error
		escalate int
		repairs  []string
	)
	for round := 0; ; round++ {
		if round == 0 {
			report(Progress{Phase: "releasing", Task: "Checking for an unreleased change"})
		}
		runErr = duty.check(checkCtx, rc, log)
		if runErr == nil {
			break
		}
		if !releasebot.RetryBudgetExhausted(runErr) {
			// A setup or selection failure is not a repository problem, and a
			// repair cannot fix it.
			break
		}
		if escalate >= rounds || ctx.Err() != nil {
			break
		}
		escalate++
		report(Progress{Phase: "repairing", Task: "Repairing the cause of a failed release"})
		published, repairErr := duty.repair(ctx, cfg, log)
		if published == "" {
			if repairErr != nil && log != nil {
				log.Error("release repair", "error", repairErr, "round", escalate)
			}
			// Nothing was published, so another round would measure the same
			// repository and fail the same way.
			break
		}
		repairs = append(repairs, short(published))
		if log != nil {
			log.Info("repaired the cause of a failed release", "commit", published, "round", escalate)
		}
		if err := duty.reset(rc); err != nil {
			runErr = err
			break
		}
	}

	after, stateErr := releasebot.ReadState(rc)
	if stateErr != nil && runErr == nil {
		runErr = stateErr
	}
	out := &botapi.ReleaseReport{Status: "waiting"}
	switch {
	case after != nil && after.Job != nil:
		out.Status = "pending"
		out.Detail = after.Job.Failure
	case after != nil && after.LastResult != nil &&
		(before == nil || !after.ReleasedAt.Equal(before.ReleasedAt)):
		out.Status = after.LastResult.Status
		out.Tag = after.LastResult.Tag
		out.Commit = after.LastResult.Commit
		out.URL = after.LastResult.URL
		out.Detail = after.LastResult.Detail
	}
	if runErr != nil {
		out.Status = "blocked"
		out.Detail = truncate(runErr.Error(), 2000)
	}
	if len(repairs) > 0 {
		out.Repairs = repairs
	}
	return out, runErr
}

// releaseProgress adapts release engine progress to the bot's live status.
// Saving state emits an empty phase; that must not blank a useful label.
func releaseProgress(report func(Progress)) func(releasebot.Progress) {
	return func(p releasebot.Progress) {
		if p.Phase == "" && p.Task == "" {
			return
		}
		report(Progress{Phase: p.Phase, Task: p.Task, Commit: p.Commit})
	}
}

// repairFailedRelease repairs the failed release on its own release branch
// (when a pending job has a work branch) so it never races or direct-pushes to
// a protected/fast-moving default branch. If the release branch does not exist
// on the remote yet, it repairs on top of the job's frozen target and pushes to
// the release branch. Only when no release work branch exists does it fall back
// to repairing the configured branch.
func repairFailedRelease(ctx context.Context, cfg Config, log *slog.Logger) (string, error) {
	rc, ok := releaseConfig(cfg)
	if !ok {
		return "", nil
	}
	state, err := releasebot.ReadState(rc)
	if err != nil {
		return "", err
	}
	failure := "The release step did not report a reason."
	workBranch := ""
	jobTarget := ""
	if state != nil && state.Job != nil {
		if state.Job.Failure != "" {
			failure = state.Job.Failure
		}
		workBranch = state.Job.WorkBranch
		jobTarget = state.Job.Target
	}
	clone := checkout{config: cfg}
	if err := clone.open(ctx); err != nil {
		return "", err
	}
	repairBranch := cfg.Branch
	base := ""
	if workBranch != "" {
		repairBranch = workBranch
		// Fetch the release branch from origin if it has been pushed.
		if _, fetchErr := clone.git(ctx, "fetch", "--no-tags", "origin", "+refs/heads/"+workBranch+":refs/remotes/origin/"+workBranch); fetchErr == nil {
			if tip, revErr := clone.git(ctx, "rev-parse", "refs/remotes/origin/"+workBranch); revErr == nil && SHA(tip) {
				base = tip
			}
		}
		if base == "" && SHA(jobTarget) {
			base = jobTarget
		}
	}
	if base == "" {
		head, err := clone.branchHead(ctx)
		if err != nil {
			return "", err
		}
		base = head
	}
	if !SHA(base) {
		return "", errors.New("the release base is not a revision that can be repaired")
	}
	prompt := releaseRepairPrompt(cfg, repairBranch, base, failure)
	message := "Repair the cause of a failed release\n\nThe release of " + repairBranch + " could not complete at " + short(base) + ".\n"
	repairCfg := cfg
	if workBranch != "" {
		// Push directly to the bot-owned release work branch (never the
		// default branch). The release engine picks up the new tip on retry.
		repairCfg.RepairMode = ""
	}
	return repairOnto(ctx, repairCfg, repairBranch, base, prompt, message, false, "release", workspace.ReleaseRepair, nil, log, nil)
}
