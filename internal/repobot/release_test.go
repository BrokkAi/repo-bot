package repobot

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseDutyIsOffUnlessEnabled(t *testing.T) {
	cfg := workspace(t)
	if _, ok := releaseConfig(cfg); ok {
		t.Fatal("a configuration without a release block must not publish anything")
	}
	cfg.Release = &ReleaseConfig{}
	if _, ok := releaseConfig(cfg); ok {
		t.Fatal("a release block that is not enabled must not publish anything")
	}
	cfg.Release.Enabled = true
	if _, ok := releaseConfig(cfg); !ok {
		t.Fatal("an enabled release block must configure the duty")
	}
}

func TestReleaseDutyKeepsItsOwnCheckoutAndState(t *testing.T) {
	cfg := workspace(t)
	cfg.Release = &ReleaseConfig{Enabled: true, Daily: Duration(0)}
	release, ok := releaseConfig(cfg)
	if !ok {
		t.Fatal("release duty was not configured")
	}
	if release.Directory == cfg.Directory {
		t.Fatalf("release duty shares the repair checkout %q", cfg.Directory)
	}
	if release.StateDirectory == cfg.StateDirectory {
		t.Fatalf("release duty shares the repair state directory %q", cfg.StateDirectory)
	}
	if got, want := release.StateDirectory, filepath.Join(cfg.StateDirectory, "release"); got != want {
		t.Fatalf("release state directory = %q, want %q", got, want)
	}
	// The engine refuses overlapping checkout and state directories, so a
	// mapping that nested one inside the other would fail every run.
	outside := release.Directory
	if filepath.Dir(outside) == release.StateDirectory {
		t.Fatalf("release checkout %q is inside its state directory %q", outside, release.StateDirectory)
	}
}

func TestReleaseDutyReportsNoPublicationWhenNothingIsUnreleased(t *testing.T) {
	origin, head := originRepository(t)
	cfg := workspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	// No GitHub repository: bootstrap has nothing to ask, so the released
	// commit comes from initial_ref and the branch is fully released.
	cfg.GitHub.Repo = ""
	cfg.Release = &ReleaseConfig{Enabled: true, InitialRef: head}
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	report, err := shipRelease(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("a released branch must not fail the run: %v", err)
	}
	if report == nil {
		t.Fatal("an enabled release duty must report what it checked")
	}
	if report.Status != "waiting" {
		t.Fatalf("status = %q, want waiting: %+v", report.Status, report)
	}
	if report.Tag != "" || report.Commit != "" {
		t.Fatalf("nothing was published, but the report names one: %+v", report)
	}
	// The engine's state lives beside the repair state, never inside it, and
	// the repair state is untouched by a release check.
	releaseState := filepath.Join(cfg.StateDirectory, "release", "state.json")
	if _, err := os.Stat(releaseState); err != nil {
		t.Fatalf("release state was not recorded: %v", err)
	}
	if _, err := os.Stat(statePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("a release check wrote the repair state: %v", err)
	}
}

func TestShipReleaseIsInertWhenDisabled(t *testing.T) {
	origin, head := originRepository(t)
	cfg := workspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.GitHub.Repo = ""
	cfg.Release = &ReleaseConfig{InitialRef: head}
	cfg, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	report, err := shipRelease(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report != nil {
		t.Fatalf("a disabled release duty reported %+v", report)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDirectory, "release")); !os.IsNotExist(err) {
		t.Fatalf("a disabled release duty created state: %v", err)
	}
}
