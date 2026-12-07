package repobot

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/releasebot"
)

// releaseWorkspace is a workspace with the release duty on and no remote work
// to do: the tests drive the duty through its seams, not through Git.
func releaseWorkspace(t *testing.T) Config {
	t.Helper()
	cfg := testWorkspace(t)
	cfg.GitHub.Repo = ""
	cfg.Release = &ReleaseConfig{Enabled: true}
	return cfg
}

func budgetExhausted(detail string) error {
	return errors.Join(releasebot.ErrRetryBudgetExhausted, errors.New(detail))
}

func TestEscalationDefaultsAreGenerous(t *testing.T) {
	// A release that fails should get a lot of tries, in both budgets: the
	// engine's own attempts, the repairs per failing revision, and the
	// repair-and-retry rounds on top.
	if got := releasebot.DefaultConfig().Attempts; got < 10 {
		t.Fatalf("default release attempts = %d, want at least 10", got)
	}
	if got := DefaultConfig().MaxRepairs; got < 10 {
		t.Fatalf("default max_repairs = %d, want at least 10", got)
	}
	if got := escalations(releaseWorkspace(t)); got < 5 {
		t.Fatalf("default escalation rounds = %d, want at least 5", got)
	}
	cfg := releaseWorkspace(t)
	cfg.Release.Escalation = 2
	if got := escalations(cfg); got != 2 {
		t.Fatalf("escalation rounds = %d, want the configured 2", got)
	}
}

func TestEscalationRepairsAndRetriesUntilTheReleaseSucceeds(t *testing.T) {
	cfg := releaseWorkspace(t)
	cfg.Release.Escalation = 3
	checks, repairs, resets := 0, 0, 0
	duty := releaseDuty{
		check: func(context.Context, releasebot.Config, *slog.Logger) error {
			checks++
			if checks < 3 {
				return budgetExhausted("publication failed")
			}
			return nil
		},
		repair: func(context.Context, Config, *slog.Logger) (string, error) {
			repairs++
			return strings.Repeat("a", 40), nil
		},
		reset: func(releasebot.Config) error { resets++; return nil },
	}
	report, err := shipReleased(context.Background(), cfg, nil, duty)
	if err != nil {
		t.Fatalf("the release succeeded after repair, so the run must not fail: %v", err)
	}
	if repairs != 2 || resets != 2 {
		t.Fatalf("repairs = %d, resets = %d, want 2 and 2", repairs, resets)
	}
	if checks != 3 {
		t.Fatalf("checks = %d, want the initial run and two retries", checks)
	}
	if report.Status != "waiting" {
		t.Fatalf("status = %q, want waiting for a check that published nothing: %+v", report.Status, report)
	}
	if len(report.Repairs) != 2 {
		t.Fatalf("report must name the repairs it published: %+v", report)
	}
}

func TestEscalationStopsAtTheRoundBudget(t *testing.T) {
	cfg := releaseWorkspace(t)
	cfg.Release.Escalation = 2
	repairs := 0
	duty := releaseDuty{
		check: func(context.Context, releasebot.Config, *slog.Logger) error {
			return budgetExhausted("still failing")
		},
		repair: func(context.Context, Config, *slog.Logger) (string, error) {
			repairs++
			return strings.Repeat("b", 40), nil
		},
		reset: func(releasebot.Config) error { return nil },
	}
	report, err := shipReleased(context.Background(), cfg, nil, duty)
	if err == nil {
		t.Fatal("an exhausted release must be reported as a failure")
	}
	if repairs != 2 {
		t.Fatalf("repairs = %d, want the configured budget of 2", repairs)
	}
	if report.Status != "blocked" {
		t.Fatalf("status = %q, want blocked: %+v", report.Status, report)
	}
}

func TestEscalationStopsWhenTheRepairPublishesNothing(t *testing.T) {
	cfg := releaseWorkspace(t)
	cfg.Release.Escalation = 5
	repairs, resets := 0, 0
	duty := releaseDuty{
		check: func(context.Context, releasebot.Config, *slog.Logger) error {
			return budgetExhausted("nothing can be fixed")
		},
		repair: func(context.Context, Config, *slog.Logger) (string, error) {
			repairs++
			// The agent left the checkout unchanged: a second round would
			// measure the same repository and fail the same way.
			return "", nil
		},
		reset: func(releasebot.Config) error { resets++; return nil },
	}
	if _, err := shipReleased(context.Background(), cfg, nil, duty); err == nil {
		t.Fatal("an unrepaired release must be reported as a failure")
	}
	if repairs != 1 {
		t.Fatalf("repairs = %d, want exactly one attempt before stopping", repairs)
	}
	if resets != 0 {
		t.Fatalf("resets = %d, want none: the engine budget was never spent again", resets)
	}
}

func TestEscalationDoesNotRepairAnUnrelatedFailure(t *testing.T) {
	cfg := releaseWorkspace(t)
	checks, repairs := 0, 0
	duty := releaseDuty{
		check: func(context.Context, releasebot.Config, *slog.Logger) error {
			checks++
			// A setup failure is not a repository problem.
			return errors.New("agent.command is required")
		},
		repair: func(context.Context, Config, *slog.Logger) (string, error) {
			repairs++
			return strings.Repeat("c", 40), nil
		},
	}
	if _, err := shipReleased(context.Background(), cfg, nil, duty); err == nil {
		t.Fatal("a setup failure must still fail the run")
	}
	if checks != 1 || repairs != 0 {
		t.Fatalf("checks = %d, repairs = %d, want 1 and 0", checks, repairs)
	}
}

func TestEscalationSkipsRepairWhenTheContextIsDone(t *testing.T) {
	cfg := releaseWorkspace(t)
	repairs := 0
	ctx, cancel := context.WithCancel(context.Background())
	duty := releaseDuty{
		check: func(context.Context, releasebot.Config, *slog.Logger) error {
			cancel()
			return budgetExhausted("cancelled")
		},
		repair: func(context.Context, Config, *slog.Logger) (string, error) {
			repairs++
			return strings.Repeat("d", 40), nil
		},
	}
	if _, err := shipReleased(ctx, cfg, nil, duty); err == nil {
		t.Fatal("a cancelled run must report its failure")
	}
	if repairs != 0 {
		t.Fatalf("repairs = %d, want none after cancellation", repairs)
	}
}

func TestReleaseRepairPromptCarriesTheFailureAndTheRules(t *testing.T) {
	cfg := testWorkspace(t)
	prompt := releaseRepairPrompt(cfg, "main", strings.Repeat("e", 40), "the publisher could not authenticate")
	for _, want := range []string{
		"the publisher could not authenticate",
		"Never disable, skip, weaken, or delete a check",
		"Never move, rewrite or delete a published tag",
		"Do not commit, push, or touch Git history",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt is missing %q:\n%s", want, prompt)
		}
	}
}

func TestReleaseRepairPromptBoundsALongFailure(t *testing.T) {
	cfg := testWorkspace(t)
	prompt := releaseRepairPrompt(cfg, "main", strings.Repeat("f", 40), strings.Repeat("x", 20000))
	if len(prompt) > 12000 {
		t.Fatalf("prompt is %d bytes, which is too large to hand an agent", len(prompt))
	}
}
