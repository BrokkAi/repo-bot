// Package toolchain ships canned tool installers and runs the setup steps of a
// repository job.
//
// Setup is a job-defined sequence, like a CI job: a step either uses a canned
// action with inputs (rust with a version, go with a version) or runs a custom
// command. Actions are templates; the job chooses the version, and custom tools
// are ordinary commands. Setup runs once per distinct definition, in the
// checkout, and leaves PATH and environment variables for the agent, verify and
// release duties.
package toolchain

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BrokkAi/repo-bot/internal/filelock"
	"github.com/BrokkAi/repo-bot/internal/osrun"
)

// Step is one setup step in a repository job.
type Step struct {
	// Name labels the step in logs.
	Name string `json:"name,omitempty"`
	// Uses names a canned action. Exactly one of Uses and Run is set.
	Uses string `json:"uses,omitempty"`
	// With supplies action inputs. The only input today is version.
	With map[string]string `json:"with,omitempty"`
	// Run is a custom command, as an argv slice.
	Run []string `json:"run,omitempty"`
	// Env adds environment variables for a custom command. Values may
	// reference the bot's environment as ${NAME}.
	Env map[string]string `json:"env,omitempty"`
	// WorkingDirectory is a directory relative to the checkout.
	WorkingDirectory string `json:"working_directory,omitempty"`
}

// Recipe is one packaged, version-parameterized installer.
type Recipe struct {
	Name           string
	DefaultVersion string
	Script         string
	Paths          []string
	Env            []EnvVar
	// Fingerprint changes when the packaged installer changes, so a fixed
	// tool version still reinstalls after a bot upgrade.
	Fingerprint string
}

// EnvVar maps an environment variable to a path inside a tool's directory.
type EnvVar struct {
	Name string
	Path string
}

//go:embed recipes/*.sh
var recipeFiles embed.FS

var catalog = map[string]Recipe{
	"rust": mustRecipe("rust", "1.99.1", "recipes/rust.sh", []string{"cargo/bin"},
		EnvVar{Name: "RUSTUP_HOME", Path: "rustup"},
		EnvVar{Name: "CARGO_HOME", Path: "cargo"},
	),
	"go": mustRecipe("go", "1.27.1", "recipes/go.sh", []string{"go/bin"}),
}

func mustRecipe(name, version, file string, paths []string, env ...EnvVar) Recipe {
	script, err := recipeFiles.ReadFile(file)
	if err != nil {
		panic(fmt.Sprintf("toolchain recipe %s: %v", name, err))
	}
	sum := sha256.Sum256(script)
	return Recipe{
		Name: name, DefaultVersion: version, Script: string(script), Paths: paths, Env: env,
		Fingerprint: hex.EncodeToString(sum[:]),
	}
}

// Known reports whether name names a packaged action.
func Known(name string) bool {
	_, ok := catalog[name]
	return ok
}

// Names returns the packaged action names in sorted order.
func Names() []string {
	names := make([]string, 0, len(catalog))
	for name := range catalog {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DefaultVersion returns the packaged default version for name.
func DefaultVersion(name string) string {
	return catalog[name].DefaultVersion
}

var toolVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]*$`)

// ValidateSteps checks a job's setup steps before anything runs.
func ValidateSteps(steps []Step) error {
	for index, step := range steps {
		if err := validateStep(step); err != nil {
			return fmt.Errorf("setup step %d: %w", index+1, err)
		}
	}
	return nil
}

func validateStep(step Step) error {
	if step.Uses == "" && len(step.Run) == 0 {
		return errors.New("one of uses or run is required")
	}
	if step.Uses != "" && len(step.Run) > 0 {
		return errors.New("uses and run cannot both be set")
	}
	if step.Uses != "" {
		if !Known(step.Uses) {
			return fmt.Errorf("unknown action %q (packaged: %s)", step.Uses, strings.Join(Names(), ", "))
		}
		for key := range step.With {
			if key != "version" {
				return fmt.Errorf("action %q has no input %q", step.Uses, key)
			}
		}
		if version := step.With["version"]; version != "" && !toolVersionPattern.MatchString(version) {
			return fmt.Errorf("action %q: invalid version %q", step.Uses, version)
		}
		if len(step.Env) > 0 || step.WorkingDirectory != "" {
			return errors.New("env and working_directory belong to run steps")
		}
		return nil
	}
	if strings.TrimSpace(step.Run[0]) == "" {
		return errors.New("empty command")
	}
	for _, arg := range step.Run {
		if strings.ContainsRune(arg, 0) {
			return errors.New("command contains NUL")
		}
	}
	if step.WorkingDirectory != "" && (!filepath.IsLocal(step.WorkingDirectory) || step.WorkingDirectory == ".") {
		return fmt.Errorf("working_directory %q must be a local directory", step.WorkingDirectory)
	}
	for key, value := range step.Env {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, 0) {
			return fmt.Errorf("invalid environment variable %q", key)
		}
	}
	return nil
}

// installTimeout bounds one action or setup step.
const installTimeout = 15 * time.Minute

// Install installs one packaged action at version into dir and returns the
// absolute executable directories and environment variables it contributes.
// An empty version uses the packaged default. It is idempotent.
func Install(ctx context.Context, name, version, dir string, log *slog.Logger) ([]string, map[string]string, error) {
	return install(ctx, name, version, dir, catalog, runCommand, log)
}

type runner func(context.Context, string, map[string]string, []string) error

func install(ctx context.Context, name, version, dir string, recipes map[string]Recipe, run runner, log *slog.Logger) ([]string, map[string]string, error) {
	recipe, ok := recipes[name]
	if !ok {
		return nil, nil, fmt.Errorf("unknown action %q (packaged: %s)", name, strings.Join(recipeNames(recipes), ", "))
	}
	if version == "" {
		version = recipe.DefaultVersion
	}
	if !toolVersionPattern.MatchString(version) {
		return nil, nil, fmt.Errorf("action %q: invalid version %q", name, version)
	}
	if dir == "" {
		return nil, nil, errors.New("toolchain directory is required")
	}
	installDir := filepath.Join(dir, name, version)
	marker := filepath.Join(installDir, ".installed")
	installedValue := version + ":" + recipe.Fingerprint
	paths := make([]string, 0, len(recipe.Paths))
	for _, p := range recipe.Paths {
		paths = append(paths, filepath.Join(installDir, p))
	}
	values := make(map[string]string, len(recipe.Env))
	for _, item := range recipe.Env {
		values[item.Name] = filepath.Join(installDir, item.Path)
	}
	if recipeInstalled(marker, installDir, installedValue, recipe.Paths) {
		return paths, values, nil
	}
	if log != nil {
		log.Info("Installing tool", "tool", name, "version", version, "directory", installDir)
	}
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("create %s directory: %w", name, err)
	}
	env := map[string]string{
		"REPO_BOT_TOOLS_DIR":    dir,
		"REPO_BOT_TOOL_DIR":     installDir,
		"REPO_BOT_TOOL_VERSION": version,
	}
	installCtx, cancel := context.WithTimeout(ctx, installTimeout)
	err := run(installCtx, installDir, env, []string{"/bin/sh", "-c", recipe.Script})
	cancel()
	if err != nil {
		return nil, nil, fmt.Errorf("install tool %s: %w", name, err)
	}
	if err := os.WriteFile(marker, []byte(installedValue), 0o644); err != nil {
		return nil, nil, fmt.Errorf("record %s installation: %w", name, err)
	}
	return paths, values, nil
}

func recipeInstalled(marker, dir, installedValue string, paths []string) bool {
	value, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(value)) != installedValue {
		return false
	}
	for _, p := range paths {
		info, err := os.Stat(filepath.Join(dir, p))
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func recipeNames(recipes map[string]Recipe) []string {
	names := make([]string, 0, len(recipes))
	for name := range recipes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RunSetup runs a job's setup steps. workspace is the clean checkout the
// commands run in; dir is the persistent tools directory. It returns the
// environment the job adds (PATH plus exported variables). Steps are skipped
// when the definition and any local scripts it references are unchanged.
func RunSetup(ctx context.Context, steps []Step, workspace, dir string, log *slog.Logger) (map[string]string, error) {
	return runSetup(ctx, steps, workspace, dir, runCommand, log)
}

func runSetup(ctx context.Context, steps []Step, workspace, dir string, run runner, log *slog.Logger) (map[string]string, error) {
	if len(steps) == 0 {
		return nil, nil
	}
	if err := ValidateSteps(steps); err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, errors.New("toolchain directory is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create toolchain directory: %w", err)
	}
	unlock, err := lock(ctx, filepath.Join(dir, ".lock"))
	if err != nil {
		return nil, err
	}
	defer unlock()

	pathFile := filepath.Join(dir, "setup.path")
	envFile := filepath.Join(dir, "setup.env")
	fingerprint := stepsFingerprint(steps, workspace)
	marker := filepath.Join(dir, ".setup")
	cached := false
	if value, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(value)) == fingerprint {
		if _, err := os.Stat(pathFile); err == nil {
			if _, err := os.Stat(envFile); err == nil {
				cached = true
			}
		}
	}
	if !cached {
		if err := os.WriteFile(pathFile, nil, 0o644); err != nil {
			return nil, fmt.Errorf("reset setup PATH file: %w", err)
		}
		if err := os.WriteFile(envFile, nil, 0o644); err != nil {
			return nil, fmt.Errorf("reset setup environment file: %w", err)
		}
	}

	var (
		actionPaths []string
		filePaths   []string
		values      = make(map[string]string)
		fileEnv     map[string]string
	)
	for index, step := range steps {
		if step.Uses != "" {
			version := step.With["version"]
			toolPaths, toolEnv, err := Install(ctx, step.Uses, version, dir, log)
			if err != nil {
				return nil, err
			}
			actionPaths = append(actionPaths, toolPaths...)
			for key, value := range toolEnv {
				values[key] = value
			}
			continue
		}
		if cached {
			continue
		}
		filePaths, fileEnv, err = readSetupFiles(pathFile, envFile)
		if err != nil {
			return nil, err
		}
		env := setupEnv(dir, pathFile, envFile, append(append([]string(nil), actionPaths...), filePaths...), values, fileEnv)
		workDir := workspace
		if step.WorkingDirectory != "" {
			workDir = filepath.Join(workspace, step.WorkingDirectory)
		}
		for key, value := range step.Env {
			env[key] = os.Expand(value, os.Getenv)
		}
		if log != nil {
			label := step.Name
			if label == "" {
				label = strings.Join(step.Run, " ")
			}
			log.Info("Running job setup step", "step", index+1, "name", label)
		}
		stepCtx, cancel := context.WithTimeout(ctx, installTimeout)
		err := run(stepCtx, workDir, env, step.Run)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("run setup step %d: %w", index+1, err)
		}
	}
	filePaths, fileEnv, err = readSetupFiles(pathFile, envFile)
	if err != nil {
		return nil, err
	}
	if !cached {
		if err := os.WriteFile(marker, []byte(fingerprint), 0o644); err != nil {
			return nil, fmt.Errorf("record job setup: %w", err)
		}
	}
	return setupEnv(dir, pathFile, envFile, append(actionPaths, filePaths...), values, fileEnv), nil
}

// setupEnv builds the environment a setup step and the bot's duties receive.
// Only the variables the job declared are exposed; the bot's process
// environment is not inherited wholesale.
func setupEnv(dir, pathFile, envFile string, paths []string, values, fileEnv map[string]string) map[string]string {
	path := append(append([]string(nil), paths...), withoutToolPaths(os.Getenv("PATH"), dir)...)
	env := map[string]string{
		"PATH":               strings.Join(path, string(os.PathListSeparator)),
		"HOME":               os.Getenv("HOME"),
		"TMPDIR":             os.Getenv("TMPDIR"),
		"LANG":               os.Getenv("LANG"),
		"REPO_BOT_TOOLS_DIR": dir,
		"REPO_BOT_PATH":      pathFile,
		"REPO_BOT_ENV":       envFile,
	}
	for key, value := range values {
		env[key] = value
	}
	for key, value := range fileEnv {
		env[key] = value
	}
	return env
}

func readSetupFiles(pathFile, envFile string) ([]string, map[string]string, error) {
	var paths []string
	pathData, err := os.ReadFile(pathFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read setup PATH file: %w", err)
	}
	for _, line := range strings.Split(string(pathData), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			paths = append(paths, line)
		}
	}
	values := make(map[string]string)
	envData, err := os.ReadFile(envFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read setup environment file: %w", err)
	}
	for number, line := range strings.Split(string(envData), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			return nil, nil, fmt.Errorf("setup environment line %d is not KEY=VALUE", number+1)
		}
		values[key] = value
	}
	return paths, values, nil
}

func stepsFingerprint(steps []Step, workspace string) string {
	type fingerprint struct {
		Steps   []Step            `json:"steps"`
		Scripts map[string]string `json:"scripts,omitempty"`
	}
	normalized := make([]Step, len(steps))
	for index, step := range steps {
		normalized[index] = step
		if step.Uses != "" {
			copy := make(map[string]string, len(step.With)+1)
			for key, value := range step.With {
				copy[key] = value
			}
			if copy["version"] == "" {
				copy["version"] = DefaultVersion(step.Uses)
			}
			normalized[index].With = copy
		}
	}
	scripts := make(map[string]string)
	for _, step := range steps {
		if len(step.Run) == 0 {
			continue
		}
		base := workspace
		if step.WorkingDirectory != "" {
			base = filepath.Join(workspace, step.WorkingDirectory)
		}
		for _, arg := range step.Run {
			if arg == "" || strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") {
				continue
			}
			path := arg
			if !filepath.IsAbs(path) {
				path = filepath.Join(base, path)
			}
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(data)
			scripts[path] = hex.EncodeToString(sum[:])
		}
	}
	encoded, _ := json.Marshal(fingerprint{Steps: normalized, Scripts: scripts})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// withoutToolPaths drops paths under dir so a second setup run does not
// prepend the same directories again.
func withoutToolPaths(value, dir string) []string {
	root := filepath.Clean(dir)
	prefix := root + string(os.PathSeparator)
	var paths []string
	for _, entry := range filepath.SplitList(value) {
		if entry == "" {
			continue
		}
		absolute, err := filepath.Abs(entry)
		if err == nil && (absolute == root || strings.HasPrefix(absolute, prefix)) {
			continue
		}
		paths = append(paths, entry)
	}
	return paths
}

// lock waits for the directory lock so concurrent runs set up one at a time.
func lock(ctx context.Context, path string) (func() error, error) {
	for {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open toolchain lock: %w", err)
		}
		err = filelock.TryLock(file)
		if err == nil {
			return func() error {
				defer file.Close()
				return filelock.Unlock(file)
			}, nil
		}
		file.Close()
		if !errors.Is(err, filelock.ErrLocked) {
			return nil, fmt.Errorf("lock toolchain directory: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// runCommand runs one recipe or setup command with exactly the environment it
// was given, not the bot's process environment.
func runCommand(ctx context.Context, dir string, env map[string]string, args []string) error {
	if len(args) == 0 {
		return errors.New("empty command")
	}
	cmd := osrun.StartCommand(ctx, dir, args, nil)
	cmd.Env = environmentList(env)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, truncate(string(output), 2000))
	}
	return nil
}

func environmentList(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		values = append(values, key+"="+env[key])
	}
	return values
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[len(text)-limit:]
}
