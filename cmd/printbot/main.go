package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dinhdkhoa/printbot/internal/app"
	"github.com/dinhdkhoa/printbot/internal/config"
)

const (
	defaultConfigPath  = "/etc/printbot/config.toml"
	defaultSecretsPath = "/etc/printbot/secrets.env"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	os.Exit(runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	sub := args[0]
	switch sub {
	case "version":
		fmt.Fprintf(stdout, "printbot %s\n", version)
		return 0
	case "selftest":
		cfg, err := parseAndLoadConfig(args[1:], stderr)
		if err != nil {
			fmt.Fprintf(stderr, "selftest failed: %v\n", err)
			return 1
		}
		testCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		res, err := app.Selftest(testCtx, cfg, nil)
		if err != nil {
			fmt.Fprintf(stderr, "selftest failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "selftest ok: bot=@%s printer=%q state=%s formats=%s\n",
			res.BotUsername, res.PrinterName, res.PrinterState, strings.Join(res.Formats, ","))
		return 0
	case "run":
		cfg, err := parseAndLoadConfig(args[1:], stderr)
		if err != nil {
			fmt.Fprintf(stderr, "run failed: %v\n", err)
			return 1
		}
		if err := app.RunWithOptions(ctx, cfg, nil, app.Options{Version: version}); err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(stderr, "run error: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", sub)
		printUsage(stderr)
		return 2
	}
}

func parseAndLoadConfig(args []string, stderr io.Writer) (config.Config, error) {
	cfgDefault := envOrDefault("PRINTBOT_CONFIG", defaultConfigPath)
	secDefault := envOrDefault("PRINTBOT_SECRETS", defaultSecretsPath)

	fs := flag.NewFlagSet("printbot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", cfgDefault, "path to config.toml")
	secPath := fs.String("secrets", secDefault, "path to secrets.env")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, err
	}
	return config.Load(*cfgPath, *secPath)
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: printbot <run|selftest|version> [--config path] [--secrets path]")
}
