package releasebot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/testplatform"
)

func discoveryRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	remote := filepath.Join(dir, "published.git")
	source := filepath.Join(dir, "source")
	localGit(t, dir, "init", "--bare", remote)
	localGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")
	localGit(t, dir, "init", "-b", "main", source)
	writeTestFile(t, filepath.Join(source, "README.md"), "project")
	localGit(t, source, "add", ".")
	localGit(t, source, "commit", "-m", "initial")
	localGit(t, source, "remote", "add", "origin", remote)
	localGit(t, source, "push", "origin", "main")
	localGit(t, source, "switch", "-c", "work-in-progress")
	return source, remote
}

func TestDiscoveryDefaultsAndPersistentWorkspace(t *testing.T) {
	source, remote := discoveryRepo(t)
	expectedRemote, err := canonical(remote)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	nested := filepath.Join(source, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(source, "unfinished.txt"), "user edits")
	cfg, err := Discover(context.Background(), nested, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remote != expectedRemote || cfg.Branch != "main" {
		t.Fatalf("should watch remote main, not current feature branch: %+v", cfg)
	}
	if strings.HasPrefix(cfg.Directory, source+string(os.PathSeparator)) {
		t.Fatal("managed checkout is inside user repository")
	}
	if _, err := os.Stat(cfg.Directory); !os.IsNotExist(err) {
		t.Fatal("discovery should not clone or modify repositories")
	}
	again, err := Discover(context.Background(), source, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Directory != again.Directory || cfg.StateDirectory != again.StateDirectory {
		t.Fatal("restart would lose state")
	}
	urlConfig, err := Discover(context.Background(), "file://"+remote, "")
	if err != nil || urlConfig.Branch != "main" {
		t.Fatalf("URL discovery: %+v %v", urlConfig, err)
	}
	other, err := Discover(context.Background(), source, "release/1.x")
	if err != nil {
		t.Fatal(err)
	}
	if other.Branch != "release/1.x" || other.StateDirectory == cfg.StateDirectory {
		t.Fatal("branch override did not get isolated state")
	}
	data, _ := os.ReadFile(filepath.Join(source, "unfinished.txt"))
	if string(data) != "user edits" {
		t.Fatal("discovery changed source checkout")
	}
}
func TestDiscoveryFromCwdAndMissingRemote(t *testing.T) {
	source, _ := discoveryRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Chdir(source)
	if _, err := Discover(context.Background(), "", ""); err != nil {
		t.Fatal(err)
	}
	localGit(t, source, "remote", "remove", "origin")
	if _, err := Discover(context.Background(), "", ""); err == nil || !strings.Contains(err.Error(), "no remote") {
		t.Fatalf("missing remote error: %v", err)
	}
}
func TestAgentFallbackHonorsExplicitCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	testplatform.WriteStubExecutable(t, dir, "npx")
	cfg := DefaultConfig()
	if err := ResolveAgent(&cfg, true); err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Agent.Command, " ") != "npx --yes @agentclientprotocol/codex-acp" {
		t.Fatalf("unexpected fallback %v", cfg.Agent.Command)
	}
	cfg = DefaultConfig()
	if ResolveAgent(&cfg, false) == nil {
		t.Fatal("explicit missing executable was replaced")
	}
	testplatform.WriteStubExecutable(t, dir, "codex-acp")
	cfg = DefaultConfig()
	if err := ResolveAgent(&cfg, true); err != nil || cfg.Agent.Command[0] != "codex-acp" {
		t.Fatalf("installed adapter not preferred: %v", err)
	}
}
