// Command repo-bot serves the bot over the bot contract's network API, or
// watches one repository on its own.
//
//	repo-bot                       serve the bot contract
//	repo-bot watch --config FILE   observe and repair without a service
//
// Server mode takes its data root, bearer token and listen address from flags
// or the BROKK_BOT_* environment; see internal/botapi/botserver.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/BrokkAi/repo-bot/internal/botapi"
	"github.com/BrokkAi/repo-bot/internal/botapi/botserver"
	repobot "github.com/BrokkAi/repo-bot/internal/repobot"
	"github.com/BrokkAi/repo-bot/internal/toolchain"
	"github.com/BrokkAi/repo-bot/internal/webui"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "toolchain" {
		if err := toolchainCommand(args[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, filepath.Base(os.Args[0])+":", err)
			os.Exit(1)
		}
		return
	}
	if len(args) > 0 && args[0] == "watch" {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := watch(ctx, args[1:], os.Stdout, os.Stderr)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, filepath.Base(os.Args[0])+":", err)
			os.Exit(1)
		}
		return
	}
	botserver.Main(version, repobot.Worker)
}

// watch observes one repository until it is interrupted, or once when --once is
// given. Every observation repairs a failing branch and ships a due release, so
// a standalone watch does everything a service-driven run does.
//
// A repository name and a verification command are enough to start; a
// configuration file is only needed for the parts that cannot be inferred.
func watch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "", "path to a configuration file (instead of --repo and --data)")
	repo := fs.String("repo", "", "repository to work on, as owner/name (needs no configuration file)")
	dataHome := fs.String("data", "", "directory for the checkout and state (default $REPO_BOT_DATA or ~/.local/share/repo-bot)")
	branch := fs.String("branch", "", "branch to cover (default: the repository's default branch)")
	verify := fs.String("verify", "", "command that must pass before a repair is published (quoted arguments are split; no shell expansion)")
	allowUnverified := fs.Bool("allow-unverified", false, "publish repairs without a verification command")
	once := fs.Bool("once", false, "observe once and exit")
	level := fs.String("log-level", "info", "least severe record to log: debug, info, warn or error")
	uiAddress := fs.String("ui-address", "127.0.0.1:8090", "status dashboard listen address; empty disables it")
	uiHTTP := fs.Bool("ui-http", false, "serve the status dashboard over plain HTTP instead of HTTPS (only for loopback or a TLS-terminating proxy)")
	uiCert := fs.String("ui-cert", "", "PEM certificate for the status dashboard (default: a generated self-signed certificate)")
	uiKey := fs.String("ui-key", "", "PEM private key for --ui-cert")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Fprintln(stdout, botapi.BuildVersion(version))
		return nil
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if (*uiCert == "") != (*uiKey == "") {
		return errors.New("--ui-cert and --ui-key must be set together")
	}
	if *uiHTTP && *uiCert != "" {
		return errors.New("--ui-http cannot be combined with --ui-cert or --ui-key")
	}
	if *uiAddress == "" && *uiHTTP {
		return errors.New("--ui-http needs --ui-address")
	}
	if *uiAddress == "" && *uiCert != "" {
		return errors.New("--ui-cert and --ui-key need --ui-address")
	}
	var logLevel slog.Level
	if err := logLevel.UnmarshalText([]byte(*level)); err != nil {
		return fmt.Errorf("invalid log level %q", *level)
	}
	cfg, err := watchConfig(ctx, *config, *repo, *dataHome, *branch, *verify, *allowUnverified)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: logLevel})).With("bot", "repo-bot")
	if *uiAddress != "" {
		// The dashboard is optional: a bind failure is reported, but it must
		// never stop the repository duties.
		changes, stop := repobot.StatusChanged()
		defer stop()
		go func() {
			server := &webui.Server{
				Source: func(ctx context.Context) (any, error) {
					return repobot.StatusSnapshot(ctx, cfg)
				},
				Changes: changes,
				Log:     log,
			}
			err := webui.Serve(ctx, *uiAddress, server, webui.Certificates{
				PlainHTTP: *uiHTTP,
				CertFile:  *uiCert,
				KeyFile:   *uiKey,
			})
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Error("Web UI stopped", "error", err)
			}
		}()
	}
	return repobot.Watch(ctx, cfg, log, *once)
}

// watchConfig assembles a configuration from a file or from a repository name.
// --branch, --verify and --allow-unverified override either source.
func watchConfig(ctx context.Context, file, repo, dataHome, branch, verify string, allowUnverified bool) (repobot.Config, error) {
	var cfg repobot.Config
	if file != "" && repo != "" {
		return cfg, errors.New("--config cannot be combined with --repo")
	}
	if file != "" && dataHome != "" {
		return cfg, errors.New("--config cannot be combined with --data; set the directories in the file")
	}
	command, err := shellWords(verify)
	if err != nil {
		return cfg, fmt.Errorf("--verify: %w", err)
	}
	switch {
	case file != "":
		loaded, err := repobot.ReadConfig(file)
		if err != nil {
			return cfg, err
		}
		cfg = loaded
	case repo != "":
		home := dataHome
		if home == "" {
			var err error
			if home, err = repobot.DataHome(); err != nil {
				return cfg, err
			}
		}
		quick, err := repobot.QuickConfigBranch(ctx, repo, home, branch)
		if err != nil {
			return cfg, err
		}
		cfg = quick
	default:
		return cfg, errors.New("say what to watch: pass --repo owner/name, or --config FILE for a full configuration")
	}
	if branch != "" {
		cfg.Branch = branch
	}
	if verify != "" {
		cfg.Verify = command
	}
	if allowUnverified {
		cfg.AllowUnverified = true
	}
	return cfg, nil
}

// shellWords splits a command line the way a shell would for the common cases,
// so --verify "make check" runs make with check rather than a program named
// "make check". Quoting is handled; expansion is deliberately not.
func shellWords(line string) ([]string, error) {
	var (
		words   []string
		current strings.Builder
		quote   rune
		started bool
		escaped bool
	)
	for _, r := range line {
		switch {
		case escaped:
			// Preserve backslashes before ordinary characters, e.g. in paths.
			special := r == '\\' || r == '"' || (quote == 0 && strings.ContainsRune("' \t", r))
			if !special {
				current.WriteRune('\\')
			}
			current.WriteRune(r)
			escaped, started = false, true
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, started = r, true
		case r == ' ' || r == '\t':
			if started {
				words = append(words, current.String())
				current.Reset()
				started = false
			}
		default:
			current.WriteRune(r)
			started = true
		}
	}
	if escaped {
		return nil, errors.New("trailing escape")
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	if started {
		words = append(words, current.String())
	}
	return words, nil
}

// toolchainCommand exposes the packaged installers for local debugging and for
// setup steps that prefer an explicit command over a uses step.
func toolchainCommand(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: repo-bot toolchain list | install NAME [VERSION]")
	}
	switch args[0] {
	case "list":
		for _, name := range toolchain.Names() {
			fmt.Fprintf(stdout, "%s %s\n", name, toolchain.DefaultVersion(name))
		}
		return nil
	case "install":
		if len(args) < 2 || len(args) > 3 {
			return errors.New("usage: repo-bot toolchain install NAME [VERSION]")
		}
		dir := os.Getenv("REPO_BOT_TOOLS_DIR")
		if dir == "" {
			return errors.New("REPO_BOT_TOOLS_DIR is required (run this from a job setup step)")
		}
		version := ""
		if len(args) == 3 {
			version = args[2]
		}
		paths, env, err := toolchain.Install(context.Background(), args[1], version, dir, nil)
		if err != nil {
			return err
		}
		if file := os.Getenv("REPO_BOT_PATH"); file != "" {
			if err := appendLines(file, paths); err != nil {
				return err
			}
		}
		if file := os.Getenv("REPO_BOT_ENV"); file != "" {
			keys := make([]string, 0, len(env))
			for key := range env {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			lines := make([]string, 0, len(keys))
			for _, key := range keys {
				lines = append(lines, key+"="+env[key])
			}
			if err := appendLines(file, lines); err != nil {
				return err
			}
		}
		for _, path := range paths {
			fmt.Fprintln(stdout, path)
		}
		return nil
	default:
		return fmt.Errorf("unknown toolchain command %q", args[0])
	}
}

func appendLines(path string, lines []string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(file, line); err != nil {
			file.Close()
			return err
		}
	}
	return file.Close()
}
