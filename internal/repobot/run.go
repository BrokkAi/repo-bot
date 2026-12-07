package repobot

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/repo-bot/internal/botapi"
)

// Request is what a caller asks for: the branch-health duty, the repository
// inventory Town uses, and any release ancestry it still needs.
type Request struct {
	// SkipInventory runs the branch duties alone. The repository's issues,
	// pulls, releases and release ancestry are not read. A standalone watch
	// never needs them: the inventory belongs to Town, and the release duty
	// discovers its own range.
	SkipInventory bool
	// SkipRelease runs branch health alone. A watch runs the release duty in
	// its own loop, so a release that waits hours for CI never delays a repair
	// and its failures are never recorded as branch health.
	SkipRelease     bool
	InventorySince  *time.Time
	InventoryBranch string
	// SinceHead is the branch head Town last observed. The inventory names the
	// commits the branch gained beyond it.
	SinceHead string
	// Commits are revisions Town still needs release ancestry for.
	Commits []string
}

// concurrentDuties runs the release and health duties at the same time. They
// own separate checkouts, state directories and locks, so the only shared
// resource is the serialized progress reporter. Running them together means a
// long repair never delays a release and a long release never hides a repair.
func concurrentDuties(ctx context.Context, cfg Config, log *slog.Logger, gh githubClient, agent Agent, head string) (*botapi.ReleaseReport, *BranchHealth, error) {
	// A release this build cannot even prepare (an unmigrated workspace, a
	// failed target lookup) is a release problem. Branch health still runs.
	pending := false
	target := ""
	releaseErr := migrateReleaseWorkspace(ctx, cfg, log)
	if releaseErr == nil {
		pending = pendingRelease(cfg)
		if !pending {
			target, releaseErr = releaseTarget(ctx, cfg, gh, head)
		}
	}
	var (
		wg      sync.WaitGroup
		release *botapi.ReleaseReport
	)
	if releaseErr == nil && (pending || target != "") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, releaseErr = shipRelease(ctx, cfg, log, target)
		}()
	}
	health, healthErr := assess(ctx, cfg, gh, agent, head, log)
	wg.Wait()
	if healthErr != nil {
		return release, nil, healthErr
	}
	if releaseErr != nil {
		return release, health, releaseErr
	}
	return release, health, nil
}

// Run observes the repository and, when the branch it covers is failing its
// checks, repairs it. A full run reports the inventory even when the repair
// does not land: Town's view of the repository must not depend on an agent. A
// SkipInventory run reads only the covered branch and never pays for the
// inventory Town alone uses.
func Run(ctx context.Context, cfg Config, request Request, agent Agent, log *slog.Logger) (Result, error) {
	if err := cfg.validate(true); err != nil {
		return Result{}, err
	}
	cfg, err := cfg.resolved()
	if err != nil {
		return Result{}, err
	}
	// Resolution can expose an overlap that the literal paths did not.
	if err := cfg.validate(true); err != nil {
		return Result{}, err
	}
	if log == nil {
		log = slog.Default()
	}
	// Both duties report progress from their own goroutine; serialize the
	// reporter they share.
	sink := observe(ctx)
	var reportMu sync.Mutex
	report := func(p Progress) {
		reportMu.Lock()
		defer reportMu.Unlock()
		sink(p)
	}
	ctx = WithProgress(ctx, report)
	gh := githubClient{config: cfg}
	if request.SkipInventory {
		inventory, err := gh.head(ctx)
		if err != nil {
			return Result{}, fmt.Errorf("read repository branch: %w", err)
		}
		cfg.Branch = inventory.Branch
		gh.config = cfg
		if err := prepareJob(ctx, &cfg, inventory.Head, log); err != nil {
			return Result{Inventory: &inventory, SkipInventory: true}, err
		}
		gh.config = cfg
		result := Result{Inventory: &inventory, SkipInventory: true}
		if request.SkipRelease {
			result.Health, err = assess(ctx, cfg, gh, agent, inventory.Head, log)
			return result, err
		}
		result.Release, result.Health, err = concurrentDuties(ctx, cfg, log, gh, agent, inventory.Head)
		return result, err
	}
	report(Progress{Phase: "inventorying", Task: "Reading " + cfg.GitHubRepo()})
	inventory, err := gh.snapshotSince(ctx, request.InventorySince, request.InventoryBranch)
	if err != nil {
		return Result{}, fmt.Errorf("read repository inventory: %w", err)
	}
	// Resolve once per run before any state access or repair. Town leaves the
	// branch empty when following the repository default, including on startup.
	cfg.Branch = inventory.Branch
	gh.config = cfg
	if err := prepareJob(ctx, &cfg, inventory.Head, log); err != nil {
		return Result{Inventory: &inventory}, err
	}
	gh.config = cfg
	if SHA(request.SinceHead) && request.SinceHead != inventory.Head {
		report(Progress{Phase: "inventorying", Task: "Naming changes since " + short(request.SinceHead)})
		if inventory.Commits, err = gh.changes(ctx, request.SinceHead, inventory.Head); err != nil {
			return Result{}, fmt.Errorf("compare branch changes: %w", err)
		}
	}
	if candidates := ancestryCandidates(inventory, request.Commits); len(candidates) > 0 {
		report(Progress{Phase: "inventorying", Task: "Settling release ancestry"})
		if inventory.Released, err = released(ctx, cfg, gh, inventory, candidates); err != nil {
			return Result{}, err
		}
	}
	result := Result{Inventory: &inventory}
	if request.SkipRelease {
		result.Health, err = assess(ctx, cfg, gh, agent, inventory.Head, log)
		return result, err
	}
	result.Release, result.Health, err = concurrentDuties(ctx, cfg, log, gh, agent, inventory.Head)
	return result, err
}

// ancestryCandidates is every revision whose release state this run can settle:
// the ones Town asked about, the commits the branch just gained, and the merge
// commits of pull requests merged into it. Proving one it did not ask for costs
// nothing Town has to interpret.
func ancestryCandidates(inventory Inventory, asked []string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(revision string) {
		if SHA(revision) && !seen[revision] {
			seen[revision] = true
			out = append(out, revision)
		}
	}
	for _, revision := range asked {
		add(revision)
	}
	for _, c := range inventory.Commits {
		add(c.SHA)
	}
	for _, p := range inventory.Pulls {
		if p.MergedAt != nil && p.Base.Ref == inventory.Branch {
			add(p.MergeCommit)
		}
	}
	return out
}

// released proves which of the asked-for revisions a published release already
// contains. One comparison names everything the branch carries beyond the
// latest release, which settles most of them without a request of their own;
// absence from that list proves nothing on its own, so anything not named there
// is still proven individually.
func released(ctx context.Context, cfg Config, gh githubClient, inventory Inventory, candidates []string) (map[string]bool, error) {
	latest := latestRelease(inventory.Releases)
	if latest == nil {
		return nil, nil
	}
	saved, err := ReadState(cfg)
	if err != nil {
		return nil, err
	}
	pending := map[string]bool{}
	if saved == nil || saved.VainCompare != latest.Tag {
		unreleased, usable, err := gh.unreleased(ctx, latest.Tag, inventory.Head)
		switch {
		case err != nil:
			// The comparison is an optimization with its own way of saying it
			// proved nothing, so a failure falls back to the individual proofs
			// rather than taking the whole inventory down with it.
		case usable:
			for _, c := range unreleased {
				if SHA(c.SHA) {
					pending[c.SHA] = true
				}
			}
		default:
			// A repository that cuts releases from another branch answers
			// "diverged" forever; paying for that on every poll adds traffic to
			// the one case the comparison cannot help with.
			if err := updateState(cfg, func(s *State) { s.VainCompare = latest.Tag }); err != nil {
				return nil, err
			}
		}
	}
	out := map[string]bool{}
	for _, revision := range candidates {
		if _, done := out[revision]; done || !SHA(revision) {
			continue
		}
		if pending[revision] {
			out[revision] = false
			continue
		}
		included, err := gh.contains(ctx, revision, latest.Tag)
		if err != nil {
			return nil, fmt.Errorf("prove release ancestry of %s: %w", short(revision), err)
		}
		out[revision] = included
	}
	return out, nil
}
