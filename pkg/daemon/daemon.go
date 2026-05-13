// Package daemon runs the clusterd network daemon.
// It owns the gRPC listener, state store, and platform network driver.
package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/rajch/clusterd/pkg/network"
	"github.com/rajch/clusterd/pkg/state"
)

const (
	unixSocketPath = "/var/run/clusterd/clusterd.sock" // Linux
	namedPipePath  = `\\.\pipe\clusterd`               // Windows (future)
)

// Run is the daemon entrypoint. It blocks until a signal is received.
func Run() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	if err := run(); err != nil {
		slog.Error("daemon exited with error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// ── State store ───────────────────────────────────────────────────────────
	store, err := state.NewSQLiteStore(stateDBPath())
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	defer store.Close()

	// ── Platform driver ───────────────────────────────────────────────────────
	driver, err := newPlatformDriver()
	if err != nil {
		return fmt.Errorf("init platform driver: %w", err)
	}

	// ── Network manager ───────────────────────────────────────────────────────
	mgr := network.NewManager(store, driver)

	// ── Reconcile existing networks on startup ────────────────────────────────
	if err := mgr.ReconcileAll(ctx); err != nil {
		slog.Warn("reconcile on startup had errors", "err", err)
	}

	// ── IPC listener (gRPC handler registered here in future) ────────────────
	lis, err := listen()
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer lis.Close()

	slog.Info("clusterd listening", "addr", lis.Addr())

	// Block until signal; gRPC server wired in when handler layer is added.
	<-ctx.Done()
	slog.Info("shutting down")
	return nil
}

func stateDBPath() string {
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\clusterd\state.db`
	}
	return "/var/lib/clusterd/state.db"
}

func listen() (net.Listener, error) {
	if runtime.GOOS == "windows" {
		// TODO: replace with named pipe when gRPC handler layer is added.
		return net.Listen("tcp", "127.0.0.1:7843")
	}
	if err := os.MkdirAll("/var/run/clusterd", 0700); err != nil {
		return nil, err
	}
	_ = os.Remove(unixSocketPath)
	return net.Listen("unix", unixSocketPath)
}
