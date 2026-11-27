package acpcli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/providers"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
)

// Main is the CLI entrypoint for `unreal-agent-runner acp`.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return RunMain(ctx, args, os.Getenv, os.Stdin, os.Stdout, os.Stderr, providers.Default())
}

// RunMain parses flags and serves ACP v1 over stdio.
// All diagnostic output and errors go exclusively to stderr so stdout stays strictly JSON-RPC.
func RunMain(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	input io.Reader,
	output io.Writer,
	stderr io.Writer,
	availableProviders []providers.Provider,
) int {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	name := filepath.Base(os.Args[0]) + " acp"
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)

	providerFlag := flags.String("provider", "", "pin provider name (defaults to exposing all configured providers as <provider>/<model>)")
	modelFlag := flags.String("model", "", "default model ID")
	effortFlag := flags.String("effort", "", "default reasoning effort: low, medium, high, xhigh, max")
	baseURLFlag := flags.String("base-url", "", "override provider base URL")
	sessionDirFlag := flags.String("session-directory", "", "directory containing persisted session files")
	maxAttemptsFlag := flags.Int("max-attempts", 0, "max LLM request attempts (defaults to UNREAL_HARNESS_LLM_MAX_ATTEMPTS or 5)")
	heartbeatFlag := flags.Duration("tool-heartbeat-interval", 10*time.Minute, "tool-wait heartbeat interval (0 disables)")
	permissionModeFlag := flags.String("permission-mode", modeFullAccess, "default permission mode: full or ask")
	dagFlag := flags.Bool("dag", true, "enable the DAG task decomposition tool")

	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, `Run Unreal Agent as an Agent Client Protocol (ACP) v1 JSON-RPC 2.0 server over stdio.

Usage:
  %s [options]

Options:
`, name)
		flags.PrintDefaults()
	}

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "%s: unexpected positional arguments\n", name)
		return 1
	}

	maxAttempts := *maxAttemptsFlag
	if maxAttempts == 0 {
		if raw := strings.TrimSpace(getenv("UNREAL_HARNESS_LLM_MAX_ATTEMPTS")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: parse UNREAL_HARNESS_LLM_MAX_ATTEMPTS: %v\n", name, err)
				return 1
			}
			maxAttempts = parsed
		} else {
			maxAttempts = responsesapi.DefaultMaxAttempts
		}
	}
	if maxAttempts <= 0 {
		_, _ = fmt.Fprintf(stderr, "%s: max-attempts must be positive\n", name)
		return 1
	}

	err := Serve(ctx, input, output, stderr, Options{
		Provider:              *providerFlag,
		Model:                 *modelFlag,
		Effort:                *effortFlag,
		BaseURL:               *baseURLFlag,
		SessionDirectory:      *sessionDirFlag,
		MaxAttempts:           maxAttempts,
		ToolHeartbeatInterval: *heartbeatFlag,
		PermissionMode:        *permissionModeFlag,
		EnableDAG:             *dagFlag,
		Providers:             availableProviders,
		Getenv:                getenv,
		Version:               "0.4.2",
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}
