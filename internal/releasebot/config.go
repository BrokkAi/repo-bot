package releasebot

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
	Repo      string   `json:"repo,omitempty"`
	Host      string   `json:"host"`
	Workflows []string `json:"workflows"`
	Assets    []string `json:"assets"`
}
type Config struct {
	Remote              string       `json:"remote"`
	Branch              string       `json:"branch"`
	Directory           string       `json:"directory"`
	StateDirectory      string       `json:"state_directory"`
	InitialRef          string       `json:"initial_ref,omitempty"`
	InstructionFiles    []string     `json:"instruction_files"`
	Agent               AgentConfig  `json:"agent"`
	GitHub              GitHubConfig `json:"github"`
	Poll                Duration     `json:"poll"`
	Daily               Duration     `json:"daily"`
	MinimumGap          Duration     `json:"minimum_gap"`
	Quiet               Duration     `json:"quiet"`
	BurstWindow         Duration     `json:"burst_window"`
	Burst               int          `json:"burst"`
	Timeout             Duration     `json:"timeout"`
	VerificationTimeout Duration     `json:"verification_timeout"`
	RetryDelay          Duration     `json:"retry_delay"`
	Attempts            int          `json:"attempts"`
	// JobMaxAge bounds how long a pending release may keep retrying. Past it
	// the engine starts over from the current branch rather than resuming a
	// target frozen before a later release landed.
	JobMaxAge Duration `json:"job_max_age"`
	// Target is the commit the host proved releasable, normally the newest
	// commit on the branch whose checks are green. A new job freezes it instead
	// of the branch head; a pending job keeps its own target.
	Target        string   `json:"-"`
	Triage        bool     `json:"triage"`
	TriageTimeout Duration `json:"triage_timeout"`
	Verify        []string `json:"verify,omitempty"`
	Preflight     []string `json:"preflight,omitempty"`
	// ReleaseTriggerIgnore lists repository-relative files, and directories
	// ending in "/", whose changes alone never start a new automatic release.
	ReleaseTriggerIgnore []string `json:"release_trigger_ignore,omitempty"`
	// Notify is an optional operator command run, best effort, with a
	// versioned JSON event on stdin after a verified release or before exiting
	// on an exhausted retry budget. Empty disables it. NotifyTimeout bounds
	// each invocation and is required with a command.
	Notify        []string `json:"notify,omitempty"`
	NotifyTimeout Duration `json:"notify_timeout,omitempty"`
	// Workflow optionally enables Go-driven GitHub Actions job orchestration
	// (dispatch, per-job polling, automatic rerun-failed-jobs, targeted repair
	// reruns, and draft promotion) instead of long LLM polling loops.
	Workflow *WorkflowConfig `json:"workflow,omitempty"`
}

// WorkflowConfig configures Go-driven GitHub Actions orchestration for a
// release. All fields are optional; even when Workflow is nil, the verifier
// still performs bounded rerun-failed-jobs on failed publication workflows.
type WorkflowConfig struct {
	// Workflow is the release workflow filename or name (e.g. "release.yml").
	// When set, Go drives CI/dispatch/repair/publish orchestration directly.
	Workflow string `json:"workflow,omitempty"`
	// ProbeWorkflow is an optional workflow_dispatch workflow used during the
	// repair loop to re-run only broken jobs without rebuilding passing ones.
	ProbeWorkflow string `json:"probe_workflow,omitempty"`
	// JobInput is the workflow_dispatch input name (e.g. "jobs" or "targets")
	// that receives the comma-separated list of broken job names on targeted
	// reruns.
	JobInput string `json:"job_input,omitempty"`
	// MaxJobReruns bounds automatic rerun-failed-jobs calls per workflow run
	// (default 2).
	MaxJobReruns int `json:"max_job_reruns,omitempty"`
	// PromoteOnGreen undrafts the workflow's draft GitHub release once all
	// jobs succeed instead of running a second full matrix on tag push.
	PromoteOnGreen bool `json:"promote_on_green,omitempty"`
	// SkipPreflightAuthProbes allows PublicationPlans without LLM-invented
	// authorization probe commands (relying on workflow execution + version
	// checks instead).
	SkipPreflightAuthProbes bool `json:"skip_preflight_auth_probes,omitempty"`
}

func DefaultConfig() Config {
	return Config{
		Branch: "master", Directory: "var/checkout", StateDirectory: "var/state",
		InstructionFiles: []string{"AGENTS.md", "RELEASING.md", "RELEASE.md", "CONTRIBUTING.md"},
		Agent:            AgentConfig{Command: []string{"codex-acp"}}, GitHub: GitHubConfig{Host: "github.com"},
		Poll: Duration(5 * time.Minute), Daily: Duration(24 * time.Hour), MinimumGap: Duration(2 * time.Hour), Quiet: Duration(15 * time.Minute), BurstWindow: Duration(2 * time.Hour), Burst: 5,
		// A publish cycle with macOS builds runs about 75 minutes on its own,
		// before the preparation and PR checks in the same attempt.
		Timeout: Duration(4 * time.Hour), VerificationTimeout: Duration(30 * time.Minute), RetryDelay: Duration(15 * time.Minute),
		// Ten attempts at four hours each plus their retry delays is under two
		// days, so a job older than this is not making progress.
		JobMaxAge: Duration(48 * time.Hour),
		// A release that fails is worth many attempts: the point of the duty is
		// that a release goes out. A failure that never clears still stops, and
		// the host may add repairs between budgets on top of this number.
		Attempts: 10,
		Triage:   true, TriageTimeout: Duration(10 * time.Minute),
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
	// A relative filesystem remote in a configuration file is relative to that
	// file, not to whatever directory the daemon happens to start in.
	if cfg.Remote != "" && !strings.HasPrefix(cfg.Remote, "-") && !isRemoteURL(cfg.Remote) && !filepath.IsAbs(cfg.Remote) {
		cfg.Remote = filepath.Join(base, cfg.Remote)
	}
	for _, path := range []*string{&cfg.Directory, &cfg.StateDirectory} {
		if !filepath.IsAbs(*path) {
			*path = filepath.Join(base, *path)
		}
		*path, err = canonical(*path)
		if err != nil {
			return cfg, err
		}
	}
	return cfg, cfg.Validate()
}

// Resolve existing ancestors, including symlinks, even before clone creation.
func canonical(path string) (string, error) {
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
	parent, err = canonical(parent)
	return filepath.Join(parent, filepath.Base(path)), err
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
func (c Config) Validate() error {
	if c.Remote == "" || strings.HasPrefix(c.Remote, "-") {
		return errors.New("remote is required")
	}
	if c.Branch == "" || strings.HasPrefix(c.Branch, "-") || strings.Contains(c.Branch, "..") {
		return errors.New("invalid branch")
	}
	if c.Directory == "" || c.StateDirectory == "" {
		return errors.New("directory and state_directory are required")
	}
	for _, pair := range [][2]string{{c.Directory, c.StateDirectory}, {c.StateDirectory, c.Directory}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err != nil {
			return err
		}
		if rel == "." || filepath.IsLocal(rel) {
			return errors.New("checkout and state directories must not overlap")
		}
	}
	if len(c.Agent.Command) == 0 || c.Agent.Command[0] == "" {
		return errors.New("agent.command is required")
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
	if len(c.Verify) > 0 && c.Verify[0] == "" {
		return errors.New("verify command is empty")
	}
	if len(c.Preflight) > 0 && c.Preflight[0] == "" {
		return errors.New("preflight command is empty")
	}
	if len(c.Notify) > 0 && strings.TrimSpace(c.Notify[0]) == "" {
		return errors.New("notify command is empty")
	}
	for _, arg := range c.Notify {
		if strings.ContainsRune(arg, 0) {
			return errors.New("notify arguments must not contain NUL bytes")
		}
	}
	if c.NotifyTimeout < 0 || len(c.Notify) > 0 && c.NotifyTimeout <= 0 {
		return errors.New("notify_timeout must be positive when notify is configured")
	}
	for _, s := range c.InstructionFiles {
		if !filepath.IsLocal(s) {
			return fmt.Errorf("instruction file must be relative: %s", s)
		}
	}
	for _, entry := range c.ReleaseTriggerIgnore {
		if err := validTriggerIgnore(entry); err != nil {
			return err
		}
	}
	for _, pattern := range c.GitHub.Assets {
		if _, err := filepath.Match(pattern, ""); err != nil {
			return err
		}
	}
	for _, name := range c.GitHub.Workflows {
		if name == "" {
			return errors.New("required workflow cannot be empty")
		}
	}
	for _, d := range []Duration{c.Poll, c.Daily, c.BurstWindow, c.Timeout, c.VerificationTimeout, c.RetryDelay, c.JobMaxAge, c.TriageTimeout} {
		if d <= 0 {
			return errors.New("poll, daily, burst_window, timeout, verification_timeout, retry_delay, job_max_age and triage_timeout must be positive")
		}
	}
	if c.Quiet < 0 || c.MinimumGap < 0 || c.Burst < 0 || c.Attempts < 1 || c.MinimumGap > c.Daily {
		return errors.New("invalid schedule or retry limits")
	}
	if c.Workflow != nil && c.Workflow.MaxJobReruns < 0 {
		return errors.New("workflow.max_job_reruns must be non-negative")
	}
	return nil
}

// validTriggerIgnore accepts a literal repository-relative file path, or a
// directory prefix with a trailing slash. Globs, backslashes, absolute paths,
// surrounding whitespace, and empty, "." or ".." segments are refused rather
// than reinterpreted.
func validTriggerIgnore(entry string) error {
	invalid := fmt.Errorf("release_trigger_ignore entry %q must be a repository-relative file, or directory ending in /, without globs or . and .. segments", entry)
	name := strings.TrimSuffix(entry, "/")
	if name == "" || strings.TrimSpace(entry) != entry || strings.ContainsAny(entry, "*?[\\") {
		return invalid
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return invalid
		}
	}
	return nil
}

// triggerIgnored reports whether a changed repository path is excluded from
// starting a release: an exact file entry, or a path under a directory entry.
// Matching is byte-exact and case-sensitive. A submodule is reported as its
// bare path, so only a file entry such as "vendor/sub" ignores its bumps.
func (c Config) triggerIgnored(path string) bool {
	for _, entry := range c.ReleaseTriggerIgnore {
		if path == entry || strings.HasSuffix(entry, "/") && strings.HasPrefix(path, entry) {
			return true
		}
	}
	return false
}
