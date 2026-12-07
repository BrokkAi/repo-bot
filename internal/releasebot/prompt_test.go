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
		"later commits on the configured branch belong to a later release",
		"Do not open or merge a pull request into the configured release branch during preparation",
		"merged back after publication",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("preflight prompt is missing %q", want)
		}
	}
}

func TestReleasePromptRequiresPostPublicationMergeBack(t *testing.T) {
	cfg := DefaultConfig()
	target := strings.Repeat("a", 40)
	prompt := releasePrompt(cfg, &State{Job: &Job{Phase: "publish", Target: target, WorkBranch: "brb/release-test"}})
	for _, want := range []string{
		"After the release is published and verified",
		"Always include the version bump",
		"leave changes that only apply to this release on the release branch",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("release prompt is missing %q", want)
		}
	}
}
