package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"gpurun/internal/server"
	"gpurun/internal/store/sqlitestore"
)

const dbCheckUsage = `usage: gpurun db-check (--data-dir DIR | --db FILE) [--quick] [--backup-to FILE]
  Inspects the server's SQLite database without modifying it (safe while the server runs):
  schema version, journal mode, PRAGMA integrity_check (--quick: quick_check), foreign keys,
  and row counts. Exit status 1 when the database is damaged or newer than this gpurun.
  --backup-to FILE   also write a consistent compacted copy with VACUUM INTO (FILE must not exist;
                     done after the check, from a read snapshot, so the server keeps working)
`

func cmdDBCheck(args []string, stdout, stderr io.Writer) int {
	fl := newFlagSet("db-check", stderr, dbCheckUsage)
	dataDir := fl.String("data-dir", "", "")
	db := fl.String("db", "", "")
	quick := fl.Bool("quick", false, "")
	backup := fl.String("backup-to", "", "")
	if ok, code := parseFlags(fl, args); !ok {
		return code
	}
	if fl.NArg() > 0 || (*dataDir == "") == (*db == "") {
		return fail(stderr, wrapCmd("db-check", usagef("give exactly one of --data-dir or --db")))
	}
	path := *db
	if path == "" {
		path = server.DBPath(*dataDir)
	}
	ctx := context.Background()
	rep, err := sqlitestore.Inspect(ctx, path, *quick)
	if rep != nil {
		fmt.Fprint(stdout, rep.String())
	}
	if err != nil {
		return fail(stderr, wrapCmd("db-check", err))
	}
	if !rep.OK() {
		fmt.Fprintln(stderr, "gpurun: db-check: the database has problems (see above); restore from a backup or run db-check --backup-to on a copy")
		return 1
	}
	if *backup != "" {
		abs, _ := filepath.Abs(*backup)
		if err := backupDB(ctx, path, abs); err != nil {
			return fail(stderr, wrapCmd("db-check", err))
		}
		st, _ := os.Stat(abs)
		fmt.Fprintf(stdout, "backup        %s (%d bytes)\n", abs, st.Size())
	}
	fmt.Fprintln(stdout, "ok")
	return 0
}

func backupDB(ctx context.Context, path, dest string) error {
	return sqlitestore.BackupFile(path, dest)
}
