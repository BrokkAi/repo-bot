package repobot

import (
	"path/filepath"
	"testing"
)

// Git reports an absolute path for a checkout, so a configuration built from
// relative working directories must be made absolute before the two are
// compared. Otherwise the first repair rejects its own fresh clone.
func TestResolvedMakesRelativeWorkspacePathsAbsolute(t *testing.T) {
	cfg := workspace(t)
	cfg.Directory = "relative-checkout"
	cfg.StateDirectory = "relative-state"
	resolved, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(resolved.Directory) || !filepath.IsAbs(resolved.StateDirectory) {
		t.Fatalf("resolved paths are still relative: %q %q", resolved.Directory, resolved.StateDirectory)
	}
}
