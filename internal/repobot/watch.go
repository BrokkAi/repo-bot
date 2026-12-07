package repobot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/acp-go/runner"
	"github.com/BrokkAi/repo-bot/internal/workspace"
)

// releaseCheck is one release duty pass. A watch runs it outside the branch
// health loop, so a release that waits hours for CI never delays a repair and a
// release failure is never recorded as branch health.
type releaseCheck func(context.Context, Config, *slog.Logger) error

// Watch runs the bot on its own: it checks the covered branch every poll
// interval, repairing a failing branch as Town's runs would, and runs the
// release duty when it is enabled. The two duties have separate loops and
// separate workspaces; only the live display is shared. It logs and saves what
// each run found.
func Watch(ctx context.Context, cfg Config, log *slog.Logger, once bool) error {
	return watch(ctx, cfg, log, once, nil, nil)
}

// watch is Watch with the release duty and the branch-health agent injectable
// for tests. A nil release check means the production release engine; a nil
// agent means the configured ACP process.
func watch(ctx context.Context, cfg Config, log *slog.Logger, once bool, release releaseCheck, agent Agent) error {
	if log == nil {
		log = slog.Default()
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	cfg, err := cfg.resolved()
	if err != nil {
		return err
	}
	// Resolution can expose an overlap that the literal paths did not (two
	// spellings of the same directory, or a symlink), so validate again.
	if err := cfg.Validate(); err != nil {
		return err
	}
	unlock, err := lockWatch(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	// Ephemeral workspaces belong to attempts that are no longer running. A
	// crash must not leave one behind to wedge or fill the next run.
	if err := workspaceManager(cfg).Prune(ctx, workspace.Health, workspace.ReleaseRepair); err != nil && log != nil {
		log.Warn("Could not prune old job workspaces", "error", err)
	}
	// Checkouts are not durable. Discard the release engine's working copy and
	// the per-duty directories older builds derived from the managed checkout;
	// the job state and pushed branches are reconnected to fresh workspaces.
	resetEphemeralCheckouts(ctx, cfg, log)
	saved, err := ReadState(cfg)
	if err != nil {
		return err
	}
	if release == nil {
		release = releaseOnce
	}
	// Run reports its phase alone; the display also needs the history.
	outer := observe(ctx)
	var mu sync.Mutex
	var observations []Observation
	var wake time.Time
	if saved != nil {
		observations = saved.History
	}
	report := func(p Progress) {
		mu.Lock()
		p = history(observations, p)
		p.WakeAt = wake
		mu.Unlock()
		setLiveStatus(p)
		outer(p)
	}
	ctx = WithProgress(ctx, report)
	defer clearLiveStatus()
	report(Progress{Phase: "starting", Task: "Loading saved observations"})
	record := func(o Observation) error {
		return updateState(cfg, func(s *State) {
			s.History = append(s.History, o)
			if len(s.History) > maxHistory {
				s.History = s.History[len(s.History)-maxHistory:]
			}
			mu.Lock()
			observations = append([]Observation(nil), s.History...)
			mu.Unlock()
		})
	}
	// A one-shot run does both duties once and waits for both, as a caller of
	// the programmatic API expects. Only the health duty shapes the saved
	// observation: a release failure belongs to the release state.
	if once {
		var (
			wg         sync.WaitGroup
			releaseErr error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			releaseErr = release(ctx, cfg, log)
		}()
		result, runErr := Run(ctx, cfg, healthRequest(), agent, log)
		wg.Wait()
		o := observation(result, runErr)
		logObservation(log, cfg, o)
		if ctx.Err() == nil {
			if saveErr := record(o); saveErr != nil && runErr == nil {
				runErr = saveErr
			}
		}
		if runErr != nil {
			return runErr
		}
		return releaseErr
	}
	// A long release must not hold up branch health. The release loop owns its
	// checkout, state directory and branch, so it can run alongside a repair.
	releaseCtx, stopRelease := context.WithCancel(ctx)
	var releaseWG sync.WaitGroup
	releaseWG.Add(1)
	go func() {
		defer releaseWG.Done()
		releaseWatch(releaseCtx, cfg, log, release)
	}()
	defer func() {
		stopRelease()
		releaseWG.Wait()
	}()
	// A standalone watch never needs Town's repository inventory. Branch
	// health is the whole job, and the release loop discovers its own range;
	// the inventory would cost a request per page and one ancestry proof per
	// merged pull request for data nothing here reads.
	for {
		result, runErr := Run(ctx, cfg, healthRequest(), agent, log)
		o := observation(result, runErr)
		logObservation(log, cfg, o)
		if ctx.Err() == nil {
			if saveErr := record(o); saveErr != nil && runErr == nil {
				runErr = saveErr
			}
		}
		mu.Lock()
		wake = time.Now().Add(time.Duration(cfg.Poll))
		mu.Unlock()
		if runErr == nil {
			report(Progress{Phase: "complete", Task: "Observed " + short(o.Head)})
		}
		var startup *runner.SetupError
		if errors.As(runErr, &startup) {
			return runErr
		}
		// A canceled observation kills whatever command was in flight; the
		// signal is the cancellation, not a failure worth reporting.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if runErr != nil {
			log.Error("Repository observation paused", "error", runErr)
			report(Progress{Phase: "paused", Task: runErr.Error()})
		} else {
			report(Progress{Phase: "waiting", Task: "Next observation"})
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

// releaseWatch runs the release duty on its own cadence. A failure is logged and
// shown as the live task, but it never turns into a branch-health error and it
// never stops branch repairs.
func releaseWatch(ctx context.Context, cfg Config, log *slog.Logger, release releaseCheck) {
	for {
		if err := release(ctx, cfg, log); err != nil && ctx.Err() == nil {
			if log != nil {
				log.Error("Release duty paused", "error", err)
			}
			observe(ctx)(Progress{Phase: "release paused", Task: truncate(err.Error(), 2000)})
		}
		timer := time.NewTimer(time.Duration(cfg.Poll))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// releaseOnce resolves the branch, reads the repository job, and runs one
// release check. It is the release half of a watch: the health half runs
// beside it, so this function never changes the branch-health state.
func releaseOnce(ctx context.Context, cfg Config, log *slog.Logger) error {
	// The release settings may live in the repository job file, so a deployment
	// config without a release block is not proof that the duty is off. Only a
	// workspace with neither a job nor a release block can skip preparation.
	if _, ok := releaseConfig(cfg); !ok && cfg.Job == "" && cfg.jobPath == "" {
		return nil
	}
	cfg, err := cfg.resolved()
	if err != nil {
		return err
	}
	gh := githubClient{config: cfg}
	inventory, err := gh.head(ctx)
	if err != nil {
		return fmt.Errorf("read repository branch: %w", err)
	}
	cfg.Branch = inventory.Branch
	gh.config = cfg
	if err := prepareJob(ctx, &cfg, inventory.Head, log); err != nil {
		return err
	}
	gh.config = cfg
	// The repository job may enable or disable the duty, so ask again after it
	// is applied rather than trusting the deployment configuration alone.
	if _, ok := releaseConfig(cfg); !ok {
		return nil
	}
	if pendingRelease(cfg) {
		_, err := shipRelease(ctx, cfg, log, "")
		return err
	}
	target, err := releaseTarget(ctx, cfg, gh, inventory.Head)
	if err != nil {
		return err
	}
	if target == "" {
		if log != nil {
			log.Info("release due but the branch checks do not allow a new target")
		}
		return nil
	}
	_, err = shipRelease(ctx, cfg, log, target)
	return err
}

// healthRequest names the scope a standalone watch asks for: the branch health
// duty alone. The release duty runs in its own loop.
func healthRequest() Request {
	return Request{SkipInventory: true, SkipRelease: true}
}

// watchRequest names the scope a one-shot watch asks for: the branch duties,
// without Town's repository inventory. The release half is supplied by the
// watch itself.
func watchRequest() Request {
	return Request{SkipInventory: true}
}

// observation summarizes one run for the saved history.
func observation(result Result, err error) Observation {
	o := Observation{At: time.Now().UTC()}
	if inventory := result.Inventory; inventory != nil {
		o.Head = inventory.Head
		if !result.SkipInventory {
			o.InventoryRead = true
			o.Releases = len(inventory.Releases)
			o.NewCommits = len(inventory.Commits)
			for _, i := range inventory.Issues {
				if i.State == "open" && len(i.Pull) == 0 {
					o.OpenIssues++
				}
			}
			for _, p := range inventory.Pulls {
				if p.State == "open" {
					o.OpenPulls++
				}
			}
		}
	}
	if o.Head == "" {
		if health := result.Health; health != nil {
			o.Head = health.Head
		}
	}
	if health := result.Health; health != nil {
		o.Health, o.Failing, o.Pushed, o.Attempts, o.Detail = health.State, health.Failing, health.Pushed, health.Attempts, health.Detail
	}
	if err != nil {
		o.Error = truncate(err.Error(), 2000)
	}
	return o
}

func logObservation(log *slog.Logger, cfg Config, o Observation) {
	if o.Head != "" {
		attrs := []any{"repository", cfg.GitHubRepo(), "branch", cfg.Branch, "head", short(o.Head)}
		if o.InventoryRead {
			attrs = append(attrs, "open_issues", o.OpenIssues, "open_pulls", o.OpenPulls, "releases", o.Releases, "new_commits", o.NewCommits)
		}
		log.Info("Observed repository", attrs...)
	}
	if o.Health != "" {
		attrs := []any{"state", o.Health}
		if len(o.Failing) > 0 {
			attrs = append(attrs, "failing", o.Failing)
		}
		if o.Pushed != "" {
			attrs = append(attrs, "pushed", short(o.Pushed))
		}
		if o.Detail != "" {
			attrs = append(attrs, "detail", o.Detail)
		}
		log.Info("Branch health", attrs...)
	}
}
