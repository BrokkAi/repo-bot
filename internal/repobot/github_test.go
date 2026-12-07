package repobot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeGitHub puts a `gh` on PATH that answers the endpoint it is given from a
// table of shell glob patterns. An endpoint no pattern covers is an error, so a
// test can never pass on a request nobody meant to answer.
func fakeGitHub(t *testing.T, answers map[string]string) func() []string {
	t.Helper()
	dir, err := os.MkdirTemp("", "brp-gh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	// The most specific pattern wins, whatever order the table was written in.
	patterns := make([]string, 0, len(answers))
	for pattern := range answers {
		patterns = append(patterns, pattern)
	}
	sort.Slice(patterns, func(i, j int) bool { return len(patterns[i]) > len(patterns[j]) })
	var script strings.Builder
	log := filepath.Join(dir, "requests.log")
	script.WriteString("#!/bin/sh\nfor endpoint; do :; done\necho \"$endpoint\" >> " + log + "\ncase \"$endpoint\" in\n")
	for _, pattern := range patterns {
		script.WriteString("  " + pattern + ")\n    cat <<'JSON'\n" + answers[pattern] + "\nJSON\n    ;;\n")
	}
	script.WriteString("  *)\n    echo \"unexpected endpoint: $endpoint\" >&2\n    exit 1\n    ;;\nesac\n")
	path := filepath.Join(dir, "gh")
	if err := os.WriteFile(path, []byte(script.String()), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		body, err := os.ReadFile(log)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(body)), "\n")
	}
}

// requestsMatching counts the recorded requests whose endpoint contains match.
func requestsMatching(requests []string, match string) int {
	count := 0
	for _, endpoint := range requests {
		if strings.Contains(endpoint, match) {
			count++
		}
	}
	return count
}

const (
	headSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mergedSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func repositoryAnswers() map[string]string {
	return map[string]string{
		"repos/acme/orchard":               `{"default_branch":"main"}`,
		"repos/acme/orchard/branches/main": `{"commit":{"sha":"` + headSHA + `"}}`,
		"query=*":                          `{"data":{"repository":{"object":{"history":{"nodes":[{"oid":"` + headSHA + `","committedDate":"2026-12-07T00:00:00Z","statusCheckRollup":{"state":"SUCCESS"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`,
		"*page=1":                          `[]`,
		"*/issues\\?*":                     `[{"number":7,"title":"Broken build","body":"","html_url":"https://github.com/acme/orchard/issues/7","state":"open","locked":false,"updated_at":"2026-09-01T00:00:00Z"}]`,
		"*/pulls\\?*":                      `[{"number":8,"title":"Fix it","html_url":"https://github.com/acme/orchard/pull/8","state":"open","head":{"ref":"fix","sha":"` + mergedSHA + `"},"base":{"ref":"main","sha":"` + headSHA + `"},"merged_at":null,"updated_at":"2026-09-02T00:00:00Z"}]`,
		"*/releases\\?*":                   `[{"tag_name":"v1.0.0","name":"1.0.0","html_url":"https://github.com/acme/orchard/releases/tag/v1.0.0","draft":false,"prerelease":false,"published_at":"2026-08-01T00:00:00Z"}]`,
	}
}

func inventoryConfig(t *testing.T) Config {
	cfg := testWorkspace(t)
	cfg.Branch = "main"
	return cfg
}

func TestSnapshotReadsTheWholeRepository(t *testing.T) {
	answers := repositoryAnswers()
	fakeGitHub(t, answers)
	inventory, err := (githubClient{config: inventoryConfig(t)}).snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if inventory.Head != headSHA || inventory.Branch != "main" || inventory.DefaultBranch != "main" {
		t.Fatalf("unexpected branch state: %+v", inventory)
	}
	if len(inventory.Issues) != 1 || inventory.Issues[0].Number != 7 {
		t.Fatalf("issues = %+v", inventory.Issues)
	}
	if len(inventory.Pulls) != 1 || inventory.Pulls[0].Base.Ref != "main" {
		t.Fatalf("pulls = %+v", inventory.Pulls)
	}
	if len(inventory.Releases) != 1 || inventory.Releases[0].Tag != "v1.0.0" {
		t.Fatalf("releases = %+v", inventory.Releases)
	}
}

func TestSnapshotRefusesABranchWithoutAUsableHead(t *testing.T) {
	answers := repositoryAnswers()
	answers["repos/acme/orchard/branches/main"] = `{"commit":{"sha":""}}`
	fakeGitHub(t, answers)
	if _, err := (githubClient{config: inventoryConfig(t)}).snapshot(context.Background()); err == nil {
		t.Fatal("an inventory without a branch head must not be reported as one")
	}
}

func TestChecksClassifyTheReportedVerdict(t *testing.T) {
	cases := []struct {
		name   string
		runs   string
		status string
		want   string
		fails  int
	}{
		{"green", `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`, `{"state":"success","statuses":[]}`, healthGreen, 0},
		{"red", `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"failure","output":{"title":"build failed","summary":"undefined: Reconcile"}}]}`, `{"state":"success","statuses":[]}`, healthRed, 1},
		{"pending", `{"total_count":1,"check_runs":[{"name":"build","status":"in_progress"}]}`, `{"state":"pending","statuses":[]}`, healthPending, 0},
		{"unreported", `{"total_count":0,"check_runs":[]}`, `{"state":"pending","statuses":[]}`, healthUnreported, 0},
		{"failed status", `{"total_count":0,"check_runs":[]}`, `{"state":"failure","statuses":[{"context":"ci/legacy","state":"failure","description":"exit 1","target_url":"https://example.test/1"}]}`, healthRed, 1},
		{"a skipped check is not a failure", `{"total_count":2,"check_runs":[{"name":"build","status":"completed","conclusion":"success"},{"name":"slow","status":"completed","conclusion":"skipped"}]}`, `{"state":"success","statuses":[]}`, healthGreen, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeGitHub(t, map[string]string{
				"*/check-runs\\?*":   c.runs,
				"*/commits/*/status": c.status,
			})
			got, err := (githubClient{config: inventoryConfig(t)}).checks(context.Background(), headSHA)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != c.want || len(got.Failing) != c.fails {
				t.Fatalf("state = %q with %d failing, want %q with %d", got.State, len(got.Failing), c.want, c.fails)
			}
		})
	}
}

func TestRunReportsInventoryAndReleaseAncestry(t *testing.T) {
	answers := repositoryAnswers()
	// The branch carries nothing beyond the release, so the merged commit is
	// proven individually rather than assumed released by its absence.
	answers["*/compare/v1.0.0...*"] = `{"status":"ahead","commits":[]}`
	answers["*/compare/"+mergedSHA+"...*"] = `{"status":"ahead"}`
	answers["*/check-runs\\?*"] = `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`
	answers["*/commits/*/status"] = `{"state":"success","statuses":[]}`
	fakeGitHub(t, answers)
	cfg := inventoryConfig(t)
	result, err := Run(context.Background(), cfg, Request{Commits: []string{mergedSHA}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Inventory == nil || result.Inventory.Head != headSHA {
		t.Fatalf("inventory = %+v", result.Inventory)
	}
	if !result.Inventory.Released[mergedSHA] {
		t.Fatalf("release ancestry was not settled: %+v", result.Inventory.Released)
	}
	if result.Health == nil || result.Health.State != healthGreen {
		t.Fatalf("health = %+v", result.Health)
	}
}

func TestRunResolvesBranchBeforeReadingAndSavingState(t *testing.T) {
	answers := repositoryAnswers()
	answers["*/compare/v1.0.0...*"] = `{"status":"diverged","commits":[]}`
	answers["*/compare/"+mergedSHA+"...*"] = `{"status":"ahead"}`
	answers["*/check-runs\\?*"] = `{"total_count":0,"check_runs":[]}`
	answers["*/commits/*/status"] = `{"state":"pending","statuses":[]}`
	requests := fakeGitHub(t, answers)
	cfg := inventoryConfig(t)
	cfg.Agent.Command = nil
	if err := writeState(cfg, &State{Head: failingHead, Attempts: 2}); err != nil {
		t.Fatal(err)
	}
	cfg.Branch = ""
	for range 2 {
		result, err := Run(t.Context(), cfg, Request{Commits: []string{mergedSHA}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Inventory == nil || result.Inventory.Branch != "main" || !result.Inventory.Released[mergedSHA] {
			t.Fatalf("inventory = %+v", result.Inventory)
		}
	}
	cfg.Branch = "main"
	saved, err := ReadState(cfg)
	// Pending checks do not clear a spent budget: the failure may still be
	// found on a commit behind the pending head.
	if err != nil || saved == nil || saved.Branch != "main" || saved.VainCompare != "v1.0.0" || saved.Attempts != 2 {
		t.Fatalf("resolved branch state = %+v, error = %v", saved, err)
	}
	if n := requestsMatching(requests(), "/compare/v1.0.0..."); n != 1 {
		t.Fatalf("saved ancestry observation was not reused: %d comparisons", n)
	}
}

func TestRunRefusesAnUnusableDefaultBranch(t *testing.T) {
	for _, branch := range []string{"", "../main", "-main", "main?query", "main.lock"} {
		t.Run(branch, func(t *testing.T) {
			answers := repositoryAnswers()
			answers["repos/acme/orchard"] = fmt.Sprintf(`{"default_branch":%q}`, branch)
			requests := fakeGitHub(t, answers)
			cfg := inventoryConfig(t)
			cfg.Branch = ""
			result, err := Run(t.Context(), cfg, Request{}, nil, nil)
			if err == nil || !strings.Contains(err.Error(), "default branch") || result.Inventory != nil {
				t.Fatalf("unusable default returned inventory=%+v, error=%v", result.Inventory, err)
			}
			if got := requests(); len(got) != 1 || got[0] != "repos/acme/orchard" {
				t.Fatalf("unusable default reached branch operations: %v", got)
			}
		})
	}
}

func TestStandaloneConfigStillRequiresABranch(t *testing.T) {
	cfg := inventoryConfig(t)
	cfg.Branch = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("standalone watch must resolve its branch before taking its branch lock")
	}
}

func TestRunReportsTheInventoryEvenWhenTheHealthDutyFails(t *testing.T) {
	answers := repositoryAnswers()
	answers["*/check-runs\\?*"] = ""
	fakeGitHub(t, answers)
	result, err := Run(context.Background(), inventoryConfig(t), Request{}, nil, nil)
	if err == nil {
		t.Fatal("a check query that fails must be reported as a failure")
	}
	if result.Inventory == nil || result.Inventory.Head != headSHA {
		t.Fatalf("Town's view of the repository must not depend on the health duty: %+v", result.Inventory)
	}
}

// A first inventory of a mature repository once spawned one ancestry request
// per merged pull request, and re-asked about every unreleased merge commit on
// every poll.
func TestReleaseAncestryUsesOneComparisonPerRun(t *testing.T) {
	merged := time.Now().Add(-time.Hour)
	pulls := make([]Pull, 0, 8)
	for n := 1; n <= 8; n++ {
		p := Pull{Number: n, Title: "Change", State: "closed", MergedAt: &merged, MergeCommit: fmt.Sprintf("%040x", n)}
		p.Base.Ref = "main"
		pulls = append(pulls, p)
	}
	inventory := Inventory{Branch: "main", Head: headSHA, Pulls: pulls, Releases: []Release{{Tag: "v1.0.0", At: merged}}}
	// The comparison names the odd merge commits as unreleased; the rest are
	// proven individually, because absence from that list proves nothing.
	unreleased := []string{}
	for n, p := range pulls {
		if n%2 == 1 {
			unreleased = append(unreleased, `{"sha":"`+p.MergeCommit+`"}`)
		}
	}
	answers := map[string]string{
		"*/compare/v1.0.0...*": `{"status":"ahead","commits":[` + strings.Join(unreleased, ",") + `]}`,
		"*/compare/*":          `{"status":"ahead"}`,
	}
	requests := fakeGitHub(t, answers)
	cfg := inventoryConfig(t)
	got, err := released(context.Background(), cfg, githubClient{config: cfg}, inventory, ancestryCandidates(inventory, nil))
	if err != nil {
		t.Fatal(err)
	}
	for n, p := range pulls {
		want := n%2 == 0
		if got[p.MergeCommit] != want {
			t.Fatalf("merge commit for PR #%d settled as released=%t, want %t", n+1, got[p.MergeCommit], want)
		}
	}
	recorded := requests()
	if compares := requestsMatching(recorded, "/compare/v1.0.0..."); compares != 1 {
		t.Fatalf("the run issued %d release comparisons, want one", compares)
	}
	if proofs := len(recorded) - 1; proofs != len(pulls)/2 {
		t.Fatalf("the run proved %d commits individually, want only the %d the comparison could not settle", proofs, len(pulls)/2)
	}
}

// A repository that cuts releases from a separate branch answers "diverged"
// forever, so that comparison is not paid for on every poll.
func TestUnusableReleaseComparisonIsNotRepeated(t *testing.T) {
	inventory := Inventory{Branch: "main", Head: headSHA, Releases: []Release{{Tag: "v1.0.0", At: time.Now()}}}
	requests := fakeGitHub(t, map[string]string{
		"*/compare/v1.0.0...*": `{"status":"diverged"}`,
		"*/compare/*":          `{"status":"behind"}`,
	})
	cfg := inventoryConfig(t)
	for poll := 0; poll < 2; poll++ {
		got, err := released(context.Background(), cfg, githubClient{config: cfg}, inventory, []string{mergedSHA})
		if err != nil {
			t.Fatal(err)
		}
		if got[mergedSHA] {
			t.Fatal("a commit was recorded as released without proof")
		}
	}
	if compares := requestsMatching(requests(), "/compare/v1.0.0..."); compares != 1 {
		t.Fatalf("an unusable comparison was repeated %d times", compares)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.VainCompare != "v1.0.0" {
		t.Fatalf("an unusable comparison must be remembered: %+v", saved)
	}
}
