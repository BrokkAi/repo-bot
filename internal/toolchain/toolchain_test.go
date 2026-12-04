package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fakeScript = "install fake"

func fakeRunner(calls *int) runner {
	return func(_ context.Context, dir string, env map[string]string, args []string) error {
		*calls++
		if len(args) != 3 || args[0] != "/bin/sh" || args[1] != "-c" || args[2] != fakeScript {
			return errors.New("unexpected recipe command")
		}
		if env["REPO_BOT_TOOLS_DIR"] == "" || env["REPO_BOT_TOOL_VERSION"] == "" {
			return errors.New("installer environment is incomplete")
		}
		return os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	}
}

func fakeCatalog(version string) map[string]Recipe {
	return map[string]Recipe{
		"fake": {
			Name: "fake", DefaultVersion: version, Script: fakeScript, Paths: []string{"bin"},
			Env: []EnvVar{{Name: "FAKE_HOME", Path: "home"}},
		},
	}
}

func TestInstallUsesTheJobVersion(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	paths, env, err := install(context.Background(), "fake", "2.0", dir, fakeCatalog("1.0"), fakeRunner(&calls), nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("runner calls = %d, want 1", calls)
	}
	want := filepath.Join(dir, "fake", "2.0", "bin")
	if len(paths) != 1 || paths[0] != want {
		t.Fatalf("paths = %v, want %q", paths, want)
	}
	if got, want := env["FAKE_HOME"], filepath.Join(dir, "fake", "2.0", "home"); got != want {
		t.Fatalf("FAKE_HOME = %q, want %q", got, want)
	}
	marker, err := os.ReadFile(filepath.Join(dir, "fake", "2.0", ".installed"))
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(marker)), "2.0:") {
		t.Fatalf("marker = %q, %v", marker, err)
	}
}

func TestInstallDefaultsTheVersion(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	paths, _, err := install(context.Background(), "fake", "", dir, fakeCatalog("1.0"), fakeRunner(&calls), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "fake", "1.0", "bin"); len(paths) != 1 || paths[0] != want {
		t.Fatalf("paths = %v, want %q", paths, want)
	}
}

func TestInstallSkipsAnInstalledTool(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	run := fakeRunner(&calls)
	for range 2 {
		if _, _, err := install(context.Background(), "fake", "1.0", dir, fakeCatalog("1.0"), run, nil); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("runner calls = %d, want one installation", calls)
	}
}

func TestInstallRejectsUnknownAction(t *testing.T) {
	_, _, err := install(context.Background(), "missing", "", t.TempDir(), fakeCatalog("1.0"), fakeRunner(new(int)), nil)
	if err == nil || !strings.Contains(err.Error(), "unknown action") {
		t.Fatalf("err = %v, want unknown action", err)
	}
}

func TestValidateSteps(t *testing.T) {
	valid := []Step{
		{Uses: "rust", With: map[string]string{"version": "1.85.0"}},
		{Name: "custom", Run: []string{"sh", "-c", "true"}, WorkingDirectory: "scripts"},
	}
	if err := ValidateSteps(valid); err != nil {
		t.Fatalf("valid steps: %v", err)
	}
	cases := map[string][]Step{
		"both":         {{Uses: "rust", Run: []string{"true"}}},
		"unknown":      {{Uses: "missing"}},
		"bad version":  {{Uses: "rust", With: map[string]string{"version": "../x"}}},
		"empty run":    {{Run: []string{}}},
		"bad work dir": {{Run: []string{"true"}, WorkingDirectory: "../x"}},
		"bad env":      {{Run: []string{"true"}, Env: map[string]string{"A=B": "x"}}},
	}
	for name, steps := range cases {
		if err := ValidateSteps(steps); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}

func TestRunSetupAppliesPathAndEnvironment(t *testing.T) {
	workspace := t.TempDir()
	tools := t.TempDir()
	steps := []Step{
		{
			Name: "custom tool",
			Run: []string{"sh", "-c", `
mkdir -p "$REPO_BOT_TOOLS_DIR/custom/bin"
printf '%s\n' "$REPO_BOT_TOOLS_DIR/custom/bin" >> "$REPO_BOT_PATH"
printf '%s\n' "CUSTOM_HOME=$REPO_BOT_TOOLS_DIR/custom" >> "$REPO_BOT_ENV"
`},
		},
	}
	env, err := RunSetup(context.Background(), steps, workspace, tools, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(tools, "custom", "bin")
	if !strings.HasPrefix(env["PATH"], wantPath+string(os.PathListSeparator)) {
		t.Fatalf("PATH = %q, want it to start with %q", env["PATH"], wantPath)
	}
	if got, want := env["CUSTOM_HOME"], filepath.Join(tools, "custom"); got != want {
		t.Fatalf("CUSTOM_HOME = %q, want %q", got, want)
	}
	if env["REPO_BOT_TOOLS_DIR"] != tools {
		t.Fatalf("REPO_BOT_TOOLS_DIR = %q, want %q", env["REPO_BOT_TOOLS_DIR"], tools)
	}
}

func TestRunSetupSkipsUnchangedSteps(t *testing.T) {
	workspace := t.TempDir()
	tools := t.TempDir()
	counter := filepath.Join(tools, "count")
	steps := []Step{{
		Run: []string{"sh", "-c", `printf x >> "$REPO_BOT_TOOLS_DIR/count"`},
	}}
	for range 2 {
		if _, err := RunSetup(context.Background(), steps, workspace, tools, nil); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "x" {
		t.Fatalf("counter = %q, want one setup run", data)
	}
}

func TestRunSetupRerunsChangedSteps(t *testing.T) {
	workspace := t.TempDir()
	tools := t.TempDir()
	counter := filepath.Join(tools, "count")
	step := func(word string) []Step {
		return []Step{{Run: []string{"sh", "-c", `printf ` + word + ` >> "$REPO_BOT_TOOLS_DIR/count"`}}}
	}
	if _, err := RunSetup(context.Background(), step("a"), workspace, tools, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := RunSetup(context.Background(), step("b"), workspace, tools, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ab" {
		t.Fatalf("counter = %q, want both definitions to run", data)
	}
}

func TestRunSetupHashesLocalScripts(t *testing.T) {
	workspace := t.TempDir()
	tools := t.TempDir()
	script := filepath.Join(workspace, "install.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf a >> \"$REPO_BOT_TOOLS_DIR/count\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	steps := []Step{{Run: []string{"sh", "./install.sh"}}}
	for range 2 {
		if _, err := RunSetup(context.Background(), steps, workspace, tools, nil); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(tools, "count"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "a" {
		t.Fatalf("counter = %q, want the unchanged script to run once", data)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf b >> \"$REPO_BOT_TOOLS_DIR/count\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := RunSetup(context.Background(), steps, workspace, tools, nil); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(tools, "count"))
	if string(data) != "ab" {
		t.Fatalf("counter = %q, want a changed script to rerun", data)
	}
}

func TestRunSetupDoesNotInheritTheBotEnvironment(t *testing.T) {
	workspace := t.TempDir()
	tools := t.TempDir()
	t.Setenv("REPO_BOT_TEST_SECRET", "secret")
	steps := []Step{{Run: []string{"sh", "-c", `test -z "${REPO_BOT_TEST_SECRET:-}"`}}}
	if _, err := RunSetup(context.Background(), steps, workspace, tools, nil); err != nil {
		t.Fatalf("setup inherited an undeclared secret: %v", err)
	}
	steps = []Step{{Run: []string{"sh", "-c", `test "$REPO_BOT_TEST_SECRET" = secret`}, Env: map[string]string{"REPO_BOT_TEST_SECRET": "${REPO_BOT_TEST_SECRET}"}}}
	if _, err := RunSetup(context.Background(), steps, workspace, tools, nil); err != nil {
		t.Fatalf("declared secret was not passed: %v", err)
	}
}

func TestRunSetupReportsAFailingStep(t *testing.T) {
	_, err := RunSetup(context.Background(), []Step{{Run: []string{"sh", "-c", "exit 3"}}}, t.TempDir(), t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "run setup step 1") {
		t.Fatalf("err = %v, want a step failure", err)
	}
}

func TestRunSetupWithoutStepsDoesNothing(t *testing.T) {
	env, err := RunSetup(context.Background(), nil, t.TempDir(), t.TempDir(), nil)
	if err != nil || env != nil {
		t.Fatalf("RunSetup(nil) = %v, %v; want nil, nil", env, err)
	}
}

func TestCatalogNames(t *testing.T) {
	if !Known("rust") || !Known("go") {
		t.Fatalf("packaged actions are missing: %v", Names())
	}
	if Known("missing") {
		t.Fatal("Known reported an unknown action")
	}
}
