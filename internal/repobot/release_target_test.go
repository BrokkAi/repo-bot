package repobot

import (
	"context"
	"errors"
	"testing"
)

func TestFirstGreenSkipsPendingAndRedRevisions(t *testing.T) {
	states := map[string]string{
		"head":    healthPending,
		"parent":  healthRed,
		"older":   healthGreen,
		"older-2": healthGreen,
	}
	reader := checkReaderFunc(func(_ context.Context, revision string) (Checks, error) {
		return Checks{State: states[revision]}, nil
	})
	got, err := firstGreen(context.Background(), []string{"head", "parent", "older", "older-2"}, reader)
	if err != nil {
		t.Fatal(err)
	}
	if got != "older" {
		t.Fatalf("firstGreen = %q, want older", got)
	}
}

func TestFirstGreenStopsOnUnreadableChecks(t *testing.T) {
	reader := checkReaderFunc(func(context.Context, string) (Checks, error) {
		return Checks{}, errors.New("api unavailable")
	})
	if _, err := firstGreen(context.Background(), []string{"head"}, reader); err == nil {
		t.Fatal("an unreadable verdict must fail the selection, not skip it")
	}
}

func TestReleaseTargetUsesAProvenHead(t *testing.T) {
	reader := checkReaderFunc(func(context.Context, string) (Checks, error) {
		t.Fatal("a green head needs no history walk")
		return Checks{}, nil
	})
	for _, state := range []string{healthGreen, healthUnreported} {
		got, err := releaseTarget(context.Background(), Config{}, reader, "abc123", &BranchHealth{State: state, Head: "abc123"})
		if err != nil {
			t.Fatal(err)
		}
		if got != "abc123" {
			t.Fatalf("releaseTarget(%s) = %q, want the head", state, got)
		}
	}
}
