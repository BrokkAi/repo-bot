package releasebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/osrun"
)

type github struct {
	config  Config
	request func(context.Context, string, string) (string, error)
	mutate  func(context.Context, string, string, map[string]string) (string, error)
	jobLog  func(context.Context, int64, int64) (string, error)
}

func (g github) api(ctx context.Context, endpoint, projection string) (string, error) {
	if g.request != nil {
		return g.request(ctx, endpoint, projection)
	}
	args := []string{"gh", "api", "--hostname", g.config.GitHub.Host, "-H", "Accept: application/vnd.github+json", endpoint}
	if projection != "" {
		args = append(args, "--jq", projection)
	}
	return osrun.Run(ctx, g.config.Directory, map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}, args...)
}

func (g github) apiMutate(ctx context.Context, method, endpoint string, body map[string]string) (string, error) {
	if g.mutate != nil {
		return g.mutate(ctx, method, endpoint, body)
	}
	args := []string{"gh", "api", "--hostname", g.config.GitHub.Host, "--method", method, "-H", "Accept: application/vnd.github+json", endpoint}
	if len(body) > 0 {
		keys := make([]string, 0, len(body))
		for k := range body {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "-f", k+"="+body[k])
		}
	}
	return osrun.Run(ctx, g.config.Directory, map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}, args...)
}

func (g github) path() string { return "repos/" + g.config.GitHubRepo() }

type workflowJob struct {
	ID          int64  `json:"id"`
	RunID       int64  `json:"run_id"`
	RunAttempt  int    `json:"run_attempt"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	URL         string `json:"html_url"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at"`
}

func (g github) listRuns(ctx context.Context, sha string) ([]workflowRun, error) {
	var runs []workflowRun
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/actions/runs?head_sha=%s&per_page=100&page=%d", g.path(), url.QueryEscape(sha), page)
		text, err := g.api(ctx, endpoint, `{total_count,workflow_runs:[.workflow_runs[]|{id,workflow_id,run_attempt,head_sha,head_branch,name,path,event,status,conclusion,html_url}]}`)
		if err != nil {
			return nil, err
		}
		var batch struct {
			Count int           `json:"total_count"`
			Runs  []workflowRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal([]byte(text), &batch); err != nil {
			return nil, err
		}
		runs = append(runs, batch.Runs...)
		if len(batch.Runs) < 100 {
			break
		}
		if page >= 10 {
			return nil, errors.New("Actions query reached GitHub's 1000-result limit; cannot verify complete history")
		}
	}
	return runs, nil
}

func (g github) listJobs(ctx context.Context, runID int64) ([]workflowJob, error) {
	var jobs []workflowJob
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/actions/runs/%d/jobs?filter=latest&per_page=100&page=%d", g.path(), runID, page)
		text, err := g.api(ctx, endpoint, `{total_count,jobs:[.jobs[]|{id,run_id,run_attempt,name,status,conclusion,html_url,started_at,completed_at}]}`)
		if err != nil {
			return nil, err
		}
		var batch struct {
			Count int           `json:"total_count"`
			Jobs  []workflowJob `json:"jobs"`
		}
		if err := json.Unmarshal([]byte(text), &batch); err != nil {
			return nil, err
		}
		jobs = append(jobs, batch.Jobs...)
		if len(batch.Jobs) < 100 {
			break
		}
		if page >= 10 {
			break
		}
	}
	return jobs, nil
}

// rerunFailedJobs tells GitHub Actions to re-execute ONLY the failed jobs (and
// their downstream dependents) of runID, leaving all passing jobs and their
// uploaded artifacts completely untouched.
func (g github) rerunFailedJobs(ctx context.Context, runID int64) error {
	_, err := g.apiMutate(ctx, "POST", fmt.Sprintf("%s/actions/runs/%d/rerun-failed-jobs", g.path(), runID), nil)
	return err
}

// dispatchWorkflow triggers a workflow_dispatch run on ref with optional inputs.
func (g github) dispatchWorkflow(ctx context.Context, workflow, ref string, inputs map[string]string) error {
	if g.mutate != nil {
		body := map[string]string{"ref": ref}
		for k, v := range inputs {
			body["inputs["+k+"]"] = v
		}
		_, err := g.mutate(ctx, "POST", fmt.Sprintf("%s/actions/workflows/%s/dispatches", g.path(), url.PathEscape(workflow)), body)
		return err
	}
	args := []string{"gh", "workflow", "run", workflow, "--repo", g.config.GitHubRepo(), "--ref", ref}
	if len(inputs) > 0 {
		keys := make([]string, 0, len(inputs))
		for k := range inputs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "-f", k+"="+inputs[k])
		}
	}
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}
	if g.config.GitHub.Host != "" {
		env["GH_HOST"] = g.config.GitHub.Host
	}
	_, err := osrun.Run(ctx, g.config.Directory, env, args...)
	return err
}

func (g github) failedJobLog(ctx context.Context, runID, jobID int64) (string, error) {
	if g.jobLog != nil {
		return g.jobLog(ctx, runID, jobID)
	}
	args := []string{"gh", "run", "view", fmt.Sprintf("%d", runID), "--repo", g.config.GitHubRepo(), "--log-failed"}
	if jobID > 0 {
		args = append(args, "--job", fmt.Sprintf("%d", jobID))
	}
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}
	if g.config.GitHub.Host != "" {
		env["GH_HOST"] = g.config.GitHub.Host
	}
	return osrun.Run(ctx, g.config.Directory, env, args...)
}

// publishDraftRelease undrafts an existing GitHub release for tag.
func (g github) publishDraftRelease(ctx context.Context, releaseID int64) error {
	if g.mutate != nil {
		_, err := g.mutate(ctx, "PATCH", fmt.Sprintf("%s/releases/%d", g.path(), releaseID), map[string]string{"draft": "false"})
		return err
	}
	args := []string{"gh", "api", "--hostname", g.config.GitHub.Host, "--method", "PATCH",
		"-H", "Accept: application/vnd.github+json",
		fmt.Sprintf("%s/releases/%d", g.path(), releaseID),
		"-F", "draft=false"}
	_, err := osrun.Run(ctx, g.config.Directory, map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}, args...)
	return err
}

// ensureMergeBackPR finds an existing open PR or creates one from headBranch to
// baseBranch so the version bump and shared release fixes always return to the
// default branch.
func (g github) ensureMergeBackPR(ctx context.Context, headBranch, baseBranch, title, body string) (string, error) {
	if g.mutate != nil {
		return g.mutate(ctx, "POST", g.path()+"/pulls", map[string]string{
			"head":  headBranch,
			"base":  baseBranch,
			"title": title,
			"body":  body,
		})
	}
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_PAGER": "cat"}
	if g.config.GitHub.Host != "" {
		env["GH_HOST"] = g.config.GitHub.Host
	}
	existing, err := osrun.Run(ctx, g.config.Directory, env,
		"gh", "pr", "list", "--repo", g.config.GitHubRepo(), "--head", headBranch, "--base", baseBranch, "--state", "open", "--json", "url", "--jq", ".[0].url")
	if err == nil {
		if u := strings.TrimSpace(existing); strings.HasPrefix(u, "https://") {
			return u, nil
		}
	}
	out, err := osrun.Run(ctx, g.config.Directory, env,
		"gh", "pr", "create", "--repo", g.config.GitHubRepo(), "--head", headBranch, "--base", baseBranch, "--title", title, "--body", body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

type workflowRun struct {
	ID         int64  `json:"id"`
	Workflow   int64  `json:"workflow_id"`
	Attempt    int    `json:"run_attempt"`
	SHA        string `json:"head_sha"`
	Ref        string `json:"head_branch"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
}
type waiting struct{ reason string }

func (w *waiting) Error() string { return w.reason }

func workflowMatchesRequired(run workflowRun, requiredSet map[string]bool) bool {
	if len(requiredSet) == 0 {
		return true
	}
	return requiredSet[run.Name] || requiredSet[run.Path] || requiredSet[filepath.Base(run.Path)]
}

func evaluateRuns(runs []workflowRun, sha string, required []string) error {
	return evaluateRunsForTag(runs, sha, "", required)
}

type runEvaluation struct {
	Selected   []workflowRun
	FailedRuns []workflowRun
	Pending    []string
	Failed     []string
}

func evaluateRunsDetailed(runs []workflowRun, sha, tag string, required []string) runEvaluation {
	requiredSet := make(map[string]bool, len(required))
	for _, name := range required {
		if strings.TrimSpace(name) != "" {
			requiredSet[name] = true
		}
	}
	selectedMap := make(map[string]workflowRun)
	hasTagRun := make(map[int64]bool)
	for _, run := range runs {
		if run.SHA != sha {
			continue
		}
		if !workflowMatchesRequired(run, requiredSet) {
			continue
		}
		if tag != "" && (run.Ref == tag || run.Event == "release") {
			hasTagRun[run.Workflow] = true
		}
		key := fmt.Sprintf("%d:%s:%s", run.Workflow, run.Event, run.Ref)
		previous := selectedMap[key]
		if run.ID > previous.ID || (run.ID == previous.ID && run.Attempt > previous.Attempt) {
			selectedMap[key] = run
		}
	}
	var out runEvaluation
	if len(selectedMap) == 0 {
		if len(required) > 0 {
			for _, name := range required {
				out.Pending = append(out.Pending, "missing required workflow "+name)
			}
			sort.Strings(out.Pending)
		} else {
			out.Pending = []string{"no Actions runs exist for " + sha}
		}
		return out
	}
	found := make(map[string]bool)
	for _, run := range selectedMap {
		if tag != "" && hasTagRun[run.Workflow] && run.Ref != tag && run.Event != "release" {
			continue
		}
		out.Selected = append(out.Selected, run)
		found[run.Name] = true
		found[run.Path] = true
		found[filepath.Base(run.Path)] = true
		label := fmt.Sprintf("%s run %d (%s, %s) %s", run.Name, run.ID, run.Event, run.Ref, run.URL)
		if run.Status != "completed" {
			out.Pending = append(out.Pending, label+": "+run.Status)
		} else if run.Conclusion != "success" {
			out.Failed = append(out.Failed, label+": "+run.Conclusion)
			out.FailedRuns = append(out.FailedRuns, run)
		}
	}
	sort.Slice(out.Selected, func(i, j int) bool { return out.Selected[i].ID < out.Selected[j].ID })
	sort.Slice(out.FailedRuns, func(i, j int) bool { return out.FailedRuns[i].ID < out.FailedRuns[j].ID })
	for _, name := range required {
		if !found[name] {
			out.Pending = append(out.Pending, "missing required workflow "+name)
		}
	}
	sort.Strings(out.Failed)
	sort.Strings(out.Pending)
	return out
}

func evaluateRunsForTag(runs []workflowRun, sha, tag string, required []string) error {
	ev := evaluateRunsDetailed(runs, sha, tag, required)
	if len(ev.Failed) > 0 {
		return fmt.Errorf("GitHub Actions failed:\n%s\nUse gh run view RUN_ID --log-failed to diagnose", strings.Join(ev.Failed, "\n"))
	}
	if len(ev.Pending) > 0 {
		return &waiting{strings.Join(ev.Pending, "\n")}
	}
	return nil
}

func selectFailedJobs(jobs []workflowJob) (failed, passed []workflowJob) {
	for _, job := range jobs {
		if job.Status != "completed" {
			continue
		}
		switch job.Conclusion {
		case "success", "skipped", "neutral":
			passed = append(passed, job)
		default:
			failed = append(failed, job)
		}
	}
	return failed, passed
}

func isTransientJobConclusion(conclusion string) bool {
	switch conclusion {
	case "timed_out", "startup_failure", "stale", "cancelled":
		return true
	}
	return false
}

func jobRecordsFromWorkflow(run workflowRun, jobs []workflowJob, rerunCount int) []WorkflowJobRecord {
	records := make([]WorkflowJobRecord, 0, len(jobs))
	for _, job := range jobs {
		rec := WorkflowJobRecord{
			RunID:      run.ID,
			JobID:      job.ID,
			Workflow:   run.Name,
			Name:       job.Name,
			Status:     job.Status,
			Conclusion: job.Conclusion,
			Reruns:     rerunCount,
		}
		if t, err := time.Parse(time.RFC3339, job.StartedAt); err == nil {
			rec.Started = t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, job.CompletedAt); err == nil {
			rec.Ended = t.UTC()
		}
		records = append(records, rec)
	}
	return records
}

// rerunDecider attempts to rerun only the failed jobs of a failing workflow
// run. It returns triggered=true when a rerun was initiated (so verification
// should continue polling), or triggered=false when the rerun budget is spent
// or the failure is not rerunnable.
type rerunDecider func(ctx context.Context, run workflowRun, failedJobs []workflowJob) (triggered bool, err error)

// jobsObserver receives snapshots of the active workflow runs' jobs for live
// dashboard reporting.
type jobsObserver func(records []WorkflowJobRecord)

func (g github) check(ctx context.Context, r Result) error {
	return g.checkWithHooks(ctx, r, nil, nil)
}

func (g github) checkWithHooks(ctx context.Context, r Result, onJobs jobsObserver, tryRerun rerunDecider) error {
	runs, err := g.listRuns(ctx, r.Commit)
	if err != nil {
		return err
	}
	ev := evaluateRunsDetailed(runs, r.Commit, r.Tag, g.config.GitHub.Workflows)
	if onJobs != nil && len(ev.Selected) > 0 {
		var snapshot []WorkflowJobRecord
		for _, run := range ev.Selected {
			if jobs, jErr := g.listJobs(ctx, run.ID); jErr == nil {
				snapshot = append(snapshot, jobRecordsFromWorkflow(run, jobs, max(0, run.Attempt-1))...)
			}
		}
		if len(snapshot) > 0 {
			onJobs(snapshot)
		}
	}
	if len(ev.FailedRuns) > 0 {
		if tryRerun != nil {
			reranAny := false
			for _, run := range ev.FailedRuns {
				jobs, jErr := g.listJobs(ctx, run.ID)
				if jErr != nil || len(jobs) == 0 {
					continue
				}
				failedJobs, _ := selectFailedJobs(jobs)
				if len(failedJobs) == 0 {
					continue
				}
				triggered, rErr := tryRerun(ctx, run, failedJobs)
				if rErr != nil {
					return rErr
				}
				if triggered {
					reranAny = true
				}
			}
			if reranAny {
				return &waiting{"reran failed workflow jobs; waiting for completion"}
			}
		}
		// Include failed job names when available so downstream repair sessions
		// immediately know which exact jobs broke without re-querying.
		var jobDetails []string
		for _, run := range ev.FailedRuns {
			if jobs, jErr := g.listJobs(ctx, run.ID); jErr == nil {
				failedJobs, _ := selectFailedJobs(jobs)
				for _, fj := range failedJobs {
					jobDetails = append(jobDetails, fmt.Sprintf("  - %s (job %d, %s): %s", fj.Name, fj.ID, fj.Conclusion, fj.URL))
				}
			}
		}
		msg := fmt.Sprintf("GitHub Actions failed:\n%s", strings.Join(ev.Failed, "\n"))
		if len(jobDetails) > 0 {
			msg += "\nFailed jobs:\n" + strings.Join(jobDetails, "\n")
		}
		msg += "\nUse gh run view RUN_ID --log-failed to diagnose"
		return errors.New(msg)
	}
	if len(ev.Pending) > 0 {
		return &waiting{strings.Join(ev.Pending, "\n")}
	}
	text, err := g.api(ctx, g.path()+"/releases/tags/"+url.PathEscape(r.Tag), "{id,tag_name,draft,published_at}")
	if err != nil {
		return err
	}
	var release struct {
		ID        int64  `json:"id"`
		Tag       string `json:"tag_name"`
		Draft     bool   `json:"draft"`
		Published string `json:"published_at"`
	}
	if err := json.Unmarshal([]byte(text), &release); err != nil {
		return err
	}
	if release.ID == 0 || release.Tag != r.Tag || release.Draft || release.Published == "" {
		return errors.New("GitHub release must be published, non-draft, and match the tag")
	}
	var names []string
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/releases/%d/assets?per_page=100&page=%d", g.path(), release.ID, page)
		text, err := g.api(ctx, endpoint, `[.[]|{name,state,size}]`)
		if err != nil {
			return err
		}
		var assets []struct {
			Name, State string
			Size        int64
		}
		if err := json.Unmarshal([]byte(text), &assets); err != nil {
			return err
		}
		for _, asset := range assets {
			if asset.State != "uploaded" || asset.Size <= 0 {
				return fmt.Errorf("incomplete release asset %q", asset.Name)
			}
			names = append(names, asset.Name)
		}
		if len(assets) < 100 {
			break
		}
		if page >= 100 {
			return errors.New("too many assets to verify")
		}
	}
	for _, pattern := range g.config.GitHub.Assets {
		present := false
		for _, name := range names {
			match, _ := filepath.Match(pattern, name)
			present = present || match
		}
		if !present {
			return fmt.Errorf("missing release asset matching %q", pattern)
		}
	}
	return nil
}
func (g github) verify(ctx context.Context, r Result) error {
	return g.verifyWithHooks(ctx, r, nil, nil)
}

func (g github) verifyWithHooks(ctx context.Context, r Result, onJobs jobsObserver, tryRerun rerunDecider) error {
	for {
		err := g.checkWithHooks(ctx, r, onJobs, tryRerun)
		var pending *waiting
		if !errors.As(err, &pending) {
			return err
		}
		timer := time.NewTimer(min(30*time.Second, time.Duration(g.config.Poll)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%s: %w", err, ctx.Err())
		case <-timer.C:
		}
	}
}

type publishedRelease struct {
	Tag       string    `json:"tag_name"`
	Published time.Time `json:"published_at"`
}

func (g github) releases(ctx context.Context) ([]publishedRelease, error) {
	var releases []publishedRelease
	for page := 1; ; page++ {
		text, err := g.api(ctx, fmt.Sprintf("%s/releases?per_page=100&page=%d", g.path(), page), `{count:length,releases:[.[]|select(.draft==false)|{tag_name,published_at}]}`)
		if err != nil {
			return nil, err
		}
		var batch struct {
			Count    int                `json:"count"`
			Releases []publishedRelease `json:"releases"`
		}
		if err := json.Unmarshal([]byte(text), &batch); err != nil {
			return nil, err
		}
		releases = append(releases, batch.Releases...)
		if batch.Count < 100 {
			break
		}
		if page >= 100 {
			return nil, errors.New("too many releases; set initial_ref explicitly")
		}
	}
	sort.Slice(releases, func(i, j int) bool { return releases[i].Published.After(releases[j].Published) })
	return releases, nil
}
