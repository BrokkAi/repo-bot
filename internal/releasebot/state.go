package releasebot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/BrokkAi/repo-bot/internal/durable"
	"github.com/BrokkAi/repo-bot/internal/filelock"
)

type Result struct {
	Status string           `json:"status"`
	Tag    string           `json:"tag"`
	Commit string           `json:"commit"`
	URL    string           `json:"url,omitempty"`
	Detail string           `json:"detail,omitempty"`
	Plan   *PublicationPlan `json:"plan,omitempty"`
}

// PhaseRecord is one phase of a release attempt. The dashboard uses these for
// per-step progress and duration.
type PhaseRecord struct {
	Phase   string    `json:"phase"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitempty"`
	Outcome string    `json:"outcome,omitempty"`
}

// CheckRecord is one publishability check of the current attempt.
type CheckRecord struct {
	Destination string    `json:"destination"`
	Kind        string    `json:"kind"`
	Started     time.Time `json:"started"`
	Ended       time.Time `json:"ended,omitempty"`
	Failed      bool      `json:"failed,omitempty"`
	Cached      bool      `json:"cached,omitempty"`
}

// WorkflowJobRecord captures the live state of one GitHub Actions job for the
// active release workflow run. Persisted so the dashboard shows per-job
// progress and restarts know which jobs passed, failed, or were retried.
type WorkflowJobRecord struct {
	RunID      int64     `json:"run_id"`
	JobID      int64     `json:"job_id,omitempty"`
	Workflow   string    `json:"workflow,omitempty"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion,omitempty"`
	Started    time.Time `json:"started,omitempty"`
	Ended      time.Time `json:"ended,omitempty"`
	Reruns     int       `json:"reruns,omitempty"`
}

type Job struct {
	Target       string        `json:"target"`
	WorkBranch   string        `json:"work_branch,omitempty"`
	Started      time.Time     `json:"started"`
	PhaseStarted time.Time     `json:"phase_started,omitempty"`
	Phases       []PhaseRecord `json:"phases,omitempty"`
	Checks       []CheckRecord `json:"checks,omitempty"`
	// AttemptStarted is when the current agent attempt began. It is cleared
	// when the attempt ends. Started above is the job's age and deliberately
	// survives restarts, because it bounds JobMaxAge.
	AttemptStarted   time.Time        `json:"attempt_started,omitempty"`
	Tries            int              `json:"tries"`
	RetryAt          time.Time        `json:"retry_at"`
	Failure          string           `json:"failure,omitempty"`
	SetupFailure     string           `json:"setup_failure,omitempty"`
	Interruption     string           `json:"interruption,omitempty"`
	Candidate        *Result          `json:"candidate,omitempty"`
	Phase            string           `json:"phase"`
	Plan             *PublicationPlan `json:"plan,omitempty"`
	BuildChecks      map[string]bool  `json:"build_checks,omitempty"`
	ValidatedAt      time.Time        `json:"validated_at,omitempty"`
	NeedsPreparation bool             `json:"needs_preparation,omitempty"`
	// JobReruns bounds automatic rerun-failed-jobs calls across restarts.
	// Entries are recorded durably BEFORE triggering a GitHub Actions rerun.
	JobReruns    map[string]int      `json:"job_reruns,omitempty"`
	WorkflowJobs []WorkflowJobRecord `json:"workflow_jobs,omitempty"`
	ActiveRunID  int64               `json:"active_run_id,omitempty"`
	// LastFullSHA is the commit on WorkBranch where the full release matrix
	// last ran, and PassingJobs records which jobs passed on that commit.
	LastFullSHA string            `json:"last_full_sha,omitempty"`
	PassingJobs map[string]string `json:"passing_jobs,omitempty"`
	// BrokenJobs lists the specific failing job names being targeted for
	// surgical repair and selective re-verification.
	BrokenJobs  []string `json:"broken_jobs,omitempty"`
	MergeBackPR string   `json:"merge_back_pr,omitempty"`
}
type State struct {
	History        []VerifiedReceipt `json:"history,omitempty"`
	Format         int               `json:"format"`
	Remote         string            `json:"remote"`
	Branch         string            `json:"branch"`
	Directory      string            `json:"directory"`
	Released       string            `json:"released"`
	ReleasedAt     time.Time         `json:"released_at"`
	Observed       string            `json:"observed"`
	ObservedRemote string            `json:"observed_remote,omitempty"`
	ChangedAt      time.Time         `json:"changed_at"`
	Job            *Job              `json:"job,omitempty"`
	LastResult     *Result           `json:"last_result,omitempty"`
	Triage         *TriageRecord     `json:"triage,omitempty"`
}

func ReadState(cfg Config) (*State, error) {
	data, err := os.ReadFile(filepath.Join(cfg.StateDirectory, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("invalid state, refusing to guess publication status: %w", err)
	}
	// The checkout path is deliberately not part of the identity. Job
	// checkouts are ephemeral and may be recreated under a different path; the
	// durable identity is the repository and branch, and the job is described
	// by the state itself.
	if s.Format != 1 || s.Remote != cfg.Remote || s.Branch != cfg.Branch {
		return nil, errors.New("state version or repository identity does not match this configuration")
	}
	return &s, nil
}
func writeState(cfg Config, state *State) error {
	// Record the workspace in use now; it is informational, not identity.
	state.Directory = cfg.Directory
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(cfg.StateDirectory, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(cfg.StateDirectory, "state.json")); err != nil {
		return err
	}
	return durable.SyncDir(cfg.StateDirectory)
}
func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.TryLock(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another process holds %s: %w", path, err)
	}
	return func() { _ = filelock.Unlock(f); _ = f.Close() }, nil
}
func lockConfig(cfg Config) (func(), error) {
	stateUnlock, err := lockFile(filepath.Join(cfg.StateDirectory, "daemon.lock"))
	if err != nil {
		return nil, err
	}
	checkoutUnlock, err := lockFile(cfg.Directory + ".release-bot.lock")
	if err != nil {
		stateUnlock()
		return nil, err
	}
	return func() { checkoutUnlock(); stateUnlock() }, nil
}
func Retry(cfg Config) error {
	unlock, err := lockConfig(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := ReadState(cfg)
	if err != nil {
		return err
	}
	if s == nil || s.Job == nil {
		return errors.New("no pending release")
	}
	s.Job.Tries = 0
	s.Job.RetryAt = time.Time{}
	return writeState(cfg, s)
}

// RetryForRepair clears the attempt budget and requires a fresh preparation.
// A repair publishes a new commit, so the saved plan (and any build checks tied
// to it) is stale: resuming publication of the old plan would ignore the repair.
// The plan and candidate are kept as recovery context for the preparation
// session, which may still reconcile an earlier partial publication.
func RetryForRepair(cfg Config) error {
	unlock, err := lockConfig(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := ReadState(cfg)
	if err != nil {
		return err
	}
	if s == nil || s.Job == nil {
		return errors.New("no pending release")
	}
	s.Job.Tries = 0
	s.Job.RetryAt = time.Time{}
	s.Job.Phase = "preflight"
	s.Job.NeedsPreparation = true
	s.Job.BuildChecks = nil
	s.Job.ValidatedAt = time.Time{}
	s.Job.Interruption = ""
	s.Job.ActiveRunID = 0
	s.Job.WorkflowJobs = nil
	return writeState(cfg, s)
}
