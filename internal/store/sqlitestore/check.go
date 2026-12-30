package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
)

// Report is the result of Inspect (`gpurun db-check`).
type Report struct {
	Path          string
	SizeBytes     int64
	WALBytes      int64
	SchemaVersion int // PRAGMA user_version of the file
	LatestVersion int // newest schema this build knows
	JournalMode   string
	AutoVacuum    string
	PageCount     int64
	FreePages     int64
	Integrity     []string // PRAGMA integrity_check / quick_check output; ["ok"] when healthy
	FKViolations  int
	Counts        map[string]int64 // rows per table
	JobsByStatus  map[int]int64
	OrphanEvents  int64 // events whose job record is gone (harmless; removed by DeleteJobs normally)
}

// OK reports whether the database is healthy and at a schema this build can use.
func (r *Report) OK() bool {
	return len(r.Integrity) == 1 && r.Integrity[0] == "ok" && r.FKViolations == 0 && r.SchemaVersion <= r.LatestVersion
}

// Inspect examines the database at path without migrating or modifying it (it may be in use by a
// running server). quick selects PRAGMA quick_check instead of the full integrity_check.
func Inspect(ctx context.Context, path string, quick bool) (*Report, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	rep := &Report{Path: path, SizeBytes: st.Size(), LatestVersion: SchemaVersion(), Counts: map[string]int64{}, JobsByStatus: map[int]int64{}}
	if w, err := os.Stat(path + "-wal"); err == nil {
		rep.WALBytes = w.Size()
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "query_only(1)")
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	wrap := (&Store{path: path}).wrapErr
	one := func(dst any, q string) error { return db.QueryRowContext(ctx, q).Scan(dst) }
	if err := one(&rep.SchemaVersion, "PRAGMA user_version"); err != nil {
		return rep, wrap(err)
	}
	var av int
	one(&rep.JournalMode, "PRAGMA journal_mode")
	one(&av, "PRAGMA auto_vacuum")
	rep.AutoVacuum = map[int]string{0: "none", 1: "full", 2: "incremental"}[av]
	one(&rep.PageCount, "PRAGMA page_count")
	one(&rep.FreePages, "PRAGMA freelist_count")
	check := "PRAGMA integrity_check"
	if quick {
		check = "PRAGMA quick_check"
	}
	rows, err := db.QueryContext(ctx, check)
	if err != nil {
		return rep, wrap(err)
	}
	for rows.Next() {
		var line string
		rows.Scan(&line)
		rep.Integrity = append(rep.Integrity, line)
	}
	rows.Close()
	if rep.SchemaVersion == 0 {
		return rep, nil // an empty file: nothing else to look at
	}
	if rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check"); err == nil {
		for rows.Next() {
			rep.FKViolations++
		}
		rows.Close()
	}
	for _, tbl := range []string{"jobs", "events", "job_blobs", "blob_use", "run_history"} {
		var n int64
		if err := one(&n, "SELECT COUNT(*) FROM "+tbl); err != nil {
			if rep.SchemaVersion < rep.LatestVersion || errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return rep, wrap(err)
		}
		rep.Counts[tbl] = n
	}
	if rows, err := db.QueryContext(ctx, "SELECT status, COUNT(*) FROM jobs GROUP BY status"); err == nil {
		for rows.Next() {
			var s int
			var n int64
			rows.Scan(&s, &n)
			rep.JobsByStatus[s] = n
		}
		rows.Close()
	}
	one(&rep.OrphanEvents, "SELECT COUNT(*) FROM (SELECT DISTINCT job_id FROM events WHERE job_id NOT IN (SELECT id FROM jobs))")
	return rep, nil
}

// String renders the report for the terminal.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "database      %s\n", r.Path)
	fmt.Fprintf(&b, "size          %d bytes (+ %d bytes WAL)\n", r.SizeBytes, r.WALBytes)
	fmt.Fprintf(&b, "schema        version %d (this build: %d)\n", r.SchemaVersion, r.LatestVersion)
	fmt.Fprintf(&b, "journal       %s, auto_vacuum %s, %d pages (%d free)\n", r.JournalMode, r.AutoVacuum, r.PageCount, r.FreePages)
	fmt.Fprintf(&b, "integrity     %s\n", strings.Join(r.Integrity, "; "))
	if r.FKViolations > 0 {
		fmt.Fprintf(&b, "foreign keys  %d violation(s)\n", r.FKViolations)
	}
	var tbls []string
	for t := range r.Counts {
		tbls = append(tbls, t)
	}
	sort.Strings(tbls)
	for _, t := range tbls {
		fmt.Fprintf(&b, "rows          %-10s %d\n", t, r.Counts[t])
	}
	var sts []int
	for s := range r.JobsByStatus {
		sts = append(sts, s)
	}
	sort.Ints(sts)
	for _, s := range sts {
		fmt.Fprintf(&b, "jobs          status %-2d    %d\n", s, r.JobsByStatus[s])
	}
	if r.OrphanEvents > 0 {
		fmt.Fprintf(&b, "note          events of %d job(s) without a record\n", r.OrphanEvents)
	}
	return b.String()
}
