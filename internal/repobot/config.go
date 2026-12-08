// Package repobot observes one GitHub repository and keeps the branch it covers
// healthy. It reports a complete inventory and, when the branch is failing its
// checks, repairs it with an agent.
package repobot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/runner"

	"github.com/BrokkAi/repo-bot/internal/releasebot"
	"github.com/BrokkAi/repo-bot/internal/toolchain"
)

type Duration time.Duration

func (d *Duration) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(value)
	if err == nil {
		*d = Duration(parsed)
	}
	return err
}
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

type AgentConfig = runner.AgentConfig

type GitHubConfig struct {
	Repo string `json:"repo,omitempty"`
	Host string `json:"host"`
}

type Config struct {
	Remote         string `json:"remote"`
	Branch         string `json:"branch"`
	Directory      string `json:"directory"`
	StateDirectory string `json:"state_directory"`
	// WorkspaceDirectory holds the private checkouts jobs run in. Directory is
	// the managed Git repository those checkouts borrow objects from; it is
	// never an agent's working directory. Empty means a "workspaces" directory
	// under StateDirectory.
	WorkspaceDirectory string       `json:"workspace_directory,omitempty"`
	InstructionFiles   []string     `json:"instruction_files"`
	Agent              AgentConfig  `json:"agent"`
	GitHub             GitHubConfig `json:"github"`
	Timeout            Duration     `json:"timeout"`
	// Poll is the standalone observation interval. Town schedules its own runs.
	Poll Duration `json:"poll"`
	// MaxRepairs bounds the agent attempts spent on one failure signature. A
	// new head with the same failing checks continues the budget; a different
	// failure starts a fresh one.
	MaxRepairs int `json:"max_repairs"`
	// RepairMode publishes a verified repair by fast-forward push ("" or
	// "push") or by a pull request ("pr"). PR mode is for branches that move
	// faster than a repair can land, or that refuse direct pushes.
	RepairMode string `json:"repair_mode,omitempty"`
	// Verify is the operator's command. A repair is pushed only when it passes.
	Verify []string `json:"verify,omitempty"`
	// Job is the repository job definition to read after checkout. A relative
	// path is read from the checked-out revision; an absolute path is read
	// from the container filesystem.
	Job string `json:"job,omitempty"`
	// Setup is the deployment-level setup step list used when no job file is
	// named. A job file's setup steps replace it.
	Setup []toolchain.Step `json:"setup,omitempty"`
	// AllowUnverified publishes a repair without a Verify command. It exists
	// for a repository with no meaningful check, and it is off by default:
	// pushing an agent's work to a branch nobody verified is the most
	// dangerous thing this bot can do.
	AllowUnverified bool `json:"allow_unverified,omitempty"`
	// DryRun leaves the repair in the worktree and publishes nothing.
	DryRun bool `json:"dry_run"`
	// Release enables and tunes the release duty. Absent or disabled, this bot
	// only observes and repairs.
	Release *ReleaseConfig `json:"release,omitempty"`
	// jobPath remembers a job file already loaded, so later runs in the same
	// process re-read it instead of treating the cleared Job field as "none".
	jobPath string
}

// ReleaseConfig configures the release duty. The zero value is disabled, so a
// configuration that predates the duty never publishes anything.
type ReleaseConfig struct {
	// Enabled turns the duty on. It is the only required field.
	Enabled bool `json:"enabled"`
	// InitialRef is the released commit to start from when the repository has
	// no published release to discover. Without it, and without github.repo,
	// every commit on the branch looks unreleased.
	InitialRef string `json:"initial_ref,omitempty"`
	// Attempts bounds publication attempts before the duty reports exhausted.
	Attempts int `json:"attempts,omitempty"`
	// Timeout bounds one release attempt, including the publish workflow.
	// Zero means the engine's default.
	Timeout Duration `json:"timeout,omitempty"`
	// JobMaxAge bounds how long a pending release may retry across restarts.
	// Past it the duty starts over from the branch instead of resuming a
	// target frozen before a later release landed.
	JobMaxAge Duration `json:"job_max_age,omitempty"`
	// Escalation is how many times a failed release is repaired and retried
	// after the engine spends its own attempt budget. Zero means the default;
	// the repair is the last resort, so it is worth several rounds.
	Escalation int `json:"escalation,omitempty"`
	// Daily is the deadline after which unreleased commits are released.
	Daily Duration `json:"daily,omitempty"`
	// MinimumGap is the shortest time between two releases.
	MinimumGap Duration `json:"minimum_gap,omitempty"`
	// Quiet is how long the branch must be still before a burst release.
	Quiet Duration `json:"quiet,omitempty"`
	// BurstWindow is the window a burst of commits is counted in.
	BurstWindow Duration `json:"burst_window,omitempty"`
	// Burst is the number of commits in that window that may trigger a release.
	Burst int `json:"burst,omitempty"`
	// Triage lets a short read-only session decide whether the unreleased range
	// needs an early release. It never blocks the daily deadline.
	Triage *bool `json:"triage,omitempty"`
	// Preflight is the operator's publishability command, run before publishing.
	Preflight []string `json:"preflight,omitempty"`
	// Verify is an optional post-publication verification command run after the
	// release is published. It is deliberately separate from the top-level
	// branch repair verify command.
	Verify []string `json:"verify,omitempty"`
	// Workflows and Assets are the workflow runs and release assets that must
	// exist before a release counts as verified.
	Workflows []string `json:"workflows,omitempty"`
	Assets    []string `json:"assets,omitempty"`
	// Workflow optionally enables Go-driven GitHub Actions job orchestration
	// (dispatch, per-job polling, rerun-failed-jobs, targeted repair reruns,
	// and draft promotion).
	Workflow *releasebot.WorkflowConfig `json:"workflow,omitempty"`
}

func DefaultConfig() Config {
	return Config{
		Branch: "master", Directory: "var/checkout", StateDirectory: "var/state",
		InstructionFiles: []string{"AGENTS.md", "README.md"},
		Agent:            AgentConfig{Command: []string{"codex-acp"}}, GitHub: GitHubConfig{Host: "github.com"},
		Timeout: Duration(time.Hour), Poll: Duration(15 * time.Minute),
		// A failing branch is worth many attempts: the point of the bot is a
		// green branch, and a repair that does not land costs only an agent run.
		MaxRepairs: 10,
	}
}

func ReadConfig(filename string) (Config, error) {
	cfg := DefaultConfig()
	f, err := os.Open(filename)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("expected one configuration object")
	}
	base, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return cfg, err
	}
	if cfg.Remote != "" && !strings.HasPrefix(cfg.Remote, "-") && !isRemoteURL(cfg.Remote) && !filepath.IsAbs(cfg.Remote) {
		cfg.Remote = filepath.Join(base, cfg.Remote)
	}
	for _, path := range []*string{&cfg.Directory, &cfg.StateDirectory} {
		if !filepath.IsAbs(*path) {
			*path = filepath.Join(base, *path)
		}
		if *path, err = canonical(*path); err != nil {
			return cfg, err
		}
	}
	if cfg.WorkspaceDirectory != "" {
		if !filepath.IsAbs(cfg.WorkspaceDirectory) {
			cfg.WorkspaceDirectory = filepath.Join(base, cfg.WorkspaceDirectory)
		}
		if cfg.WorkspaceDirectory, err = canonical(cfg.WorkspaceDirectory); err != nil {
			return cfg, err
		}
	}
	return cfg, cfg.Validate()
}

func isRemoteURL(raw string) bool {
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		return true
	}
	colon := strings.IndexByte(raw, ':')
	slash := strings.IndexByte(raw, '/')
	return colon >= 0 && (slash < 0 || colon < slash) && !filepath.IsAbs(raw)
}

func canonical(path string) (string, error) { return resolvePath(filepath.Clean(path), 0) }

// inside reports whether child is parent or a path below it.
func inside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// overlaps reports whether either path is the other or lives below it.
func overlaps(a, b string) bool { return inside(a, b) || inside(b, a) }

func resolvePath(path string, depth int) (string, error) {
	if depth > 255 {
		return "", errors.New("too many symlink levels")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	parent, err = resolvePath(parent, depth+1)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

var slug = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func (c Config) GitHubRepo() string {
	if c.GitHub.Repo != "" {
		return c.GitHub.Repo
	}
	path := ""
	if prefix := "git@" + c.GitHub.Host + ":"; strings.HasPrefix(c.Remote, prefix) {
		path = strings.TrimPrefix(c.Remote, prefix)
	}
	if u, err := url.Parse(c.Remote); err == nil && u.Hostname() == c.GitHub.Host {
		path = strings.TrimPrefix(u.Path, "/")
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	if slug.MatchString(path) {
		return path
	}
	return ""
}

// resolved makes the workspace paths absolute and canonical. Git reports an
// absolute real path for a checkout, so a relative or symlinked directory must
// be resolved before it is compared with one, or every managed clone looks
// foreign (and a relative --data path would break the first repair).
func (c Config) resolved() (Config, error) {
	var err error
	if c.Directory, err = filepath.Abs(c.Directory); err != nil {
		return c, err
	}
	if c.Directory, err = canonical(c.Directory); err != nil {
		return c, err
	}
	if c.StateDirectory, err = filepath.Abs(c.StateDirectory); err != nil {
		return c, err
	}
	if c.StateDirectory, err = canonical(c.StateDirectory); err != nil {
		return c, err
	}
	if c.WorkspaceDirectory == "" {
		c.WorkspaceDirectory = filepath.Join(c.StateDirectory, "workspaces")
	}
	if c.WorkspaceDirectory, err = filepath.Abs(c.WorkspaceDirectory); err != nil {
		return c, err
	}
	c.WorkspaceDirectory, err = canonical(c.WorkspaceDirectory)
	return c, err
}

// InventoryOnly reports whether this configuration can observe the repository
// but must not attempt a repair. Observation needs no agent and no checkout.
func (c Config) InventoryOnly() bool { return len(c.Agent.Command) == 0 || c.Agent.Command[0] == "" }

// releaseEnabled reports whether the release duty is configured on.
func (c Config) releaseEnabled() bool { return c.Release != nil && c.Release.Enabled }

func (c Config) Validate() error {
	return c.validate(false)
}

// Only a Town run may leave the branch unresolved. Standalone watches need a
// concrete branch before locking and loading their state.
func (c Config) validate(allowDefaultBranch bool) error {
	if c.Remote == "" || strings.HasPrefix(c.Remote, "-") {
		return errors.New("remote is required")
	}
	if !(allowDefaultBranch && c.Branch == "") && !validBranch(c.Branch) {
		return fmt.Errorf("invalid branch %q", c.Branch)
	}
	if c.Directory == "" || c.StateDirectory == "" {
		return errors.New("directory and state_directory are required")
	}
	if overlaps(c.Directory, c.StateDirectory) || overlaps(c.StateDirectory, c.Directory) {
		return errors.New("checkout and state directories must not overlap")
	}
	if c.WorkspaceDirectory != "" {
		// The managed repository is the source of worktrees. Putting a
		// workspace root inside it, or the repository inside a workspace root,
		// would let cleanup touch the repository or a checkout borrow the wrong
		// Git metadata.
		if overlaps(c.Directory, c.WorkspaceDirectory) {
			return errors.New("checkout and workspace directories must not overlap")
		}
		// Workspaces may live under the state directory (the default), but the
		// state directory may not live under the workspace root: pruning
		// ephemeral workspaces must never be able to remove state.
		if inside(c.WorkspaceDirectory, c.StateDirectory) {
			return errors.New("state directory must not be inside the workspace directory")
		}
	}
	if c.Agent.Effort != "" && strings.TrimSpace(c.Agent.Effort) == "" {
		return errors.New("agent.effort requires a reasoning effort value")
	}
	if c.GitHub.Repo != "" && !slug.MatchString(c.GitHub.Repo) {
		return errors.New("github.repo must be owner/repository")
	}
	if c.GitHub.Host == "" || strings.ContainsAny(c.GitHub.Host, " /:\\") {
		return errors.New("invalid github.host")
	}
	if c.GitHubRepo() == "" {
		return errors.New("github.repo is required when the remote does not name one")
	}
	if len(c.Verify) > 0 && c.Verify[0] == "" {
		return errors.New("verify command is empty")
	}
	// A bot that can launch an agent must be able to prove its work before
	// publishing it. An inventory-only configuration launches no agent, so it
	// needs no verification command.
	if !c.InventoryOnly() && len(c.Verify) == 0 && !c.AllowUnverified && c.Job == "" {
		return errors.New("verify is required: a repair is published only when it passes, so name the command that proves it (or set allow_unverified for a repository with no meaningful check)")
	}
	if c.Job != "" && !filepath.IsAbs(c.Job) && !filepath.IsLocal(c.Job) {
		return fmt.Errorf("job path must be local or absolute: %s", c.Job)
	}
	if err := toolchain.ValidateSteps(c.Setup); err != nil {
		return err
	}
	for _, name := range c.InstructionFiles {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("instruction file must be relative: %s", name)
		}
	}
	if c.Timeout <= 0 || c.Poll <= 0 || c.MaxRepairs < 1 || c.MaxRepairs > 25 {
		return errors.New("durations must be positive and max_repairs must be between 1 and 25")
	}
	switch c.RepairMode {
	case "", "push", "pr":
	default:
		return fmt.Errorf("repair_mode must be push or pr, got %q", c.RepairMode)
	}
	return nil
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)

func validBranch(branch string) bool {
	return branchName.MatchString(branch) && !strings.Contains(branch, "..") && !strings.Contains(branch, "//") &&
		!strings.HasSuffix(branch, "/") && !strings.HasSuffix(branch, ".") && !strings.HasSuffix(branch, ".lock")
}
