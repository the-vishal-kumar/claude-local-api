// Command claude-local-api runs a small HTTP service that executes tasks
// against the Claude Code CLI on behalf of local callers.
//
// It is intended for personal, single-user automation. See the README for
// prerequisites (an installed, logged-in Claude Code CLI) and the important
// note about subscription-versus-API-key billing.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/the-vishal-kumar/claude-local-api/src/internal/claude"
	"github.com/the-vishal-kumar/claude-local-api/src/internal/config"
	"github.com/the-vishal-kumar/claude-local-api/src/internal/server"
	"github.com/the-vishal-kumar/claude-local-api/src/internal/workspace"
)

// shutdownTimeout bounds how long graceful shutdown may take.
const shutdownTimeout = 10 * time.Second

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `claude-local-api: a local HTTP API for the Claude Code CLI.

Usage:
  claude-local-api            start the server (configured by environment)
  claude-local-api -version   print the version and exit
  claude-local-api -help      print this help and exit

Common settings (all optional; see README.md for the full list):
  CLAUDE_API_ADDR              listen address (default 127.0.0.1:8787)
  CLAUDE_API_TOKEN             bearer token; required beyond localhost
  CLAUDE_ALLOWED_ROOTS         directories cwd and add_dirs must be inside
  CLAUDE_TASK_TIMEOUT          max duration of one task (default 5m)
  CLAUDE_MAX_CONCURRENT_TASKS  tasks allowed at once (default 4)

Endpoints: POST /v1/run, GET /healthz, GET /docs, GET /openapi.json
`

func main() {
	flag.Usage = func() { fmt.Fprint(flag.CommandLine.Output(), usage) }
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n\n", flag.Arg(0))
		flag.Usage()
		os.Exit(2)
	}
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

// run wires the application together and blocks until the server stops,
// returning any startup or shutdown error. Keeping the body in run (rather
// than main) lets it return errors and makes the flow easy to follow.
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := newLogger(cfg.JSONLogs)
	slog.SetDefault(logger)

	// Warn early if the CLI is missing. The service still starts so the
	// problem surfaces as a clear per-request error rather than a crash.
	if _, err := exec.LookPath(cfg.Bin); err != nil {
		logger.Warn("Claude CLI not found on PATH; tasks will fail until it is installed and logged in",
			"bin", cfg.Bin)
	}

	runner := claude.NewCLIRunner(claude.Options{
		Bin:                   cfg.Bin,
		DefaultCWD:            cfg.DefaultCWD,
		DefaultAllowedTools:   cfg.AllowedTools,
		DefaultPermissionMode: cfg.PermissionMode,
		ExtraArgs:             cfg.ExtraArgs,
		ForceSubscription:     cfg.ForceSubscription,
	})

	wsMgr := workspace.NewManager(workspace.Config{
		Root:           cfg.WorkspaceRoot,
		Keep:           cfg.KeepWorkspace,
		TTL:            cfg.WorkspaceTTL,
		MaxInputFile:   cfg.MaxUploadBytes,
		MaxInputTotal:  cfg.MaxUploadTotalBytes,
		MaxInputFiles:  cfg.MaxInputFiles,
		MaxOutputFile:  cfg.MaxOutputBytes,
		MaxOutputTotal: cfg.MaxOutputTotalBytes,
		MaxOutputFiles: cfg.MaxOutputFiles,
	})
	if removed, err := wsMgr.SweepStale(); err != nil {
		logger.Warn("workspace sweep failed", "error", err)
	} else if removed > 0 {
		logger.Info("swept stale workspaces", "removed", removed)
	}

	srv := server.New(server.Options{
		Runner:                 runner,
		Workspace:              workspaceAdapter{wsMgr},
		Logger:                 logger,
		TaskTimeout:            cfg.TaskTimeout,
		MaxBodyBytes:           cfg.MaxBodyBytes,
		MaxUploadBytes:         cfg.MaxUploadTotalBytes,
		EphemeralWorkspace:     cfg.EphemeralWorkspace,
		APIToken:               cfg.APIToken,
		AllowBypassPermissions: cfg.AllowBypassPermissions,
		AllowedRoots:           cfg.AllowedRoots,
		DefaultCWD:             cfg.DefaultCWD,
		MaxConcurrent:          cfg.MaxConcurrent,
		BodyReadTimeout:        cfg.BodyReadTimeout,
	})

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		// ReadTimeout and WriteTimeout are intentionally unset: agent tasks
		// may run for minutes. The handler bounds the body read itself
		// (CLAUDE_BODY_READ_TIMEOUT) and each task has its own deadline.
	}

	// Stop the context on SIGINT/SIGTERM to trigger graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening",
			"addr", cfg.Addr,
			"version", version,
			"max_concurrent", cfg.MaxConcurrent,
			"force_subscription", cfg.ForceSubscription,
			"permission_mode", cfg.PermissionMode,
			"task_timeout", cfg.TaskTimeout.String(),
			"workspace_root", cfg.WorkspaceRoot,
			"ephemeral_workspace", cfg.EphemeralWorkspace,
		)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	}
}

// workspaceAdapter bridges *workspace.Manager to the server.Workspace
// interface: the manager returns concrete *workspace.Workspace handles, which
// already satisfy server.Run, so the adapter just wraps the return types.
type workspaceAdapter struct{ m *workspace.Manager }

func (a workspaceAdapter) Create() (server.Run, error) {
	w, err := a.m.Create()
	if err != nil {
		return nil, err
	}
	return w, nil
}

func (a workspaceAdapter) Adopt(dir string) (server.Run, error) {
	w, err := a.m.Adopt(dir)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// newLogger returns a slog.Logger writing to stderr in either JSON or text.
func newLogger(jsonLogs bool) *slog.Logger {
	var handler slog.Handler
	if jsonLogs {
		handler = slog.NewJSONHandler(os.Stderr, nil)
	} else {
		handler = slog.NewTextHandler(os.Stderr, nil)
	}
	return slog.New(handler)
}
