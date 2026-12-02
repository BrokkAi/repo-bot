package repobot

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/BrokkAi/repo-bot/internal/botapi"
	"github.com/BrokkAi/repo-bot/internal/releasebot"
)

// releaseConfig builds the release engine's configuration for this workspace.
// It reports false when the duty is not enabled.
//
// The engine keeps its state in its own directory under this bot's state
// directory. It writes state.json and takes a daemon lock of its own, so
// sharing the bot's directory would let the two state files overwrite each
// other.
func releaseConfig(cfg Config) (releasebot.Config, bool) {
	if cfg.Release == nil || !cfg.Release.Enabled {
		return releasebot.Config{}, false
	}
	rc := releasebot.DefaultConfig()
	rc.Remote = cfg.Remote
	rc.Branch = cfg.Branch
	// The engine keeps a working copy of its own. Sharing this bot's checkout
	// would put its work branch and the repair worktrees in one repository, and
	// the two would fight over the same HEAD.
	rc.Directory = cfg.Directory + "-release"
	rc.StateDirectory = filepath.Join(cfg.StateDirectory, "release")
	rc.Agent = cfg.Agent
	rc.Verify = cfg.Verify
	rc.InstructionFiles = cfg.InstructionFiles
	rc.GitHub.Repo = cfg.GitHub.Repo
	if cfg.GitHub.Host != "" {
		rc.GitHub.Host = cfg.GitHub.Host
	}
	enabled := cfg.Release
	if enabled.InitialRef != "" {
		rc.InitialRef = enabled.InitialRef
	}
	if enabled.Attempts > 0 {
		rc.Attempts = enabled.Attempts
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
	return rc, true
}

// shipRelease runs one release check. It never publishes without unreleased
// commits, and it reports what this run did rather than what the engine ever
// did: a release that was already verified on an earlier run is not reported
// again as if it were new.
//
// The engine performs its agent work with the configured launch, so a caller
// that injected a fake agent for the repair duty does not silence this one.
func shipRelease(ctx context.Context, cfg Config, log *slog.Logger) (*botapi.ReleaseReport, error) {
	rc, ok := releaseConfig(cfg)
	if !ok {
		return nil, nil
	}
	// The engine's state is the record of a pending or published release. The
	// read before the run is what tells a publication of this run from an older
	// one; a missing or unreadable record is not an error here, because the run
	// is about to establish it.
	before, _ := releasebot.ReadState(rc)
	report := observe(ctx)
	report(Progress{Phase: "releasing", Task: "Checking for an unreleased change"})
	runErr := releasebot.RunWithAgent(ctx, rc, log, true, false, nil)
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
	return out, runErr
}
