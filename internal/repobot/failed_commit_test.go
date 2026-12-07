package repobot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/repo-bot/internal/workspace"
)

// movingBranch is a fake repository whose head and recent history move during a
// repair. It is the case the live bot kept losing: the head is pending, while a
// failure sits on a commit behind it.
type movingBranch struct {
	mu      sync.Mutex
	current string
	byRev   map[string]Checks
	nodes   []historyNode
}

func (m *movingBranch) checks(_ context.Context, revision string) (Checks, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if checks, ok := m.byRev[revision]; ok {
		return checks, nil
	}
	return Checks{State: healthPending}, nil
}

func (m *movingBranch) branchHistory(context.Context, string, string) ([]historyNode, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]historyNode(nil), m.nodes...), "", false, nil
}

func (m *movingBranch) head(context.Context) (Inventory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Inventory{Head: m.current, Branch: "main"}, nil
}

func (m *movingBranch) setHead(head string, checks Checks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current = head
	m.byRev[head] = checks
}

func historyNodeAt(oid, state string) historyNode {
	return historyNode{OID: oid, CommittedAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), Rollup: &checkRollup{State: state}}
}

func repairPRGh(t *testing.T, url string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n  *\"pr list\"*) echo \"\" ;;\n  *\"pr create\"*) echo \"" + url + "\" ;;\n  *) echo \"unexpected gh: $*\" >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPendingHeadRepairsTheFailedCommitBehindIt(t *testing.T) {
	origin, failed := originRepository(t)
	newer := commitTo(t, origin, "head after the failure")
	repairPRGh(t, "https://github.com/acme/orchard/pull/9")
	branch := &movingBranch{
		current: newer,
		byRev: map[string]Checks{
			newer:  {State: healthPending},
			failed: failingBuild(),
		},
		nodes: []historyNode{
			historyNodeAt(newer, "PENDING"),
			historyNodeAt(failed, "FAILURE"),
		},
	}
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	agent := agentFunc(func(context.Context, string) (string, error) {
		// The head moves again while the agent works. The repair is based on
		// the failed commit and must still publish.
		next := commitTo(t, origin, "head moved during the repair")
		branch.setHead(next, Checks{State: healthPending})
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("fixed\n"), 0600)
	})
	health, err := assess(context.Background(), cfg, branch, agent, newer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || health.Pushed != "https://github.com/acme/orchard/pull/9" {
		t.Fatalf("a failure behind the head was not repaired: %+v", health)
	}
	if !strings.Contains(health.Detail, "failed commit") || !strings.Contains(health.Detail, short(failed)) {
		t.Fatalf("the report does not name the failed commit: %q", health.Detail)
	}
	refs := gitOutput(t, origin, "for-each-ref", "--format=%(refname:short)", "refs/heads/repo-bot/")
	fields := strings.Fields(refs)
	if len(fields) != 1 {
		t.Fatalf("repair branches = %q", refs)
	}
	if parent := gitOutput(t, origin, "rev-parse", fields[0]+"^"); parent != failed {
		t.Fatalf("repair branch sits on %s, want the failed commit %s", parent, failed)
	}
}

func TestPendingHeadDoesNotRepairWhenANewerCommitIsGreen(t *testing.T) {
	origin, failed := originRepository(t)
	newer := commitTo(t, origin, "head after the failure")
	green := strings.Repeat("a", 40)
	branch := &movingBranch{
		current: newer,
		byRev: map[string]Checks{
			newer:  {State: healthPending},
			failed: failingBuild(),
		},
		nodes: []historyNode{
			historyNodeAt(newer, "PENDING"),
			historyNodeAt(green, "SUCCESS"),
			historyNodeAt(failed, "FAILURE"),
		},
	}
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	agent := agentFunc(func(context.Context, string) (string, error) {
		t.Fatal("a failure already resolved by a newer green commit must not start an agent")
		return "", nil
	})
	health, err := assess(context.Background(), cfg, branch, agent, newer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthPending || health.Pushed != "" || health.Attempts != 0 {
		t.Fatalf("recovered branch = %+v", health)
	}
}

func TestHeadResolutionAbandonsTheRepairWhenTheBranchTurnsGreen(t *testing.T) {
	origin, failed := originRepository(t)
	newer := commitTo(t, origin, "head after the failure")
	branch := &movingBranch{
		current: newer,
		byRev: map[string]Checks{
			newer:  {State: healthPending},
			failed: failingBuild(),
		},
		nodes: []historyNode{
			historyNodeAt(newer, "PENDING"),
			historyNodeAt(failed, "FAILURE"),
		},
	}
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	cfg.Poll = Duration(10 * time.Millisecond)
	cfg.Verify = []string{"test", "-f", "fixed.txt"}
	repairPRGh(t, "https://example.test/pr/never")
	agent := agentFunc(func(ctx context.Context, _ string) (string, error) {
		// The branch becomes green while the agent is working. The repair must
		// stop instead of publishing a PR for a failure that is gone.
		branch.setHead(newer, Checks{State: healthGreen})
		<-ctx.Done()
		return "", ctx.Err()
	})
	health, err := assess(context.Background(), cfg, branch, agent, newer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.Pushed != "" {
		t.Fatalf("a repair was published after the branch turned green: %+v", health)
	}
	if !strings.Contains(health.Detail, "green") {
		t.Fatalf("the abandonment reason is missing: %q", health.Detail)
	}
	refs := gitOutput(t, origin, "for-each-ref", "--format=%(refname:short)", "refs/heads/repo-bot/")
	if refs != "" {
		t.Fatalf("a repair branch was pushed: %q", refs)
	}
}

func TestFailedCommitScanStopsAtTheWindow(t *testing.T) {
	origin, failed := originRepository(t)
	newer := commitTo(t, origin, "head after the failure")
	branch := &movingBranch{
		current: newer,
		byRev: map[string]Checks{
			newer:  {State: healthPending},
			failed: failingBuild(),
		},
		nodes: []historyNode{
			historyNodeAt(newer, "PENDING"),
			{OID: failed, CommittedAt: time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339), Rollup: &checkRollup{State: "FAILURE"}},
		},
	}
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	agent := agentFunc(func(context.Context, string) (string, error) {
		t.Fatal("an ancient failure must not start an agent")
		return "", nil
	})
	health, err := assess(context.Background(), cfg, branch, agent, newer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthPending || health.Pushed != "" {
		t.Fatalf("an old failure was repaired: %+v", health)
	}
}

func TestAnOpenRepairPRIsTheWorkItem(t *testing.T) {
	origin, failed := originRepository(t)
	newer := commitTo(t, origin, "head after the failure")
	const url = "https://github.com/acme/orchard/pull/11"
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n  *\"pr list\"*) echo \"" + url + "\" ;;\n  *) echo \"unexpected gh: $*\" >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	branch := &movingBranch{
		current: newer,
		byRev: map[string]Checks{
			newer:  {State: healthPending},
			failed: failingBuild(),
		},
		nodes: []historyNode{
			historyNodeAt(newer, "PENDING"),
			historyNodeAt(failed, "FAILURE"),
		},
	}
	cfg := testWorkspace(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.RepairMode = "pr"
	if err := writeState(cfg, &State{Head: failed, Signature: failureSignature(failingBuild()), Attempts: 1, Pushed: url}); err != nil {
		t.Fatal(err)
	}
	agent := agentFunc(func(context.Context, string) (string, error) {
		t.Fatal("an open request must not spend another agent attempt")
		return "", nil
	})
	health, err := assess(context.Background(), cfg, branch, agent, newer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthPending || health.Pushed != url || health.Attempts != 1 {
		t.Fatalf("open PR was not treated as the work item: %+v", health)
	}
	if !strings.Contains(health.Detail, "open repair") {
		t.Fatalf("detail = %q", health.Detail)
	}
}
