package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/repo-bot/internal/botapi/botserver"
	repobot "github.com/BrokkAi/repo-bot/internal/repobot"
)

func TestWatchRequiresAConfiguration(t *testing.T) {
	var out, errOut bytes.Buffer
	err := watch(context.Background(), nil, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("watch without a config: %v", err)
	}
}

func TestWatchRejectsAnUnreadableConfiguration(t *testing.T) {
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{"--config", filepath.Join(t.TempDir(), "missing.json")}, &out, &errOut)
	if err == nil {
		t.Fatal("a missing configuration must be an error")
	}
}

func TestWatchRejectsAnInvalidConfiguration(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "repo-bot.json")
	// No remote: nothing to observe, and the bot must say so rather than run.
	if err := os.WriteFile(config, []byte(`{"branch":"main"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := watch(context.Background(), []string{"--config", config}, &out, &errOut); err == nil {
		t.Fatal("an invalid configuration must be refused")
	}
}

func TestWatchRejectsConflictingSources(t *testing.T) {
	for _, flag := range []string{"--repo", "--data"} {
		args := []string{"--config", "missing.json", flag, "acme/api"}
		err := watch(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "--config") || !strings.Contains(err.Error(), flag) {
			t.Errorf("watch %q: expected a conflict with --config, got %v", args, err)
		}
	}
}

func TestWatchRejectsMalformedVerify(t *testing.T) {
	for _, line := range []string{`run 'unfinished`, `run "unfinished`, `run arg\`} {
		_, err := watchConfig(context.Background(), "", "acme/api", t.TempDir(), "main", line, false)
		if err == nil || !strings.Contains(err.Error(), "--verify") {
			t.Errorf("expected a --verify error for %q, got %v", line, err)
		}
	}
}

func TestWatchVerifyArguments(t *testing.T) {
	line := `run "two words" '' pre'fix' escaped\ space "a\"b" 'C:\dir\' $HOME *.go end\\`
	cfg, err := watchConfig(context.Background(), "", "acme/api", t.TempDir(), "main", line, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"run", "two words", "", "prefix", "escaped space", `a"b`, `C:\dir\`, "$HOME", "*.go", `end\`}
	if !slices.Equal(cfg.Verify, want) {
		t.Errorf("verification command = %q, want %q", cfg.Verify, want)
	}
}

func TestWatchPrintsTheVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := watch(context.Background(), []string{"--version"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Fatal("--version printed nothing")
	}
}

func TestWatchRejectsUnexpectedArguments(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := watch(context.Background(), []string{"--config", "x", "extra"}, &out, &errOut); err == nil {
		t.Fatal("unexpected arguments must be refused")
	}
}

func TestWatchRejectsAHalfConfiguredCertificate(t *testing.T) {
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{
		"--ui-address", "127.0.0.1:8090",
		"--ui-cert", "dashboard.crt",
	}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--ui-key") {
		t.Fatalf("certificate without a key: %v", err)
	}
}

func TestWatchRejectsACertificateWithoutADashboard(t *testing.T) {
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{
		"--ui-address=",
		"--ui-cert", "dashboard.crt",
		"--ui-key", "dashboard.key",
	}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--ui-address") {
		t.Fatalf("certificate without an address: %v", err)
	}
}

func TestWatchServesTheDashboardOnLoopbackByDefault(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := watch(context.Background(), []string{"--help"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), `default "127.0.0.1:8090"`) {
		t.Fatalf("the dashboard does not default to loopback:\n%s", errOut.String())
	}
}

func TestWatchAcceptsAConfiguredCertificatePair(t *testing.T) {
	// With both certificate flags accepted, the missing repository
	// configuration is still the error, not a flag complaint.
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{
		"--ui-address", "127.0.0.1:8090",
		"--ui-cert", "dashboard.crt",
		"--ui-key", "dashboard.key",
	}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("configured certificate pair: %v", err)
	}
}

func TestWatchRejectsPlainHTTPWithACertificate(t *testing.T) {
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{
		"--ui-address", "127.0.0.1:8090",
		"--ui-http",
		"--ui-cert", "dashboard.crt",
		"--ui-key", "dashboard.key",
	}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--ui-http") {
		t.Fatalf("plain HTTP with a certificate: %v", err)
	}
}

func TestWatchRejectsPlainHTTPWithoutADashboard(t *testing.T) {
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{"--ui-address=", "--ui-http"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--ui-address") {
		t.Fatalf("plain HTTP without an address: %v", err)
	}
}

func TestWatchAcceptsPlainHTTP(t *testing.T) {
	// --ui-http uses the default loopback address; the missing repository
	// configuration is still the error, not a flag complaint.
	var out, errOut bytes.Buffer
	err := watch(context.Background(), []string{"--ui-http"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("plain HTTP configuration: %v", err)
	}
}

func TestServerModeStillParsesItsOwnFlags(t *testing.T) {
	// The watch subcommand must not swallow the server's flags: a missing data
	// root is still the server's error, not watch's.
	var out, errOut bytes.Buffer
	err := botserver.Run(context.Background(), nil, version, repobot.Worker, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "data root") {
		t.Fatalf("server mode without a root: %v", err)
	}
}
