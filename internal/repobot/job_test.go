package repobot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/toolchain"
)

func boolPtr(value bool) *bool { return &value }

func TestDecodeJobRejectsUnknownFields(t *testing.T) {
	if _, err := decodeJob([]byte(`{"setup":[],"unknown":true}`)); err == nil {
		t.Fatal("unknown job field was accepted")
	}
	if _, err := decodeJob([]byte(`{"setup":[]} {}`)); err == nil {
		t.Fatal("a second JSON value was accepted")
	}
}

func TestApplyJobOverridesOnlyPresentFields(t *testing.T) {
	cfg := testWorkspace(t)
	cfg.Setup = []toolchain.Step{{Uses: "rust"}}
	cfg.Verify = []string{"deployment"}
	cfg.InstructionFiles = []string{"DEPLOY.md"}
	cfg.Release = &ReleaseConfig{Enabled: true}
	cfg.AllowUnverified = true

	cfg.applyJob(Job{})
	if len(cfg.Setup) != 0 {
		t.Fatal("job setup must replace the deployment setup")
	}
	if len(cfg.Verify) != 1 || cfg.Verify[0] != "deployment" {
		t.Fatalf("verify = %v, want the deployment fallback", cfg.Verify)
	}
	if !cfg.Release.Enabled || !cfg.AllowUnverified {
		t.Fatal("absent job fields must leave the deployment values")
	}

	cfg.applyJob(Job{
		Verify:           []string{"cargo", "test"},
		InstructionFiles: []string{"AGENTS.md"},
		Release:          &ReleaseConfig{Enabled: false},
		AllowUnverified:  boolPtr(false),
		RepairMode:       "pr",
	})
	if cfg.Verify[0] != "cargo" || cfg.InstructionFiles[0] != "AGENTS.md" {
		t.Fatalf("job fields did not override: %+v", cfg)
	}
	if cfg.Release.Enabled || cfg.AllowUnverified {
		t.Fatal("explicit job values did not override")
	}
	if cfg.RepairMode != "pr" {
		t.Fatalf("job repair mode = %q", cfg.RepairMode)
	}
}

func TestReadJobFromAnAbsoluteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	if err := os.WriteFile(path, []byte(`{"setup":[{"uses":"rust","with":{"version":"1.85.0"}}],"verify":["cargo","test"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := readJob(context.Background(), checkout{}, "a", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Setup) != 1 || job.Setup[0].Uses != "rust" || job.Verify[0] != "cargo" {
		t.Fatalf("job = %+v", job)
	}
}

func TestReadJobFromGitAtHead(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--initial-branch", "main")
	jobPath := filepath.Join(dir, ".repo-bot.json")
	if err := os.WriteFile(jobPath, []byte(`{"verify":["true"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".repo-bot.json")
	git("commit", "-m", "job")
	head := git("rev-parse", "HEAD")
	clone := checkout{config: Config{Directory: dir}}
	job, err := readJob(context.Background(), clone, head, ".repo-bot.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Verify) != 1 || job.Verify[0] != "true" {
		t.Fatalf("job = %+v", job)
	}
	if _, err := readJob(context.Background(), clone, head, "missing.json"); err == nil {
		t.Fatal("missing job file was accepted")
	}
}

func TestPrepareJobReadsAndRunsTheJob(t *testing.T) {
	source := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = source
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--initial-branch", "main")
	job := `{
  "setup": [{"name": "marker", "run": ["sh", "-c", "printf ok > \"$REPO_BOT_TOOLS_DIR/setup-marker\""]}],
  "verify": ["true"]
}`
	if err := os.WriteFile(filepath.Join(source, ".repo-bot.json"), []byte(job), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".repo-bot.json")
	git("commit", "-m", "job")
	head := git("rev-parse", "HEAD")

	root := t.TempDir()
	cfg := testWorkspace(t)
	cfg.Remote = source
	cfg.Branch = "main"
	cfg.Directory = filepath.Join(root, "checkout")
	cfg.StateDirectory = filepath.Join(root, "state")
	cfg.Job = ".repo-bot.json"
	cfg.Verify = nil

	if err := prepareJob(context.Background(), &cfg, head, nil); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Verify) != 1 || cfg.Verify[0] != "true" {
		t.Fatalf("job verify was not applied: %v", cfg.Verify)
	}
	if cfg.Job != "" || cfg.jobPath != ".repo-bot.json" {
		t.Fatalf("job path was not remembered: Job=%q jobPath=%q", cfg.Job, cfg.jobPath)
	}
	marker := filepath.Join(cfg.StateDirectory, "tools", "setup-marker")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "ok" {
		t.Fatalf("setup marker = %q, %v", data, err)
	}
}
