// Package cmd implements the clusterdctl command-line interface.
//
// WARNING: this CLI embeds the Manager directly and talks to the SQLite state
// store without going through the daemon. It is intended for local
// testing/debugging only. Do not run it concurrently with a live clusterd
// daemon instance.
package cmd

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/rajch/clusterd/internal/driver"
	"github.com/rajch/clusterd/pkg/network"
	"github.com/rajch/clusterd/pkg/state"
)

var (
	dbPath string
	mgr    *network.Manager
)

var rootCmd = &cobra.Command{
	Use:   "clusterdctl",
	Short: "Control clusterd networks (embedded/debug mode)",
	Long: `clusterdctl — embedded debug CLI for clusterd.

WARNING: This tool embeds the Manager and accesses the SQLite state store
directly. It must not be run while a clusterd daemon is active.`,
	PersistentPreRunE: initManager,
	SilenceUsage:      true,
}

// Execute is the entry point called from main.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&dbPath, "db", defaultDBPath(), "path to clusterd state database")
}

func defaultDBPath() string {
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\clusterd\state.db`
	}
	return "/var/lib/clusterd/state.db"
}

// initManager is called before every command. It opens the store and
// constructs the Manager. The store is intentionally not closed here;
// each command completes and the process exits, so the OS reclaims it.
func initManager(cmd *cobra.Command, args []string) error {
	store, err := state.NewSQLiteStore(dbPath)
	if err != nil {
		return fmt.Errorf("open state store at %s: %w", dbPath, err)
	}

	d, err := driver.New()
	if err != nil {
		return fmt.Errorf("init platform driver: %w", err)
	}

	mgr = network.NewManager(store, d)
	return nil
}

// appContext returns a background context. Commands are short-lived so no
// signal handling is needed here.
func appContext() context.Context {
	return context.Background()
}
