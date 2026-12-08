package repobot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/repo-bot/internal/osrun"
)

var sha = regexp.MustCompile(`^[0-9a-f]{40}$`)

// SHA reports a complete, lowercase Git object name. Abbreviations are never
// accepted: ancestry and inventory claims are made about exact revisions.
func SHA(value string) bool { return sha.MatchString(value) }

type githubClient struct{ config Config }

func (g githubClient) api(ctx context.Context, method, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	args := []string{"gh", "api", "--hostname", g.config.GitHub.Host, "--method", method, path}
	text, err := osrun.Run(ctx, "", nil, args...)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal([]byte(text), out)
}

func (g githubClient) path(suffix string) string { return "repos/" + g.config.GitHubRepo() + suffix }

// rerunFailedJobs asks GitHub Actions to rerun only the failed jobs of runID,
// preserving all passing jobs in that workflow run.
func (g githubClient) rerunFailedJobs(ctx context.Context, runID int64) error {
	if runID <= 0 {
		return errors.New("invalid workflow run id")
	}
	return g.api(ctx, "POST", g.path(fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", runID)), nil)
}

// graphql runs one query through the same gh credential the REST calls use.
// Variables go through gh's own JSON encoding, so a cursor containing spaces
// or punctuation needs no escaping here.
func (g githubClient) graphql(ctx context.Context, query string, variables map[string]string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	args := []string{"gh", "api", "--hostname", g.config.GitHub.Host, "graphql"}
	for key, value := range variables {
		args = append(args, "-f", key+"="+value)
	}
	// Keep the query last: the test double reads the final argument.
	args = append(args, "-f", "query="+query)
	text, err := osrun.Run(ctx, "", nil, args...)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal([]byte(text), out)
}

// historyNode is one commit of the covered branch with its combined check
// verdict. statusCheckRollup is the latest result per check, so a re-run that
// succeeded after an earlier failure reads as SUCCESS.
type historyNode struct {
	OID         string       `json:"oid"`
	CommittedAt string       `json:"committedDate"`
	Rollup      *checkRollup `json:"statusCheckRollup"`
}

// checkRollup is the combined verdict GitHub reports for one commit.
type checkRollup struct {
	State string `json:"state"`
}

// branchHistory reads one page of the branch's first-parent history, newest
// first, with each commit's check verdict in the same request.
func (g githubClient) branchHistory(ctx context.Context, branch, after string) ([]historyNode, string, bool, error) {
	owner, repo, ok := strings.Cut(g.config.GitHubRepo(), "/")
	if !ok || owner == "" || repo == "" {
		return nil, "", false, errors.New("github.repo must name owner/repository")
	}
	query := `query($owner: String!, $repo: String!, $branch: String!, $after: String) { repository(owner: $owner, name: $repo) { object(expression: $branch) { ... on Commit { history(first: 100, after: $after) { nodes { oid committedDate statusCheckRollup { state } } pageInfo { hasNextPage endCursor } } } } } }`
	variables := map[string]string{"owner": owner, "repo": repo, "branch": branch}
	if after != "" {
		variables["after"] = after
	}
	var result struct {
		Data struct {
			Repository struct {
				Object struct {
					History struct {
						Nodes    []historyNode `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"history"`
				} `json:"object"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := g.graphql(ctx, query, variables, &result); err != nil {
		return nil, "", false, err
	}
	history := result.Data.Repository.Object.History
	return history.Nodes, history.PageInfo.EndCursor, history.PageInfo.HasNextPage, nil
}

// readDefaultBranch records the repository's default branch and the branch this
// client covers. An explicitly configured branch wins; an empty one follows
// GitHub's default and must be usable.
func (g githubClient) readDefaultBranch(ctx context.Context, out *Inventory) error {
	var metadata struct {
		Branch string `json:"default_branch"`
	}
	if err := g.api(ctx, "GET", "repos/"+g.config.GitHubRepo(), &metadata); err != nil {
		return err
	}
	out.DefaultBranch = metadata.Branch
	out.Branch = g.config.Branch
	if out.Branch == "" {
		out.Branch = metadata.Branch
		if !validBranch(out.Branch) {
			return fmt.Errorf("GitHub reported an unusable default branch %q; configure a branch explicitly", out.Branch)
		}
	}
	return nil
}

// readHead records the exact head of the covered branch.
func (g githubClient) readHead(ctx context.Context, out *Inventory) error {
	var branch struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := g.api(ctx, "GET", g.path("/branches/"+url.PathEscape(out.Branch)), &branch); err != nil {
		return err
	}
	out.Head = branch.Commit.SHA
	if !SHA(out.Head) {
		return errors.New("GitHub reported no usable branch head")
	}
	return nil
}

// resolveBranch reads the default branch and the covered branch's head.
func (g githubClient) resolveBranch(ctx context.Context, out *Inventory) error {
	if err := g.readDefaultBranch(ctx, out); err != nil {
		return err
	}
	return g.readHead(ctx, out)
}

// head reads only the covered branch's head. It is the whole repository read a
// run that skips the inventory needs: no issues, pulls, releases or ancestry.
func (g githubClient) head(ctx context.Context) (Inventory, error) {
	out := Inventory{StartedAt: time.Now().UTC(), Branch: g.config.Branch}
	if out.Branch == "" {
		if err := g.readDefaultBranch(ctx, &out); err != nil {
			return out, err
		}
	}
	if err := g.readHead(ctx, &out); err != nil {
		return out, err
	}
	return out, nil
}

func pages[T any](ctx context.Context, g githubClient, path string) ([]T, error) {
	all := []T{}
	join := "?"
	if strings.Contains(path, "?") {
		join = "&"
	}
	for page := 1; page <= 1000; page++ {
		var batch []T
		if err := g.api(ctx, "GET", fmt.Sprintf("%s%sper_page=100&page=%d", path, join, page), &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			return all, nil
		}
	}
	return nil, errors.New("GitHub pagination limit reached; refusing an incomplete inventory")
}

// snapshot reads the whole repository: the branch this town covers, its head,
// every issue, pull request and release. Partial reads are errors, never an
// inventory that silently omits what Town would then treat as gone.
func (g githubClient) snapshot(ctx context.Context) (Inventory, error) {
	return g.snapshotSince(ctx, nil, "")
}

func (g githubClient) snapshotSince(ctx context.Context, since *time.Time, previousBranch string) (Inventory, error) {
	out := Inventory{StartedAt: time.Now().UTC()}
	if err := g.resolveBranch(ctx, &out); err != nil {
		return out, err
	}
	var err error
	// A branch change, stale/future cursor or missing baseline requires a full
	// observation. LastSync is the START of a completed scan, with overlap below.
	out.Incremental = since != nil && !since.IsZero() && since.Before(out.StartedAt) && out.StartedAt.Sub(*since) < 24*time.Hour && previousBranch == out.Branch
	if !out.Incremental {
		if out.Issues, err = pages[Issue](ctx, g, g.path("/issues?state=all&sort=updated&direction=desc")); err != nil {
			return Inventory{}, err
		}
		if out.Pulls, err = pages[Pull](ctx, g, g.path("/pulls?state=all&sort=updated&direction=desc")); err != nil {
			return Inventory{}, err
		}
	} else {
		changed, e := pages[Issue](ctx, g, g.path("/issues?state=all&sort=updated&direction=desc&since="+url.QueryEscape(since.Add(-5*time.Minute).UTC().Format(time.RFC3339))))
		if e != nil {
			return Inventory{}, e
		}
		// Open work stays fresh even when a PR's base advances without updating the
		// issue timestamp. Historical items use the cursor instead of state=all.
		open, e := pages[Issue](ctx, g, g.path("/issues?state=open&sort=updated&direction=desc"))
		if e != nil {
			return Inventory{}, e
		}
		issues := map[int]Issue{}
		for _, i := range changed {
			issues[i.Number] = i
		}
		for _, i := range open {
			issues[i.Number] = i
		}
		for _, i := range issues {
			out.Issues = append(out.Issues, i)
		}
		sort.Slice(out.Issues, func(i, j int) bool { return out.Issues[i].Number < out.Issues[j].Number })
		if out.Pulls, err = pages[Pull](ctx, g, g.path("/pulls?state=open&sort=updated&direction=desc")); err != nil {
			return Inventory{}, err
		}
		seen := map[int]bool{}
		for _, p := range out.Pulls {
			seen[p.Number] = true
		}
		for _, i := range out.Issues {
			if len(i.Pull) == 0 || string(i.Pull) == "null" || seen[i.Number] {
				continue
			}
			if i.Number < 1 {
				return Inventory{}, errors.New("invalid changed pull request identity")
			}
			var p Pull
			if err := g.api(ctx, "GET", g.path(fmt.Sprintf("/pulls/%d", i.Number)), &p); err != nil {
				// A changed PR can disappear between listing and detail reads. Restart
				// as a full scan once; never freeze the delta cursor on that identity
				// indefinitely, or silently accept the missing detail as a complete delta.
				return g.snapshot(ctx)
			}
			if p.Number != i.Number {
				return Inventory{}, errors.New("changed pull request identity mismatch")
			}
			out.Pulls = append(out.Pulls, p)
			seen[p.Number] = true
		}
	}

	out.Releases, err = pages[Release](ctx, g, g.path("/releases"))
	return out, err
}

// changes names the commits a branch gained between two exact revisions. A
// comparison that is not a fast-forward proves nothing and names none.
func (g githubClient) changes(ctx context.Context, from, to string) ([]Commit, error) {
	if !SHA(from) || !SHA(to) {
		return nil, errors.New("invalid comparison revisions")
	}
	commits, usable, err := g.compare(ctx, from, to)
	if err != nil || !usable {
		return nil, err
	}
	return commits, nil
}

// unreleased lists the commits a head carries beyond a published tag. The
// second result reports whether the comparison was usable at all: a head that
// has diverged from the tag proves nothing, and the caller must fall back to
// proving each commit on its own rather than assume anything.
func (g githubClient) unreleased(ctx context.Context, tag, head string) ([]Commit, bool, error) {
	if tag == "" || strings.Contains(tag, "..") || !SHA(head) {
		return nil, false, errors.New("invalid release comparison")
	}
	return g.compare(ctx, tag, head)
}

func (g githubClient) compare(ctx context.Context, base, head string) ([]Commit, bool, error) {
	var commits []Commit
	for page := 1; page <= 1000; page++ {
		var result struct {
			Status  string   `json:"status"`
			Commits []Commit `json:"commits"`
		}
		path := fmt.Sprintf("%s?per_page=100&page=%d", g.path("/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head)), page)
		if err := g.api(ctx, "GET", path, &result); err != nil {
			return nil, false, err
		}
		if result.Status != "ahead" && result.Status != "identical" {
			return nil, false, nil
		}
		commits = append(commits, result.Commits...)
		if len(result.Commits) < 100 {
			return commits, true, nil
		}
	}
	return nil, false, errors.New("comparison exceeded pagination limit")
}

// contains proves the commit is an ancestor of the published tag. Publication
// timestamps do not prove which commits a release actually contains.
func (g githubClient) contains(ctx context.Context, revision, tag string) (bool, error) {
	if !SHA(revision) || tag == "" || strings.Contains(tag, "..") {
		return false, errors.New("invalid release ancestry query")
	}
	var result struct {
		Status string `json:"status"`
	}
	err := g.api(ctx, "GET", g.path("/compare/"+revision+"..."+url.PathEscape(tag)), &result)
	return result.Status == "ahead" || result.Status == "identical", err
}

// Check is one reported check or commit status on a revision.
type Check struct {
	Name       string
	Conclusion string
	Summary    string
	URL        string
	// RunID and JobID are populated when the check comes from a GitHub Actions
	// workflow run (parsed from details_url or check-run ID). Zero for legacy
	// commit statuses or non-Actions checks.
	RunID int64
	JobID int64
}

// Checks is the whole reported verdict for one revision.
type Checks struct {
	// State is "green" when every reported check concluded acceptably,
	// "pending" while any is still running, "red" when one failed, and
	// "unreported" when the revision has no checks at all.
	State   string
	Failing []Check
	// Passing lists the check/status names that concluded successfully (or
	// neutral/skipped) on this revision. Used for per-check recovery tracking.
	Passing []string
}

func failingConclusion(value string) bool {
	switch value {
	case "failure", "timed_out", "action_required", "startup_failure", "stale":
		return true
	}
	return false
}

// transientConclusion reports conclusions that indicate infrastructure, runner,
// or timeout failures rather than deterministic code bugs.
func transientConclusion(value string) bool {
	switch value {
	case "timed_out", "startup_failure", "stale":
		return true
	}
	return false
}

var actionsRunURLPattern = regexp.MustCompile(`/actions/runs/([0-9]+)(?:/jobs?/([0-9]+))?`)

func parseActionsURL(raw string) (runID, jobID int64) {
	m := actionsRunURLPattern.FindStringSubmatch(raw)
	if len(m) < 2 {
		return 0, 0
	}
	for _, ch := range m[1] {
		runID = runID*10 + int64(ch-'0')
	}
	if len(m) >= 3 && m[2] != "" {
		for _, ch := range m[2] {
			jobID = jobID*10 + int64(ch-'0')
		}
	}
	return runID, jobID
}

// latestCheckRuns keeps only the latest check run per name so an older failed
// check run from a previous check suite cannot mask a newer passing re-run on
// the same revision.
func latestCheckRuns(runs []checkRun) []checkRun {
	if len(runs) <= 1 {
		return runs
	}
	order := make([]string, 0, len(runs))
	byName := make(map[string]checkRun, len(runs))
	for _, r := range runs {
		prev, exists := byName[r.Name]
		if !exists {
			order = append(order, r.Name)
			byName[r.Name] = r
			continue
		}
		// Keep the higher ID; when IDs are equal (e.g. omitted in synthetic
		// fixtures), keep the later entry.
		if r.ID >= prev.ID {
			byName[r.Name] = r
		}
	}
	out := make([]checkRun, 0, len(order))
	for _, name := range order {
		out = append(out, byName[name])
	}
	return out
}

// checks reads both check runs and commit statuses for a revision. A revision
// nothing reports on is "unreported", which is never treated as healthy work
// done: it is simply not a failure to repair.
func (g githubClient) checks(ctx context.Context, revision string) (Checks, error) {
	var out Checks
	if !SHA(revision) {
		return out, errors.New("invalid revision for a check query")
	}
	runs, err := checkRuns(ctx, g, revision)
	if err != nil {
		return out, err
	}
	runs = latestCheckRuns(runs)
	reported, pending := 0, false
	for _, r := range runs {
		reported++
		if r.Status != "completed" {
			pending = true
			continue
		}
		if failingConclusion(r.Conclusion) {
			runID, jobID := parseActionsURL(r.DetailsURL)
			if jobID == 0 {
				jobID = r.ID
			}
			out.Failing = append(out.Failing, Check{
				Name:       r.Name,
				Conclusion: r.Conclusion,
				Summary:    summarize(r.Output.Title, r.Output.Summary),
				URL:        r.DetailsURL,
				RunID:      runID,
				JobID:      jobID,
			})
		} else {
			out.Passing = append(out.Passing, r.Name)
		}
	}
	var combined struct {
		State    string `json:"state"`
		Statuses []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			URL         string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := g.api(ctx, "GET", g.path("/commits/"+revision+"/status"), &combined); err != nil {
		return out, err
	}
	for _, s := range combined.Statuses {
		reported++
		switch s.State {
		case "failure", "error":
			out.Failing = append(out.Failing, Check{Name: s.Context, Conclusion: s.State, Summary: s.Description, URL: s.URL})
		case "pending":
			pending = true
		case "success":
			out.Passing = append(out.Passing, s.Context)
		}
	}
	switch {
	case len(out.Failing) > 0:
		out.State = "red"
	case pending:
		out.State = "pending"
	case reported == 0:
		out.State = "unreported"
	default:
		out.State = "green"
	}
	return out, nil
}

type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

func checkRuns(ctx context.Context, g githubClient, revision string) ([]checkRun, error) {
	var all []checkRun
	for page := 1; page <= 100; page++ {
		var result struct {
			Total int        `json:"total_count"`
			Runs  []checkRun `json:"check_runs"`
		}
		path := fmt.Sprintf("%s?per_page=100&page=%d", g.path("/commits/"+revision+"/check-runs"), page)
		if err := g.api(ctx, "GET", path, &result); err != nil {
			return nil, err
		}
		all = append(all, result.Runs...)
		if len(result.Runs) < 100 {
			return all, nil
		}
	}
	return nil, errors.New("check runs exceeded pagination limit")
}

func summarize(title, summary string) string {
	text := strings.TrimSpace(strings.Join([]string{strings.TrimSpace(title), strings.TrimSpace(summary)}, "\n"))
	return truncate(text, 2000)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	const suffix = "\n… truncated"
	cut := limit - len(suffix)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + suffix
}

func latestRelease(releases []Release) *Release {
	var latest *Release
	for i := range releases {
		r := &releases[i]
		if !r.Draft && !r.Prerelease && (latest == nil || r.At.After(latest.At)) {
			latest = r
		}
	}
	return latest
}
