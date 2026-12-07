package repobot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/workspace"
)

func writeFile(path, body string) error { return os.WriteFile(path, []byte(body), 0600) }

// jobWorkspace returns the one workspace of kind for cfg. Tests use it in an
// agent callback to place a file in the checkout the bot handed the agent.
func jobWorkspace(t *testing.T, cfg Config, kind workspace.Kind) string {
	t.Helper()
	root := filepath.Join(workspaceRoot(cfg), string(kind))
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read %s workspaces: %v", kind, err)
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(root, entry.Name()))
		}
	}
	if len(dirs) != 1 {
		t.Fatalf("expected one %s workspace, found %v", kind, dirs)
	}
	return dirs[0]
}
