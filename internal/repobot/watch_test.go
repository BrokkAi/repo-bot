package repobot

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// TestWatchRunsHealthWhileAReleaseIsInFlight is the regression for a release
// that waits hours on CI: the branch-health observation must keep advancing on
// its own cadence, and the release failure must not be written as branch health.
func TestWatchRunsHealthWhileAReleaseIsInFlight(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeGitHub(t, skipInventoryAnswers())
	cfg := inventoryConfig(t)
	cfg.Poll = Duration(20 * time.Millisecond)

	started := make(chan struct{})
	var once sync.Once
	release := func(ctx context.Context, _ Config, _ *slog.Logger) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- watch(ctx, cfg, nil, false, release, nil) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("release duty did not start")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		saved, err := ReadState(cfg)
		if err == nil && saved != nil && len(saved.History) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("branch health did not observe while the release was in flight: saved=%+v err=%v", saved, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("watch returned %v", err)
	}
	saved, err := ReadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range saved.History {
		if o.Error != "" {
			t.Fatalf("release error leaked into branch health: %+v", o)
		}
		if o.Health != healthGreen {
			t.Fatalf("observation from a green branch = %+v", o)
		}
	}
}
