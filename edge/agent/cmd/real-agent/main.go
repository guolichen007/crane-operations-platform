// Command real-agent is the dedicated V2 REAL Edge Agent entrypoint (R-F01 F2 / R-F03 R02).
//
// It is intentionally separate from edge/agent/cmd/agent (V1 simulator).
// Requires an explicit READY configuration file (--config); DRAFT files with null fields fail closed.
// When enableReliable=true, opens the configured ReliableStore (fail-closed if unavailable) and manages
// clean resource teardown on both startup error and shutdown.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
)

func main() {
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
