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
	"strings"
	"syscall"

	"github.com/BrokkAi/repo-bot/internal/botapi/botserver"
	repobot "github.com/BrokkAi/repo-bot/internal/repobot"
)

var version = "dev"

func main() {
	args := os.Args[1:]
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
func watch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "", "path to the bot configuration file (required)")
	once := fs.Bool("once", false, "observe once and exit")
	level := fs.String("log-level", "info", "least severe record to log: debug, info, warn or error")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Fprintln(stdout, version)
		return nil
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *config == "" {
		return errors.New("a configuration file is required: pass --config")
	}
	var logLevel slog.Level
	if err := logLevel.UnmarshalText([]byte(*level)); err != nil {
		return fmt.Errorf("invalid log level %q", *level)
	}
	cfg, err := repobot.ReadConfig(*config)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: logLevel})).With("bot", "repo-bot")
	return repobot.Watch(ctx, cfg, log, *once)
}
