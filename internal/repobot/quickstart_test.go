package repobot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuickConfigInfersEverythingButTheRepositoryName(t *testing.T) {
	fakeGitHub(t, map[string]string{
		"repos/acme/orchard": `{"default_branch":"develop"}`,
	})
	home := t.TempDir()
	cfg, err := QuickConfig(context.Background(), "acme/orchard", home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remote != "https://github.com/acme/orchard.git" {
		t.Fatalf("remote = %q", cfg.Remote)
	}
	if cfg.GitHubRepo() != "acme/orchard" {
		t.Fatalf("repo = %q", cfg.GitHubRepo())
	}
	// A guessed branch is how a bot watches a branch that does not exist.
	if cfg.Branch != "develop" {
		t.Fatalf("branch = %q, want the repository default", cfg.Branch)
	}
	if !strings.HasPrefix(cfg.Directory, home) || !strings.HasPrefix(cfg.StateDirectory, home) {
		t.Fatalf("directories escaped the data home: %q %q", cfg.Directory, cfg.StateDirectory)
	}
	// The agent keeps its defaults, so a quick start needs no agent flag.
	if len(cfg.Agent.Command) == 0 {
		t.Fatal("a quick configuration must select the default agent")
	}
}

func TestQuickConfigKeepsTwoRepositoriesApart(t *testing.T) {
	fakeGitHub(t, map[string]string{
		"repos/acme/one": `{"default_branch":"main"}`,
		"repos/acme/two": `{"default_branch":"main"}`,
	})
	home := t.TempDir()
	first, err := QuickConfig(context.Background(), "acme/one", home)
	if err != nil {
		t.Fatal(err)
	}
	second, err := QuickConfig(context.Background(), "acme/two", home)
	if err != nil {
		t.Fatal(err)
	}
	if first.Directory == second.Directory || first.StateDirectory == second.StateDirectory {
		t.Fatal("two repositories share a checkout or a state directory")
	}
	if filepath.Base(first.Directory) != "checkout" {
		t.Fatalf("unexpected layout %q", first.Directory)
	}
}

func TestQuickConfigRejectsANameThatIsNotARepository(t *testing.T) {
	bad := []string{"", "orchard", "acme/", "/orchard", "acme/orchard/extra", "acme/../etc"}
	for _, repo := range bad {
		if _, err := QuickConfig(context.Background(), repo, t.TempDir()); err == nil {
			t.Fatalf("%q was accepted as a repository", repo)
		}
	}
}

func TestQuickConfigExplainsHowToAuthenticate(t *testing.T) {
	fakeGitHub(t, map[string]string{}) // no job answers: gh fails
	_, err := QuickConfig(context.Background(), "acme/orchard", t.TempDir())
	if err == nil {
		t.Fatal("a failing gh must not be silent")
	}
	if !strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("the error must say how to fix it, got: %v", err)
	}
}

func TestQuickConfigRefusesAnUnusableDefaultBranch(t *testing.T) {
	for _, branch := range []string{"", "../main", "-main", "main?query", "main.lock"} {
		fakeGitHub(t, map[string]string{"repos/acme/orchard": `{"default_branch":"` + branch + `"}`})
		if _, err := QuickConfig(context.Background(), "acme/orchard", t.TempDir()); err == nil {
			t.Fatalf("default branch %q was accepted", branch)
		}
	}
}

func TestQuickConfigToleratesADotGitSuffix(t *testing.T) {
	fakeGitHub(t, map[string]string{"repos/acme/orchard": `{"default_branch":"main"}`})
	cfg, err := QuickConfig(context.Background(), "acme/orchard.git", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHubRepo() != "acme/orchard" {
		t.Fatalf("repo = %q", cfg.GitHubRepo())
	}
}

func TestAPublishingConfigurationMustNameItsVerification(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Verify = nil
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "verify is required") {
		t.Fatalf("publishing without verification must be refused: %v", err)
	}
	// An inventory-only configuration launches no agent, so it publishes
	// nothing and needs no verification command.
	cfg.Agent.Command = nil
	if err := cfg.Validate(); err != nil {
		t.Fatalf("an inventory-only configuration must be valid: %v", err)
	}
	// The escape hatch exists for a repository with no meaningful check.
	cfg = testWorkspace(t)
	cfg.Verify = nil
	cfg.AllowUnverified = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("allow_unverified must permit publishing: %v", err)
	}
}

func TestQuickConfigBranchNeedsNoGitHubRequest(t *testing.T) {
	// Any gh invocation fails: naming the branch must not require the API.
	fakeGitHub(t, map[string]string{})
	home := t.TempDir()
	cfg, err := QuickConfigBranch(context.Background(), "acme/orchard", home, "release/1.x")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Branch != "release/1.x" {
		t.Fatalf("branch = %q", cfg.Branch)
	}
	if _, err := QuickConfigBranch(context.Background(), "acme/orchard", home, "bad branch"); err == nil {
		t.Fatal("an invalid explicit branch was accepted")
	}
}

func TestDataHomeRejectsRelativeXDGDirectory(t *testing.T) {
	t.Setenv("REPO_BOT_DATA", "")
	t.Setenv("XDG_DATA_HOME", "relative/data")
	if _, err := DataHome(); err == nil {
		t.Fatal("a relative XDG_DATA_HOME was accepted")
	}
}
