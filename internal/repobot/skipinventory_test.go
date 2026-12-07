package repobot

import (
	"strings"
	"testing"
)

// skipInventoryAnswers covers the requests branch health alone may make. The
// repository inventory answers are deliberately present too, so a skip-inventory
// run that reads them is caught by the request assertions rather than failing
// on an unexpected endpoint.
func skipInventoryAnswers() map[string]string {
	answers := repositoryAnswers()
	answers["*/check-runs\\?*"] = `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`
	answers["*/commits/*/status"] = `{"state":"success","statuses":[]}`
	return answers
}

func TestSkipInventoryRunReadsOnlyTheBranchHead(t *testing.T) {
	requests := fakeGitHub(t, skipInventoryAnswers())
	result, err := Run(t.Context(), inventoryConfig(t), Request{SkipInventory: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Inventory == nil || result.Inventory.Head != headSHA || result.Inventory.Branch != "main" {
		t.Fatalf("inventory = %+v", result.Inventory)
	}
	if len(result.Inventory.Issues)+len(result.Inventory.Pulls)+len(result.Inventory.Releases) != 0 {
		t.Fatalf("skip-inventory run read repository inventory: %+v", result.Inventory)
	}
	if result.Health == nil || result.Health.State != healthGreen {
		t.Fatalf("health = %+v", result.Health)
	}
	if !result.SkipInventory {
		t.Fatal("skip-inventory result did not say so")
	}
	got := requests()
	for _, endpoint := range got {
		if endpoint == "repos/acme/orchard" {
			t.Fatalf("skip-inventory run read repository metadata: %v", got)
		}
	}
	joined := strings.Join(got, "\n")
	for _, forbidden := range []string{"/issues", "/pulls", "/releases", "/compare"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("skip-inventory run read %s: %v", forbidden, got)
		}
	}
	for _, want := range []string{"repos/acme/orchard/branches/main", "check-runs", "/status"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("skip-inventory run did not read %s: %v", want, got)
		}
	}
}

func TestSkipInventoryRunResolvesTheDefaultBranch(t *testing.T) {
	requests := fakeGitHub(t, skipInventoryAnswers())
	cfg := inventoryConfig(t)
	cfg.Branch = ""
	result, err := Run(t.Context(), cfg, Request{SkipInventory: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Inventory == nil || result.Inventory.Branch != "main" || result.Inventory.DefaultBranch != "main" || result.Inventory.Head != headSHA {
		t.Fatalf("inventory = %+v", result.Inventory)
	}
	if got := requestsMatching(requests(), "repos/acme/orchard"); got != 6 {
		t.Fatalf("default-branch skip-inventory run made %d repository reads, want metadata, branch, and a checks/status pair for both the release target and the health verdict: %v", got, requests())
	}
	for _, endpoint := range requests() {
		switch endpoint {
		case "repos/acme/orchard", "repos/acme/orchard/branches/main":
		default:
			if strings.Contains(endpoint, "/issues") || strings.Contains(endpoint, "/pulls") || strings.Contains(endpoint, "/releases") || strings.Contains(endpoint, "/compare") {
				t.Fatalf("default-branch skip-inventory run read inventory: %v", requests())
			}
		}
	}
}

func TestWatchRequestSkipsTheRepositoryInventory(t *testing.T) {
	if !watchRequest().SkipInventory {
		t.Fatal("a standalone watch must not ask for Town's inventory")
	}
}

func TestWatchOnceSkipsTheRepositoryInventory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	requests := fakeGitHub(t, skipInventoryAnswers())
	cfg := inventoryConfig(t)
	if err := Watch(t.Context(), cfg, nil, true); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(requests(), "\n")
	for _, forbidden := range []string{"/issues", "/pulls", "/releases", "/compare"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("watch read %s without reading the inventory: %v", forbidden, requests())
		}
	}
	saved, err := ReadState(cfg)
	if err != nil || saved == nil || len(saved.History) != 1 {
		t.Fatalf("saved state = %+v, error = %v", saved, err)
	}
	if saved.History[0].Head != headSHA || saved.History[0].Health != healthGreen {
		t.Fatalf("skip-inventory observation = %+v", saved.History[0])
	}
}

func TestSkipInventoryObservationDoesNotReportInventory(t *testing.T) {
	head := strings.Repeat("a", 40)
	o := observation(Result{
		Inventory:     &Inventory{Head: head},
		Health:        &BranchHealth{State: healthGreen, Head: head},
		SkipInventory: true,
	}, nil)
	if o.Head != head || o.InventoryRead || o.OpenIssues != 0 || o.OpenPulls != 0 || o.Releases != 0 || o.NewCommits != 0 {
		t.Fatalf("skip-inventory observation = %+v", o)
	}
	if strings.Contains(observationTitle(o), "issues") {
		t.Fatalf("skip-inventory title reported inventory: %q", observationTitle(o))
	}
	if strings.Contains(observationDetails(o), "Repository") {
		t.Fatalf("skip-inventory details reported inventory: %q", observationDetails(o))
	}

	full := observation(Result{
		Inventory: &Inventory{Head: head, Releases: []Release{{Tag: "v1"}}},
		Health:    &BranchHealth{State: healthGreen, Head: head},
	}, nil)
	if !full.InventoryRead || full.Releases != 1 {
		t.Fatalf("full observation did not report its inventory: %+v", full)
	}
}
