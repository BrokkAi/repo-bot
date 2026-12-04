package repobot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BrokkAi/repo-bot/internal/releasebot"
)

// Status is the read-only snapshot served by the optional dashboard.
type Status struct {
	Repo        string          `json:"repo"`
	Branch      string          `json:"branch"`
	Job         string          `json:"job,omitempty"`
	Head        string          `json:"head,omitempty"`
	Health      string          `json:"health,omitempty"`
	Failing     []string        `json:"failing,omitempty"`
	Attempts    int             `json:"attempts,omitempty"`
	Pushed      string          `json:"pushed,omitempty"`
	Detail      string          `json:"detail,omitempty"`
	ObservedAt  time.Time       `json:"observed_at,omitempty"`
	Live        *LiveStatus     `json:"live,omitempty"`
	Release     *ReleaseStatus  `json:"release,omitempty"`
	History     []StatusHistory `json:"history,omitempty"`
	GeneratedAt time.Time       `json:"generated_at"`
}

// LiveStatus is the phase the current watch run is in. It is process-local and
// disappears when the watch stops.
type LiveStatus struct {
	Phase  string    `json:"phase,omitempty"`
	Task   string    `json:"task,omitempty"`
	Commit string    `json:"commit,omitempty"`
	WakeAt time.Time `json:"wake_at,omitempty"`
}

// ReleaseStatus summarizes the release duty's durable state.
type ReleaseStatus struct {
	Enabled    bool      `json:"enabled"`
	Status     string    `json:"status"`
	Tag        string    `json:"tag,omitempty"`
	Commit     string    `json:"commit,omitempty"`
	URL        string    `json:"url,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	Tries      int       `json:"tries,omitempty"`
	ReleasedAt time.Time `json:"released_at,omitempty"`
}

// StatusHistory is one saved observation, newest first in Status.History.
type StatusHistory struct {
	At       time.Time `json:"at"`
	Head     string    `json:"head,omitempty"`
	Health   string    `json:"health,omitempty"`
	Failing  []string  `json:"failing,omitempty"`
	Attempts int       `json:"attempts,omitempty"`
	Pushed   string    `json:"pushed,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	Error    string    `json:"error,omitempty"`
}

var liveState struct {
	sync.Mutex
	value *LiveStatus
}

func setLiveStatus(progress Progress) {
	liveState.Lock()
	defer liveState.Unlock()
	liveState.value = &LiveStatus{
		Phase: progress.Phase, Task: progress.Task, Commit: progress.Commit, WakeAt: progress.WakeAt,
	}
}

func clearLiveStatus() {
	liveState.Lock()
	defer liveState.Unlock()
	liveState.value = nil
}

func currentLiveStatus() *LiveStatus {
	liveState.Lock()
	defer liveState.Unlock()
	if liveState.value == nil {
		return nil
	}
	copy := *liveState.value
	return &copy
}

// StatusSnapshot reads the durable observation, the repository job definition
// and the release state for the dashboard. It never writes any of them.
func StatusSnapshot(ctx context.Context, cfg Config) (Status, error) {
	status := Status{
		Repo:        cfg.GitHubRepo(),
		Branch:      cfg.Branch,
		Job:         cfg.Job,
		GeneratedAt: time.Now().UTC(),
		Live:        currentLiveStatus(),
	}
	if status.Job == "" {
		status.Job = cfg.jobPath
	}
	state, err := ReadState(cfg)
	if err != nil {
		return Status{}, err
	}
	if state != nil {
		status.Head, status.Attempts, status.Pushed = state.Head, state.Attempts, state.Pushed
		status.Detail = state.Failure
		if state.Updated.After(status.ObservedAt) {
			status.ObservedAt = state.Updated
		}
		if len(state.History) > 0 {
			latest := state.History[len(state.History)-1]
			// State.Head is the revision an attempt used, not the branch head.
			// Once there is an observation, its head is the current picture,
			// even when it is empty because the observation failed before it
			// could read one.
			status.Head = latest.Head
			status.Health = latest.Health
			status.Failing = latest.Failing
			if latest.Pushed != "" {
				status.Pushed = latest.Pushed
			}
			if latest.Detail != "" {
				status.Detail = latest.Detail
			}
			if latest.Attempts > 0 {
				status.Attempts = latest.Attempts
			}
			if latest.Error != "" {
				status.Health = "error"
				status.Detail = latest.Error
			}
			status.ObservedAt = latest.At
		}
		for index := len(state.History) - 1; index >= 0 && len(status.History) < 20; index-- {
			item := state.History[index]
			health := item.Health
			detail := item.Detail
			if item.Error != "" {
				health = "error"
				detail = item.Error
			}
			status.History = append(status.History, StatusHistory{
				At: item.At, Head: item.Head, Health: health, Failing: item.Failing,
				Attempts: item.Attempts, Pushed: item.Pushed, Detail: detail, Error: item.Error,
			})
		}
	}
	status.Release = releaseStatusFor(ctx, cfg, status.Head)
	return status, nil
}

func releaseStatusFor(ctx context.Context, cfg Config, head string) *ReleaseStatus {
	cfg = statusConfig(ctx, cfg, head)
	if cfg.Release == nil || !cfg.Release.Enabled {
		return &ReleaseStatus{Enabled: false, Status: "disabled"}
	}
	rc, ok := releaseConfig(cfg)
	if !ok {
		return &ReleaseStatus{Enabled: false, Status: "disabled"}
	}
	state, err := releasebot.ReadState(rc)
	if err != nil {
		return &ReleaseStatus{Enabled: true, Status: "unknown", Detail: err.Error()}
	}
	status := &ReleaseStatus{Enabled: true, Status: "waiting"}
	if state == nil {
		return status
	}
	status.ReleasedAt = state.ReleasedAt
	if state.Job != nil {
		status.Status = "pending"
		status.Tries = state.Job.Tries
		status.Detail = firstNonEmpty(state.Job.SetupFailure, state.Job.Failure, state.Job.Interruption, state.Job.Phase)
		if state.Job.Plan != nil {
			status.Tag, status.Commit = state.Job.Plan.Tag, state.Job.Plan.Commit
		} else if state.Job.Candidate != nil {
			status.Tag, status.Commit, status.URL = state.Job.Candidate.Tag, state.Job.Candidate.Commit, state.Job.Candidate.URL
		}
		return status
	}
	if state.LastResult != nil {
		status.Status = state.LastResult.Status
		status.Tag, status.Commit = state.LastResult.Tag, state.LastResult.Commit
		status.URL, status.Detail = state.LastResult.URL, state.LastResult.Detail
	}
	return status
}

// statusConfig applies the repository job definition so the dashboard shows
// the release settings the repository actually runs with, not just whatever
// the deployment config happens to carry.
func statusConfig(ctx context.Context, cfg Config, head string) Config {
	path := cfg.Job
	if path == "" {
		path = cfg.jobPath
	}
	if path == "" {
		return cfg
	}
	job, err := readStatusJob(ctx, cfg, head, path)
	if err != nil {
		return cfg
	}
	merged := cfg
	merged.applyJob(job)
	merged.Job = ""
	return merged
}

func readStatusJob(ctx context.Context, cfg Config, head, path string) (Job, error) {
	if filepath.IsAbs(path) {
		data, err := os.ReadFile(path)
		if err != nil {
			return Job{}, err
		}
		return decodeJob(data)
	}
	if head == "" {
		return Job{}, errors.New("no observed head to read the job definition from")
	}
	clone := checkout{config: cfg}
	text, err := clone.git(ctx, "show", head+":"+path)
	if err != nil {
		return Job{}, err
	}
	return decodeJob([]byte(text))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
