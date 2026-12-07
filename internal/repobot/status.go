package repobot

import (
	"context"
	"errors"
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
// disappears when the watch stops. Since is when this phase and task began, so
// a client can show how long an otherwise quiet step has been running.
type LiveStatus struct {
	Phase  string    `json:"phase,omitempty"`
	Task   string    `json:"task,omitempty"`
	Commit string    `json:"commit,omitempty"`
	WakeAt time.Time `json:"wake_at,omitempty"`
	Since  time.Time `json:"since,omitempty"`
}

// ReleaseStatus summarizes the release duty's durable state.
type ReleaseStatus struct {
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"`
	Tag     string `json:"tag,omitempty"`
	// Target is the frozen commit the pending job releases. Commit is the
	// prepared publication commit while the job is pending, and the verified
	// commit after it succeeds.
	Target   string `json:"target,omitempty"`
	Commit   string `json:"commit,omitempty"`
	URL      string `json:"url,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Phase    string `json:"phase,omitempty"`
	Tries    int    `json:"tries,omitempty"`
	MaxTries int    `json:"max_tries,omitempty"`
	// Started is the age of the pending job; AttemptStarted is the current
	// attempt. A restart begins a new attempt but does not reset the job.
	Started        time.Time `json:"started,omitempty"`
	AttemptStarted time.Time `json:"attempt_started,omitempty"`
	RetryAt        time.Time `json:"retry_at,omitempty"`
	// Progress is the pending job's phases and publishability checks.
	Progress   *releasebot.ProgressReport `json:"progress,omitempty"`
	WorkBranch string                     `json:"work_branch,omitempty"`
	ReleasedAt time.Time                  `json:"released_at,omitempty"`
	// Output is the visible end of the newest release agent session, and
	// OutputUpdated is when that transcript last changed. Both disappear when
	// no release job is pending.
	Output        []ReleaseOutput `json:"output,omitempty"`
	OutputUpdated time.Time       `json:"output_updated,omitempty"`
}

// ReleaseOutput is one displayable item from the release agent's transcript.
// Kind is "message", "tool", "error" or "status".
type ReleaseOutput struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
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
	since := time.Now().UTC()
	// Repeated reports for the same phase are progress heartbeats, not a new
	// step; keeping the first timestamp makes the elapsed time meaningful.
	if current := liveState.value; current != nil && current.Phase == progress.Phase &&
		current.Task == progress.Task && !current.Since.IsZero() {
		since = current.Since
	}
	liveState.value = &LiveStatus{
		Phase: progress.Phase, Task: progress.Task, Commit: progress.Commit, WakeAt: progress.WakeAt,
		Since: since,
	}
	liveState.Unlock()
	notifyStatusChanged()
}

func clearLiveStatus() {
	liveState.Lock()
	liveState.value = nil
	liveState.Unlock()
	notifyStatusChanged()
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

// statusWatchers fans out change signals to the dashboard's stream handlers.
// Sends never block: a slow reader keeps one pending signal, which is enough
// because every event carries the whole snapshot.
var statusWatchers struct {
	sync.Mutex
	chans map[chan struct{}]struct{}
}

// StatusChanged returns a channel that receives a value whenever the durable
// status or the live phase may have changed. Signals coalesce while the reader
// is busy, so a reader must re-read the snapshot after every signal. Call the
// returned function to stop listening.
func StatusChanged() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	statusWatchers.Lock()
	if statusWatchers.chans == nil {
		statusWatchers.chans = make(map[chan struct{}]struct{})
	}
	statusWatchers.chans[ch] = struct{}{}
	statusWatchers.Unlock()
	return ch, func() {
		statusWatchers.Lock()
		delete(statusWatchers.chans, ch)
		statusWatchers.Unlock()
	}
}

func notifyStatusChanged() {
	statusWatchers.Lock()
	defer statusWatchers.Unlock()
	for ch := range statusWatchers.chans {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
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
	status := &ReleaseStatus{Enabled: true, Status: "waiting", MaxTries: rc.Attempts}
	if state == nil {
		return status
	}
	status.ReleasedAt = state.ReleasedAt
	if state.Job != nil {
		status.Status = "pending"
		status.Tries = state.Job.Tries
		// The engine reports a job that has spent its budget as blocked. Show
		// the same state instead of a pending badge that will never move.
		if status.Tries >= status.MaxTries && (state.Job.Failure != "" || state.Job.SetupFailure != "") {
			status.Status = "blocked"
		}
		status.Started = state.Job.Started
		status.AttemptStarted = state.Job.AttemptStarted
		status.Progress = state.ProgressReport()
		status.WorkBranch = state.Job.WorkBranch
		status.Phase = state.Job.Phase
		status.RetryAt = state.Job.RetryAt
		status.Target = state.Job.Target
		status.Detail = firstNonEmpty(state.Job.SetupFailure, state.Job.Failure, state.Job.Interruption)
		if state.Job.Plan != nil {
			status.Tag, status.Commit = state.Job.Plan.Tag, state.Job.Plan.Commit
		} else if state.Job.Candidate != nil {
			status.Tag, status.Commit, status.URL = state.Job.Candidate.Tag, state.Job.Candidate.Commit, state.Job.Candidate.URL
		}
		// The transcript is the release agent's actual output. Read it only
		// while a job is pending: once a release is verified the durable
		// receipt is the useful record, and the newest session may be an
		// unrelated triage.
		items, updated := releasebot.ReadOutput(rc, releasebot.DefaultOutputLimit)
		if len(items) > 0 {
			for _, item := range items {
				status.Output = append(status.Output, ReleaseOutput{Kind: item.Kind, Text: item.Text})
			}
			status.OutputUpdated = updated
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

// statusJobCache saves the job definition read from a revision. A file at a
// commit cannot change, and every dashboard snapshot would otherwise spawn a
// git process to read it again.
const statusJobCacheSize = 16

var statusJobCache struct {
	sync.Mutex
	entries map[string]Job
}

func readStatusJob(ctx context.Context, cfg Config, head, path string) (Job, error) {
	clone := checkout{config: cfg}
	// An absolute path belongs to the deployment, not to a revision, so it can
	// change without the head changing and is always read again.
	if filepath.IsAbs(path) {
		return readJob(ctx, clone, head, path)
	}
	if head == "" {
		return Job{}, errors.New("no observed head to read the job definition from")
	}
	key := cfg.Directory + "\x00" + cfg.Remote + "\x00" + head + "\x00" + path
	statusJobCache.Lock()
	job, ok := statusJobCache.entries[key]
	statusJobCache.Unlock()
	if ok {
		return job, nil
	}
	job, err := readJob(ctx, clone, head, path)
	if err != nil {
		return Job{}, err
	}
	statusJobCache.Lock()
	if statusJobCache.entries == nil || len(statusJobCache.entries) >= statusJobCacheSize {
		statusJobCache.entries = make(map[string]Job)
	}
	statusJobCache.entries[key] = job
	statusJobCache.Unlock()
	return job, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
