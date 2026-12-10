// Command real-agent is the dedicated V2 REAL Edge Agent entrypoint (R-F01 F2 / R-F03 R02 / R-F04 R08).
//
// It is intentionally separate from edge/agent/cmd/agent (V1 simulator).
// Subcommands:
//   - real-agent --config <path>            Run the REAL V2 Edge Agent (DRAFT files fail closed).
//   - real-agent migrate-store --from-file-dir <src> --to-sqlite-dir <dst> [--disk-budget-bytes <n>]
//     Perform auditable lossless offline migration from FileReliableStore to SQLiteReliableStore.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-store" {
		runMigrateStore(os.Args[2:])
		return
	}

	cfgPath := flag.String("config", os.Getenv("REAL_AGENT_CONFIG"), "path to REAL Edge Agent YAML/JSON configuration")
	flag.Parse()

	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "real-agent: --config or REAL_AGENT_CONFIG is required")
		os.Exit(2)
	}
	cfg, cfgSHA, err := realagent.LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "real-agent: config rejected:", err)
		os.Exit(2)
	}
	logger := platform.Logger("real-agent").With("deviceId", *cfg.RuntimeDeviceID, "configSha256", cfgSHA[:12])

	store, err := realagent.OpenReliableStore(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "real-agent: reliable store open failed (fail-closed):", err)
		os.Exit(1)
	}
	if store != nil {
		defer func() {
			if cerr := store.Close(); cerr != nil {
				logger.Warn("reliable store close error", "event", "store_close_error", "err", cerr.Error())
			}
		}()
	}

	agent, err := realagent.NewAgent(cfg, nil, nil, store, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "real-agent: init failed:", err)
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	logger.Info("starting REAL V2 edge agent", "event", "real_agent_start",
		"syntheticFixture", cfg.SyntheticFixture,
		"adapterKind", cfg.AdapterKind,
		"enableReliable", cfg.EnableReliable,
		"storeBackend", cfg.StoreBackend)
	if err := agent.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "real-agent: exited with error:", err)
		os.Exit(1)
	}
}

func runMigrateStore(args []string) {
	fs := flag.NewFlagSet("migrate-store", flag.ExitOnError)
	fromDir := fs.String("from-file-dir", "", "source FileReliableStore directory (read-only; left intact for rollback)")
	toDir := fs.String("to-sqlite-dir", "", "target SQLiteReliableStore directory (must differ from source)")
	budget := fs.Int64("disk-budget-bytes", 64*1024*1024, "disk budget bytes for migration and target SQLite store")
	_ = fs.Parse(args)

	if *fromDir == "" || *toDir == "" {
		fmt.Fprintln(os.Stderr, "real-agent migrate-store: --from-file-dir and --to-sqlite-dir are required")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rep, err := realagent.MigrateFileToSQLite(ctx, *fromDir, *toDir, *budget)
	if err != nil {
		fmt.Fprintln(os.Stderr, "real-agent migrate-store failed (source untouched):", err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		fmt.Fprintln(os.Stderr, "real-agent migrate-store: encode output:", err)
		os.Exit(1)
	}
}
