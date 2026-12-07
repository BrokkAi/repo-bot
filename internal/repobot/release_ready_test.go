package repobot

import "testing"

func TestReleaseReadyGatesNewTargets(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{healthGreen, true},
		{healthUnreported, true},
		{healthPending, false},
		{healthRed, false},
		{healthRepaired, false},
		{healthUnrepairable, false},
	} {
		if got := releaseReady(&BranchHealth{State: tc.state}); got != tc.want {
			t.Errorf("releaseReady(%q) = %t, want %t", tc.state, got, tc.want)
		}
	}
	if releaseReady(nil) {
		t.Error("a run with no branch verdict must not freeze a release target")
	}
}
