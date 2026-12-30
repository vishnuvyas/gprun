package sqlitestore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/store"
	"gpurun/internal/store/storetest"
)

func factory(t testing.TB, dir string) store.Store {
	t.Helper()
	s, err := Open(filepath.Join(dir, "gpurun.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) { storetest.Run(t, factory) }

func TestCrashChild(t *testing.T) { storetest.CrashChild(t, factory) }

func TestCrashSafety(t *testing.T) { storetest.RunCrash(t, "TestCrashChild", factory, 4) }

func TestQueuedConstant(t *testing.T) {
	if queuedStat != int(pb.JobStatus_QUEUED) {
		t.Fatal("partial index constant out of sync with pb.JobStatus_QUEUED")
	}
	for _, st := range []pb.JobStatus{pb.JobStatus_SUCCEEDED, pb.JobStatus_FAILED, pb.JobStatus_CANCELED} {
		if st < 6 || st > 8 {
			t.Fatalf("terminal status %v outside the 6..8 range hard-coded in PruneFinished", st)
		}
	}
}

func TestPragmasAndSchema(t *testing.T) {
	s := factory(t, t.TempDir()).(*Store)
	defer s.Close()
	get := func(p string) string {
		var v string
		if err := s.rdb.QueryRow("PRAGMA " + p).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if get("journal_mode") != "wal" || get("auto_vacuum") != "2" || get("foreign_keys") != "1" || get("synchronous") != "2" {
		t.Fatalf("journal=%s auto_vacuum=%s fk=%s sync=%s", get("journal_mode"), get("auto_vacuum"), get("foreign_keys"), get("synchronous"))
	}
	if get("busy_timeout") != "5000" {
		t.Fatalf("busy_timeout %s", get("busy_timeout"))
	}
	if get("user_version") != fmt.Sprint(SchemaVersion()) {
		t.Fatalf("schema %s", get("user_version"))
	}
	// the queue index is used for the queue query
	rows, err := s.rdb.Query("EXPLAIN QUERY PLAN SELECT id FROM jobs INDEXED BY jobs_queue WHERE status = 1 ORDER BY priority DESC, submitted_at, id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var a, b, c int
		var d string
		rows.Scan(&a, &b, &c, &d)
		plan.WriteString(d + ";")
	}
	if !strings.Contains(plan.String(), "jobs_queue") || strings.Contains(plan.String(), "TEMP B-TREE") {
		t.Fatalf("queue query plan: %s", plan.String())
	}
}

func TestCorruptDatabaseGivesClearError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gpurun.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("this is not a sqlite database\n", 400)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Open(path, Options{})
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "db-check") || !strings.Contains(err.Error(), path) {
		t.Fatalf("garbage file: %v", err)
	}
	// the file is left alone
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "this is not") {
		t.Fatal("a corrupt database must never be overwritten")
	}

	// a real database with damaged pages
	path2 := filepath.Join(t.TempDir(), "gpurun.db")
	s, err := Open(path2, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		r := storetest.Rec(fmt.Sprintf("j%d", i), 0, pb.JobStatus_QUEUED, 0)
		if err := s.PutJob(r); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	f, err := os.OpenFile(path2, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := f.Stat()
	junk := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, 1024)
	f.WriteAt(junk, 4096) // smash page 2 (schema/btree pages)
	f.WriteAt(junk, fi.Size()/2)
	f.Close()
	rep, err := Inspect(context.Background(), path2, false)
	if err == nil && rep.OK() {
		t.Fatalf("Inspect should flag the damage: %s", rep)
	}
	if s2, err := Open(path2, Options{}); err == nil {
		// opening may succeed if only data pages are damaged; reading them must then fail clearly
		_, lerr := s2.LoadJobs()
		s2.Close()
		if lerr == nil && err == nil && rep != nil && rep.OK() {
			t.Fatal("damage went unnoticed")
		}
	}
}

func TestSecondOpenIsRefused(t *testing.T) {
	dir := t.TempDir()
	s := factory(t, dir)
	defer s.Close()
	_, err := Open(filepath.Join(dir, "gpurun.db"), Options{})
	if runtime.GOOS != "windows" && (!errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "another gpurun")) {
		t.Fatalf("second open: %v", err)
	}
}

func TestWriteLockHeldElsewhereIsReported(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gpurun.db")
	s, err := Open(path, Options{BusyTimeout: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// another process (here: a raw connection) holds the write lock
	other, err := sql.Open("sqlite", dsnPlain(path))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = s.PutJob(storetest.Rec("blocked", 0, pb.JobStatus_QUEUED, 0))
	if !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("PutJob under a foreign write lock: %v", err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("busy timeout not honored")
	}
	// reads are not blocked by the writer lock (WAL)
	if _, err := s.LoadJobs(); err != nil {
		t.Fatalf("read while another connection holds the write lock: %v", err)
	}
	conn.ExecContext(context.Background(), "ROLLBACK")
	conn.Close()
	if err := s.PutJob(storetest.Rec("unblocked", 0, pb.JobStatus_QUEUED, 0)); err != nil {
		t.Fatalf("store did not recover once the lock was released: %v", err)
	}
}

func TestBackupAndInspect(t *testing.T) {
	dir := t.TempDir()
	s := factory(t, dir).(*Store)
	defer s.Close()
	for i := 0; i < 5; i++ {
		must(t, s.PutJob(storetest.Rec(fmt.Sprintf("b%d", i), time.Duration(i), pb.JobStatus_QUEUED, 0)))
		_, err := s.AppendEvent(fmt.Sprintf("b%d", i), 0, []byte(`{}`))
		must(t, err)
	}
	dest := filepath.Join(dir, "backup.db")
	must(t, s.Backup(dest))
	if err := s.Backup(dest); err == nil {
		t.Fatal("backup must refuse to overwrite")
	}
	rep, err := Inspect(context.Background(), dest, false)
	must(t, err)
	if !rep.OK() || rep.Counts["jobs"] != 5 || rep.Counts["events"] != 5 || rep.SchemaVersion != SchemaVersion() {
		t.Fatalf("%s", rep)
	}
	live, err := Inspect(context.Background(), s.Path(), true) // inspecting a live database is fine
	must(t, err)
	if !live.OK() || live.JournalMode != "wal" || live.AutoVacuum != "incremental" {
		t.Fatalf("%s", live)
	}
	b2, err := Open(dest, Options{}) // the backup is a usable database
	must(t, err)
	recs, _ := b2.LoadJobs()
	b2.Close()
	if len(recs) != 5 {
		t.Fatal(len(recs))
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestPruneReleasesSpace(t *testing.T) {
	s := factory(t, t.TempDir()).(*Store)
	defer s.Close()
	payload := bytes.Repeat([]byte("x"), 2000)
	payload[0] = '{'
	for i := 0; i < 100; i++ {
		r := storetest.Rec(fmt.Sprintf("p%03d", i), 0, pb.JobStatus_SUCCEEDED, 0)
		must(t, s.PutJob(r))
		for k := 0; k < 60; k++ {
			s.AppendEvent(r.ID(), 0, payload)
		}
	}
	must(t, s.Sync())
	must(t, s.doRaw(func(db *sql.DB) error { _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); return err }))
	before, _ := os.Stat(s.Path())
	gone, err := s.PruneFinished(time.Now(), 25)
	must(t, err)
	if len(gone) != 100 {
		t.Fatalf("pruned %d", len(gone))
	}
	must(t, s.doRaw(func(db *sql.DB) error { _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); return err }))
	after, _ := os.Stat(s.Path())
	if after.Size() > before.Size()/4 {
		t.Fatalf("file did not shrink after pruning: %d -> %d bytes", before.Size(), after.Size())
	}
}
