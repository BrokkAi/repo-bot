package repobot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// QuickConfig builds a working configuration from a repository name alone, so
// the common case needs no configuration file:
//
//	repo-bot watch --repo acme/api --verify "make check"
//
// Everything it can infer, it infers: the remote from the name, the branch from
// the repository's own default, and the working directories from dataHome so
// two repositories never share one. What it cannot infer is the command that
// proves a repair is good, so the caller supplies it.
func QuickConfig(ctx context.Context, repo, dataHome string) (Config, error) {
	return quickConfig(ctx, repo, dataHome, "")
}

// QuickConfigBranch is QuickConfig with the branch already named, so a
// standalone watch can configure itself without a GitHub request when the
// operator supplied --branch.
func QuickConfigBranch(ctx context.Context, repo, dataHome, branch string) (Config, error) {
	return quickConfig(ctx, repo, dataHome, branch)
}

// quickConfig is QuickConfig with an optional branch. When the operator names
// the branch there is no reason to ask GitHub for the repository default (and
// no reason a read-only configuration needs GitHub access at all).
func quickConfig(ctx context.Context, repo, dataHome, branch string) (Config, error) {
	repo = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(repo), ".git"))
	if !slug.MatchString(repo) || strings.Contains(repo, "..") {
		return Config{}, fmt.Errorf("repository must be owner/name, got %q", repo)
	}
	if dataHome == "" {
		return Config{}, errors.New("a data directory is required")
	}
	cfg := DefaultConfig()
	cfg.GitHub.Repo = repo
	cfg.GitHub.Host = "github.com"
	cfg.Remote = "https://" + cfg.GitHub.Host + "/" + repo + ".git"
	// The directory names both parts of the slug, so two repositories on one
	// host never share a checkout, a state file or a repair worktree.
	base := filepath.Join(dataHome, strings.ReplaceAll(repo, "/", string(filepath.Separator)))
	cfg.Directory = filepath.Join(base, "checkout")
	cfg.StateDirectory = filepath.Join(base, "state")
	if branch != "" {
		if !validBranch(branch) {
			return Config{}, fmt.Errorf("invalid branch %q", branch)
		}
	} else {
		var err error
		branch, err = defaultBranch(ctx, cfg)
		if err != nil {
			return Config{}, err
		}
	}
	cfg.Branch = branch
	return cfg, nil
}

// defaultBranch asks GitHub which branch the repository itself considers
// default. Guessing main or master is how a bot ends up watching a branch that
// does not exist.
func defaultBranch(ctx context.Context, cfg Config) (string, error) {
	var repository struct {
		DefaultBranch string `json:"default_branch"`
	}
	gh := githubClient{config: cfg}
	if err := gh.api(ctx, "GET", gh.path(""), &repository); err != nil {
		return "", fmt.Errorf("ask GitHub for the default branch of %s (is gh authenticated? try `gh auth login`): %w", cfg.GitHubRepo(), err)
	}
	if !validBranch(repository.DefaultBranch) {
		return "", fmt.Errorf("GitHub reported an unusable default branch %q for %s", repository.DefaultBranch, cfg.GitHubRepo())
	}
	return repository.DefaultBranch, nil
}

// DataHome is where a quick configuration keeps its working directories:
// $REPO_BOT_DATA, then the XDG data directory, then ~/.local/share.
func DataHome() (string, error) {
	if dir := os.Getenv("REPO_BOT_DATA"); dir != "" {
		return dir, nil
	}
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", errors.New("XDG_DATA_HOME must be absolute")
		}
		return filepath.Join(dir, "repo-bot"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find a home directory for the bot data: %w", err)
	}
	return filepath.Join(home, ".local", "share", "repo-bot"), nil
}
