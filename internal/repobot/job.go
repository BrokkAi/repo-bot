package repobot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/BrokkAi/repo-bot/internal/toolchain"
	"github.com/BrokkAi/repo-bot/internal/workspace"
)

// Job is the repository-owned half of a bot configuration. It is read from the
// checked-out revision (or an absolute file supplied by the deployment) and
// describes what the repository needs, not where the bot runs.
type Job struct {
	Setup            []toolchain.Step `json:"setup,omitempty"`
	Verify           []string         `json:"verify,omitempty"`
	InstructionFiles []string         `json:"instruction_files,omitempty"`
	Release          *ReleaseConfig   `json:"release,omitempty"`
	AllowUnverified  *bool            `json:"allow_unverified,omitempty"`
	RepairMode       string           `json:"repair_mode,omitempty"`
}

// prepareJob reads the job definition, applies it to cfg, and runs the job's
// setup steps in a clean worktree at head. It is safe to call on every run:
// setup is cached by the definition in the tools directory.
//
// Branch health and release run in separate loops, so both can prepare the same
// checkout. Serialize them: they share one setup worktree and the process
// environment the setup steps export.
var prepareJobMu sync.Mutex

func prepareJob(ctx context.Context, cfg *Config, head string, log *slog.Logger) error {
	prepareJobMu.Lock()
	defer prepareJobMu.Unlock()
	path := cfg.jobPath
	if path == "" {
		path = cfg.Job
	}
	if path == "" && len(cfg.Setup) == 0 {
		return nil
	}
	clone := checkout{config: *cfg}
	if err := clone.open(ctx); err != nil {
		return fmt.Errorf("prepare checkout: %w", err)
	}
	if path != "" {
		job, err := readJob(ctx, clone, head, path)
		if err != nil {
			return err
		}
		cfg.applyJob(job)
		cfg.jobPath = path
		cfg.Job = ""
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("job definition %s: %w", path, err)
		}
	}
	if len(cfg.Setup) == 0 {
		return nil
	}
	report := observe(ctx)
	report(Progress{Phase: "setting up", Task: "Running job setup"})
	// The setup steps run in their own job checkout. It is reused so a custom
	// step can leave a cache behind; tracked files are reset to this head and
	// untracked files are kept.
	if !SHA(head) {
		return errors.New("invalid setup revision")
	}
	work, err := workspaceManager(*cfg).Acquire(ctx, workspace.Setup, "cache", head, workspace.Options{Reuse: true, KeepUntracked: true})
	if err != nil {
		return fmt.Errorf("prepare setup workspace: %w", err)
	}
	env, err := toolchain.RunSetup(ctx, cfg.Setup, work.Dir, filepath.Join(cfg.StateDirectory, "tools"), log)
	if err != nil {
		return fmt.Errorf("job setup: %w", err)
	}
	for key, value := range env {
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("apply job setup %s: %w", key, err)
		}
	}
	return nil
}

func readJob(ctx context.Context, clone checkout, head, path string) (Job, error) {
	var data []byte
	if filepath.IsAbs(path) {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return Job{}, fmt.Errorf("read job definition %s: %w", path, err)
		}
	} else {
		if !filepath.IsLocal(path) {
			return Job{}, fmt.Errorf("job path must be local or absolute: %s", path)
		}
		text, err := clone.git(ctx, "show", head+":"+path)
		if err != nil {
			return Job{}, fmt.Errorf("read job definition %s at %s: %w", path, short(head), err)
		}
		data = []byte(text)
	}
	return decodeJob(data)
}

func decodeJob(data []byte) (Job, error) {
	var job Job
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&job); err != nil {
		return Job{}, fmt.Errorf("parse job definition: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Job{}, errors.New("job definition must be one object")
	}
	return job, nil
}

func (c *Config) applyJob(job Job) {
	c.Setup = job.Setup
	if job.Verify != nil {
		c.Verify = job.Verify
	}
	if job.InstructionFiles != nil {
		c.InstructionFiles = job.InstructionFiles
	}
	if job.Release != nil {
		c.Release = job.Release
	}
	if job.AllowUnverified != nil {
		c.AllowUnverified = *job.AllowUnverified
	}
	if job.RepairMode != "" {
		c.RepairMode = job.RepairMode
	}
}
