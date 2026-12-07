package repobot

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/toolchain"
)

func TestValidateChecksJobSetup(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Setup = []toolchain.Step{
		{Uses: "rust", With: map[string]string{"version": "1.85.0"}},
		{Run: []string{"sh", "-c", "true"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid job setup should validate: %v", err)
	}
	cfg.Setup = []toolchain.Step{{}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "setup step 1") {
		t.Fatalf("empty setup step error = %v", err)
	}
	cfg.Setup = nil
	cfg.Verify = nil
	cfg.Job = ".repo-bot.json"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a job file may supply verify: %v", err)
	}
	cfg.RepairMode = "pr"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("pr repair mode should validate: %v", err)
	}
	cfg.RepairMode = "sometimes"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "repair_mode") {
		t.Fatalf("invalid repair mode error = %v", err)
	}
}

// Git reports an absolute path for a checkout, so a configuration built from
// relative working directories must be made absolute before the two are
// compared. Otherwise the first repair rejects its own fresh clone.
func TestResolvedMakesRelativeWorkspacePathsAbsolute(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Directory = "relative-checkout"
	cfg.StateDirectory = "relative-state"
	resolved, err := cfg.resolved()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(resolved.Directory) || !filepath.IsAbs(resolved.StateDirectory) {
		t.Fatalf("resolved paths are still relative: %q %q", resolved.Directory, resolved.StateDirectory)
	}
	if want := filepath.Join(resolved.StateDirectory, "workspaces"); resolved.WorkspaceDirectory != want {
		t.Fatalf("workspace directory = %q, want %q", resolved.WorkspaceDirectory, want)
	}
}

func TestWorkspaceDirectoryMustNotOverlapTheManagedCheckoutOrOwnTheState(t *testing.T) {
	root := t.TempDir()
	cfg := testWorkspace(t)
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")

	cfg.WorkspaceDirectory = filepath.Join(cfg.Directory, "jobs")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("workspace inside the managed checkout: %v", err)
	}
	cfg.WorkspaceDirectory = root
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("workspace containing the managed checkout: %v", err)
	}
	cfg.WorkspaceDirectory = cfg.StateDirectory
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "state directory") {
		t.Fatalf("workspace equal to the state directory: %v", err)
	}
	// A workspace root under the state directory is the supported default.
	cfg.WorkspaceDirectory = filepath.Join(cfg.StateDirectory, "workspaces")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default workspace root refused: %v", err)
	}
	// The state directory may not be under the workspace root.
	cfg.StateDirectory = filepath.Join(cfg.WorkspaceDirectory, "state")
	cfg.Directory = filepath.Join(root, "checkout")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "state directory") {
		t.Fatalf("state inside the workspace root: %v", err)
	}
}
