package sqlitestore

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
)

// HOW TO ADD A MIGRATION
//
//  1. Create migrations/NNNN_short_name.sql, NNNN being the next number (four digits, no gaps: the
//     files must be exactly 0001..N). Never edit a migration that has shipped; add a new one.
//  2. Write plain SQL (several statements are fine). The runner executes the whole file and the
//     bump of PRAGMA user_version in ONE transaction, so a failing migration leaves the database
//     at the previous version. Do not put BEGIN/COMMIT or PRAGMA user_version in the file.
//  3. New tables/indexes/columns (ALTER TABLE ADD COLUMN) are the easy cases. Changing a column's
//     type or constraints needs SQLite's create-new/copy/drop/rename recipe; keep foreign keys in
//     mind (they are ON, but PRAGMA foreign_keys is a no-op inside a transaction).
//  4. Update Store methods to use the new schema, and extend the conformance suite when the
//     store.Store interface grows.
//  5. Go tests: TestMigrate* in migrate_test.go show how to test a migration against a fake FS.
//
// The files are embedded in the binary; a database newer than the binary is refused with a clear
// error rather than opened (downgrades are not supported; restore a backup instead).

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migration is one numbered schema step.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

var migrationName = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// loadMigrations reads NNNN_name.sql files from dir of fsys, requiring versions 1..N without gaps.
func loadMigrations(fsys fs.FS, dir string) ([]Migration, error) {
	ents, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var ms []Migration
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migration file %q: name must look like 0001_name.sql", e.Name())
		}
		v, _ := strconv.Atoi(m[1])
		b, err := fs.ReadFile(fsys, dir+"/"+e.Name())
		if err != nil {
			return nil, err
		}
		ms = append(ms, Migration{Version: v, Name: m[2], SQL: string(b)})
	}
	sort.Slice(ms, func(a, b int) bool { return ms[a].Version < ms[b].Version })
	for i, m := range ms {
		if m.Version != i+1 {
			return nil, fmt.Errorf("migrations must be numbered 0001..%04d without gaps or duplicates (found %04d at position %d)", len(ms), m.Version, i+1)
		}
	}
	return ms, nil
}

// Migrations are the embedded schema steps.
func Migrations() []Migration {
	ms, err := loadMigrations(migrationFS, "migrations")
	if err != nil {
		panic("sqlitestore: bad embedded migrations: " + err.Error())
	}
	return ms
}

// SchemaVersion is the newest schema version this build knows.
func SchemaVersion() int { return len(Migrations()) }

// migrate brings db to the last of ms, one transaction per step, and returns the version found and
// the version reached.
func migrate(ctx context.Context, db *sql.DB, ms []Migration) (from, to int, err error) {
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&from); err != nil {
		return 0, 0, err
	}
	to = from
	if from > len(ms) {
		return from, to, fmt.Errorf("database schema version %d is newer than this gpurun supports (%d): upgrade gpurun, or restore an older backup", from, len(ms))
	}
	for _, m := range ms[from:] {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return from, to, err
		}
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			tx.Rollback()
			return from, to, fmt.Errorf("migration %04d_%s failed (database left at version %d): %w", m.Version, m.Name, to, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.Version)); err != nil {
			tx.Rollback()
			return from, to, err
		}
		if err := tx.Commit(); err != nil {
			return from, to, fmt.Errorf("migration %04d_%s: commit: %w", m.Version, m.Name, err)
		}
		to = m.Version
	}
	return from, to, nil
}
