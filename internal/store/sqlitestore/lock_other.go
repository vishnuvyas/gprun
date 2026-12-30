//go:build !unix

package sqlitestore

import "os"

// lockFile is a no-op where flock is not available (SQLite's own file locking still applies).
func lockFile(path string) (*os.File, error) { return nil, nil }
