package releasebot

import (
	"strings"
	"testing"
)

func TestPreflightPromptFreezesTheReleaseTarget(t *testing.T) {
	cfg := DefaultConfig()
	target := strings.Repeat("a", 40)
	prompt := releasePrompt(cfg, &State{Job: &Job{Phase: "preflight", Target: target, WorkBranch: "brb/release-test"}})
	for _, want := range []string{
		`"target": "` + target + `"`,
		"The job target (`job.target`) is frozen",
		"commits that land after it belong to a later release",
		"Do not merge the configured branch merely because it advanced",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("preflight prompt is missing %q", want)
		}
	}
}
