package repobot

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/acp-go/runner"
)

// Watch runs the bot on its own: it checks the covered branch every poll
// interval, repairing a failing branch as Town's runs would, and runs the
// release duty when it is enabled. It logs and saves what each run found.
func Watch(ctx context.Context, cfg Config, log *slog.Logger, once bool) error {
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
	saved, err := ReadState(cfg)
	if err != nil {
		return err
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
	// A standalone watch never needs Town's repository inventory. Branch
	// health is the whole job, plus the release duty when it is enabled; the
	// inventory would cost a request per page and one ancestry proof per
	// merged pull request for data nothing here reads.
	for {
		result, err := Run(ctx, cfg, watchRequest(), nil, log)
		o := observation(result, err)
		logObservation(log, cfg, o)
		if ctx.Err() == nil {
			var saveErr error
			if saveErr = updateState(cfg, func(s *State) {
				s.History = append(s.History, o)
				if len(s.History) > maxHistory {
					s.History = s.History[len(s.History)-maxHistory:]
				}
				mu.Lock()
				observations = append([]Observation(nil), s.History...)
				mu.Unlock()
			}); saveErr != nil && err == nil {
				err = saveErr
			}
		}
		mu.Lock()
		wake = time.Now().Add(time.Duration(cfg.Poll))
		mu.Unlock()
		if err == nil {
			report(Progress{Phase: "complete", Task: "Observed " + short(o.Head)})
		}
		var startup *runner.SetupError
		if once || errors.As(err, &startup) || ctx.Err() != nil {
			return err
		}
		if err != nil {
			log.Error("Repository observation paused", "error", err)
			report(Progress{Phase: "paused", Task: err.Error()})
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

// watchRequest names the scope a standalone watch asks for: the branch duties,
// without Town's repository inventory.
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
