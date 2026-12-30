package server

import (
	"fmt"
	"log/slog"
	"path/filepath"

	"gpurun/internal/store"
	"gpurun/internal/store/filestore"
)

// Store backends for Config.Store.
const (
	StoreSQLite = "sqlite"
	StoreFiles  = "files"
)

// DBPath is where the SQLite database lives for a data directory.
func DBPath(dataDir string) string { return filepath.Join(dataDir, "gpurun.db") }

func openStore(cfg Config, log *slog.Logger) (store.Store, error) {
	switch cfg.Store {
	case StoreFiles:
		log.Warn("the files store is deprecated and will be removed; use the default sqlite store")
		st, err := filestore.Open(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("server: open file store: %w", err)
		}
		return st, nil
	}
	return nil, fmt.Errorf("server: unknown store %q", cfg.Store)
}
