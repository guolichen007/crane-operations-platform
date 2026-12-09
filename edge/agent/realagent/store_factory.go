package realagent

import (
	"fmt"
	"path/filepath"
	"strings"
)

// OpenReliableStore constructs the configured ReliableStore for the formal CLI and runtime entrypoints (R02).
//   - When EnableReliable is false (M1 diagnostic mode), returns (nil, nil).
//   - When EnableReliable is true, MUST open a concrete qualified store or fail closed (never returns nil, nil).
func OpenReliableStore(cfg Config) (ReliableStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.EnableReliable {
		return nil, nil
	}
	dir := filepath.Join(*cfg.DataDir, *cfg.RuntimeDeviceID)
	backend := strings.ToLower(strings.TrimSpace(cfg.StoreBackend))
	if backend == "" {
		backend = "sqlite"
	}
	switch backend {
	case "file":
		return OpenFileReliableStore(dir, cfg.DiskBudgetBytes)
	case "sqlite":
		return openSQLiteReliableStore(dir, cfg.DiskBudgetBytes)
	default:
		return nil, fmt.Errorf("%w: unsupported storeBackend %q", ErrInvalidConfig, backend)
	}
}

// openSQLiteReliableStore is wired in sqlite_store.go (P-C / R08).
var openSQLiteReliableStore = func(dir string, maxBytes int64) (ReliableStore, error) {
	return nil, fmt.Errorf("%w: sqlite reliable store backend is not compiled in", ErrInvalidConfig)
}
