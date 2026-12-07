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

type checkReaderFunc func(context.Context, string) (Checks, error)

func (f checkReaderFunc) checks(ctx context.Context, revision string) (Checks, error) {
	return f(ctx, revision)
}

func failingBuild() Checks {
	return Checks{State: healthRed, Failing: []Check{{Name: "build", Conclusion: "failure"}}}
}

func TestChecksTurningGreenCancelsAnInFlightRepair(t *testing.T) {
	cfg := testWorkspace(t)
	origin, head := originRepository(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Poll = Duration(10 * time.Millisecond)
	// Verification must never run once the checks are green.
	cfg.Verify = []string{"false"}

	green := Checks{State: healthGreen}
	var mu sync.Mutex
	fixed := false
	verdict := checkReaderFunc(func(context.Context, string) (Checks, error) {
		mu.Lock()
		defer mu.Unlock()
		if fixed {
			return green, nil
		}
		return failingBuild(), nil
	})

	started := make(chan struct{})
	agent := agentFunc(func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	})

	type result struct {
		health *BranchHealth
		err    error
	}
	done := make(chan result, 1)
	go func() {
		health, err := assess(context.Background(), cfg, verdict, agent, head, nil)
		done <- result{health: health, err: err}
	}()

	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent never started")
	}
	mu.Lock()
	fixed = true
	mu.Unlock()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.health.Pushed != "" {
			t.Fatalf("a green branch was published: %+v", got.health)
		}
		if !strings.Contains(got.health.Detail, "green") || !strings.Contains(got.health.Detail, "abandoned") {
			t.Fatalf("the repair was not reported as abandoned: %+v", got.health)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the repair did not stop after the checks turned green")
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != head {
		t.Fatalf("branch moved to %s after an abandoned repair, want %s", published, head)
	}
}

func TestChangedFailureCancelsAnInFlightRepair(t *testing.T) {
	cfg := testWorkspace(t)
	origin, head := originRepository(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Poll = Duration(10 * time.Millisecond)
	cfg.Verify = []string{"false"}

	var mu sync.Mutex
	changed := false
	verdict := checkReaderFunc(func(context.Context, string) (Checks, error) {
		mu.Lock()
		defer mu.Unlock()
		if changed {
			return Checks{State: healthRed, Failing: []Check{{Name: "lint", Conclusion: "failure"}}}, nil
		}
		return failingBuild(), nil
	})

	started := make(chan struct{})
	agent := agentFunc(func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	})

	type result struct {
		health *BranchHealth
		err    error
	}
	done := make(chan result, 1)
	go func() {
		health, err := assess(context.Background(), cfg, verdict, agent, head, nil)
		done <- result{health: health, err: err}
	}()

	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent never started")
	}
	mu.Lock()
	changed = true
	mu.Unlock()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.health.Pushed != "" {
			t.Fatalf("a changed failure was published: %+v", got.health)
		}
		if !strings.Contains(got.health.Detail, "changed") || !strings.Contains(got.health.Detail, "abandoned") {
			t.Fatalf("the repair was not reported as abandoned: %+v", got.health)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the repair did not stop after the failure changed")
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != head {
		t.Fatalf("branch moved to %s after an abandoned repair, want %s", published, head)
	}
}

func TestPendingChecksDoNotCancelARepair(t *testing.T) {
	cfg := testWorkspace(t)
	origin, head := originRepository(t)
	cfg.Remote = origin
	cfg.Branch = "main"
	cfg.Poll = Duration(5 * time.Millisecond)
	cfg.Verify = []string{"test", "-f", "fixed.txt"}

	var mu sync.Mutex
	var pending bool
	verdict := checkReaderFunc(func(context.Context, string) (Checks, error) {
		mu.Lock()
		defer mu.Unlock()
		if pending {
			return Checks{State: healthPending}, nil
		}
		return failingBuild(), nil
	})

	agent := agentFunc(func(context.Context, string) (string, error) {
		mu.Lock()
		pending = true
		mu.Unlock()
		// Let the checks watcher read the pending state more than once.
		time.Sleep(50 * time.Millisecond)
		return "", os.WriteFile(filepath.Join(jobWorkspace(t, cfg, workspace.Health), "fixed.txt"), []byte("fixed\n"), 0o600)
	})

	health, err := assess(context.Background(), cfg, verdict, agent, head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if health.State != healthRepaired || !SHA(health.Pushed) {
		t.Fatalf("pending checks must not cancel a repair: %+v", health)
	}
	if published := gitOutput(t, origin, "rev-parse", "refs/heads/main"); published != health.Pushed {
		t.Fatalf("branch is at %s, expected the repair %s", published, health.Pushed)
	}
}

// TestPRModeGuardIgnoresAChangedFailureButStopsOnGreen is the narrower policy
// for pull-request repairs: a flaky or different check set on the old revision
// does not throw away the attempt, but a green revision does.
func TestPRModeGuardIgnoresAChangedFailureButStopsOnGreen(t *testing.T) {
	red := &verdict{result: failingBuild()}
	guard := repairGuardFor(red, failureSignature(failingBuild()), false)
	needed, _, err := guard(context.Background(), failingHead)
	if err != nil || !needed {
		t.Fatalf("the same failure must keep a PR repair alive: %v %v", needed, err)
	}
	red.result = Checks{State: healthRed, Failing: []Check{{Name: "lint", Conclusion: "failure"}}}
	needed, _, err = guard(context.Background(), failingHead)
	if err != nil || !needed {
		t.Fatalf("a changed failure abandoned a PR repair: %v %v", needed, err)
	}
	red.result = Checks{State: healthGreen}
	needed, detail, err := guard(context.Background(), failingHead)
	if err != nil || needed {
		t.Fatalf("a green revision did not make the repair obsolete: %v %v", needed, err)
	}
	if !strings.Contains(detail, "now green") {
		t.Fatalf("green detail = %q", detail)
	}
}
