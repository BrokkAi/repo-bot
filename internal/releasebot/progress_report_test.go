package releasebot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProgressReportCountsPhasesAndChecks(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	job := &Job{
		Target:         "target",
		WorkBranch:     "brb/release-test",
		Started:        now.Add(-time.Hour),
		AttemptStarted: now.Add(-10 * time.Minute),
		Phase:          "validating",
		PhaseStarted:   now.Add(-5 * time.Minute),
		Plan: &PublicationPlan{
			Commit: "commit",
			Tag:    "v1.0.0",
			Destinations: []Destination{
				{Name: "crates.io", Checks: []PublishabilityCheck{{Kind: "build"}, {Kind: "authorization"}, {Kind: "version"}}, Verify: []string{"true"}},
				{Name: "npm", Checks: []PublishabilityCheck{{Kind: "build"}, {Kind: "authorization"}, {Kind: "version"}}, Verify: []string{"true"}},
			},
		},
		Phases: []PhaseRecord{{Phase: "preflight", Started: now.Add(-10 * time.Minute), Ended: now.Add(-5 * time.Minute)}},
		Checks: []CheckRecord{
			{Destination: "crates.io", Kind: "build", Started: now.Add(-4 * time.Minute), Ended: now.Add(-3 * time.Minute)},
			{Destination: "crates.io", Kind: "authorization", Started: now.Add(-2 * time.Minute)},
			{Destination: "npm", Kind: "build", Started: now.Add(-2 * time.Minute), Ended: now.Add(-2 * time.Minute), Cached: true},
		},
	}
	progress := (&State{Job: job}).ProgressReport()
	if progress == nil {
		t.Fatal("no progress for a pending job")
	}
	if progress.Total != 9 || progress.Completed != 3 || progress.Percent != 33 {
		t.Fatalf("progress = %+v, want 3/9 (33%%)", progress)
	}
	steps := map[string]ProgressStep{}
	for _, step := range progress.Steps {
		key := step.Name
		if step.Group != "" {
			key = step.Group + "/" + step.Name
		}
		steps[key] = step
	}
	if step := steps["Preparation"]; step.Status != "done" || step.Started.IsZero() || step.Finished.IsZero() {
		t.Fatalf("preparation = %+v", step)
	}
	if step := steps["Validation"]; step.Status != "running" || !step.Started.Equal(now.Add(-5*time.Minute)) {
		t.Fatalf("validation = %+v", step)
	}
	if step := steps["Validation/crates.io · build"]; step.Status != "done" || step.Finished.IsZero() {
		t.Fatalf("completed build = %+v", step)
	}
	if step := steps["Validation/crates.io · authorization"]; step.Status != "running" || !step.Finished.IsZero() {
		t.Fatalf("running authorization = %+v", step)
	}
	if step := steps["Validation/npm · build"]; step.Status != "done" || step.Detail != "cached" {
		t.Fatalf("cached build = %+v", step)
	}
	if step := steps["Validation/crates.io · version"]; step.Status != "pending" {
		t.Fatalf("pending version = %+v", step)
	}
	if step := steps["Publication"]; step.Status != "pending" {
		t.Fatalf("publication = %+v", step)
	}
	if step := steps["Verification"]; step.Status != "pending" {
		t.Fatalf("verification = %+v", step)
	}
}

func TestProgressReportBeforeAPlanHasOnlyPreparation(t *testing.T) {
	job := &Job{Target: "target", WorkBranch: "brb/release-test", AttemptStarted: time.Now().UTC().Add(-time.Minute), Phase: "preflight", PhaseStarted: time.Now().UTC().Add(-time.Minute)}
	progress := (&State{Job: job}).ProgressReport()
	if progress == nil || progress.Total != 1 || progress.Completed != 0 {
		t.Fatalf("pre-plan progress = %+v", progress)
	}
	if len(progress.Steps) == 0 || progress.Steps[0].Status != "running" {
		t.Fatalf("preparation step = %+v", progress.Steps)
	}
}

func TestAttemptRecordsPhaseAndCheckTimings(t *testing.T) {
	f := newFixture(t)
	f.engine.agent = scriptedAgent(func(_ context.Context, prompt string) (Result, error) {
		if strings.HasPrefix(prompt, "# Publishability") {
			return Result{Status: "ready", Plan: f.plan()}, nil
		}
		return Result{}, errors.New("fixture publisher failed")
	})
	if err := f.engine.cycle(context.Background(), false); err == nil {
		t.Fatal("fixture should fail at publication")
	}
	s := fixtureState(t, f)
	if s.Job == nil {
		t.Fatal("failed attempt dropped the job")
	}
	phases := map[string]PhaseRecord{}
	for _, phase := range s.Job.Phases {
		phases[phase.Phase] = phase
	}
	for _, name := range []string{"preflight", "validating", "publish"} {
		phase, ok := phases[name]
		if !ok || phase.Started.IsZero() || phase.Ended.IsZero() {
			t.Fatalf("phase %s was not recorded with a duration: %+v", name, s.Job.Phases)
		}
	}
	if phases["publish"].Outcome != "failed" {
		t.Fatalf("failed publication recorded as %q", phases["publish"].Outcome)
	}
	if len(s.Job.Checks) != 3 {
		t.Fatalf("checks = %+v, want three", s.Job.Checks)
	}
	for _, check := range s.Job.Checks {
		if check.Started.IsZero() || check.Ended.IsZero() || check.Failed {
			t.Fatalf("check was not recorded as completed: %+v", check)
		}
	}
}
