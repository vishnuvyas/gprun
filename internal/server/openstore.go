package server

import (
	"fmt"
	"log/slog"
	"path/filepath"

	"gpurun/internal/store"
	"gpurun/internal/store/filestore"
	"gpurun/internal/store/importer"
	"gpurun/internal/store/sqlitestore"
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
	case StoreSQLite:
		path := cfg.DBPath
		if path == "" {
			path = DBPath(cfg.DataDir)
		}
		st, err := sqlitestore.Open(path, sqlitestore.Options{Synchronous: cfg.DBSynchronous, Logger: log})
		if err != nil {
			return nil, fmt.Errorf("server: open database: %w", err)
		}
		// First start after an upgrade: move the old jobs/ directory into the database.
		if importer.Legacy(cfg.DataDir) {
			if _, err := importer.ImportLegacy(cfg.DataDir, st, log, cfg.Now()); err != nil {
				st.Close()
				return nil, fmt.Errorf("server: importing the legacy jobs directory (nothing was deleted; fix the cause and restart, the import resumes): %w", err)
			}
		}
		return st, nil
	}
	return nil, fmt.Errorf("server: unknown store %q (want %q or %q)", cfg.Store, StoreSQLite, StoreFiles)
}
