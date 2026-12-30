package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/store"
	"gpurun/internal/store/filestore"
	"gpurun/internal/store/sqlitestore"
	"gpurun/internal/store/storetest"
)

// A data directory written by the pre-SQLite server is imported on the first start: queued jobs
// stay queued in priority order, running ones become orphans waiting for their worker, history and
// events are intact, and the old directory is renamed (never deleted).
func TestStartImportsLegacyJobsDirectory(t *testing.T) {
	dir := t.TempDir()
	fs, err := filestore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q1 := storetest.Rec("20260101-000001-aaaaaa", 0, pb.JobStatus_QUEUED, 0)
	q2 := storetest.Rec("20260101-000002-bbbbbb", time.Second, pb.JobStatus_QUEUED, 4)
	run := storetest.Rec("20260101-000003-cccccc", 2*time.Second, pb.JobStatus_RUNNING, 0)
	run.WorkerID, run.Info.WorkerName, run.Offered = "w-old", "old-box", true
	done := storetest.Rec("20260101-000004-dddddd", 3*time.Second, pb.JobStatus_SUCCEEDED, 0)
	for _, rec := range []*store.JobRecord{q1, q2, run, done} {
		if _, err := fs.AppendEvent(rec.ID(), 0, []byte(`{"type":"job_state","status":"QUEUED"}`)); err != nil {
			t.Fatal(err)
		}
		if err := fs.PutJob(rec); err != nil {
			t.Fatal(err)
		}
	}
	fs.Close()

	e := newEnv(t, func(c *Config) { c.DataDir, c.Store = dir, StoreSQLite })
	if st := e.get(q1.ID()).Status; st != pb.JobStatus_QUEUED {
		t.Fatalf("%v", st)
	}
	sameIDs(t, "imported queue", e.queueOrder(), []string{q2.ID(), q1.ID()})
	if ji := e.get(run.ID()); ji.Status != pb.JobStatus_RUNNING || ji.WorkerName != "old-box" {
		t.Fatalf("%v", ji)
	}
	if ji := e.get(done.ID()); ji.Status != pb.JobStatus_SUCCEEDED || ji.LastEventSeq != 1 {
		t.Fatalf("%v", ji)
	}
	ents, _ := os.ReadDir(dir)
	var renamed bool
	for _, en := range ents {
		if en.Name() == "jobs" {
			t.Fatal("jobs/ should have been renamed")
		}
		if strings.HasPrefix(en.Name(), "jobs.imported-") {
			renamed = true
		}
	}
	if !renamed {
		t.Fatalf("no jobs.imported-* directory in %v", ents)
	}
	if _, err := os.Stat(filepath.Join(dir, "gpurun.db")); err != nil {
		t.Fatal(err)
	}
	e.restart() // the second start does not import again
	sameIDs(t, "queue after restart", e.queueOrder(), []string{q2.ID(), q1.ID()})
}

func TestCorruptDatabaseStopsTheServerWithAClearError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gpurun.db")
	junk := []byte(strings.Repeat("definitely not sqlite ", 500))
	if err := os.WriteFile(path, junk, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := New(Config{DataDir: dir, WorkerToken: wtok, SubmitToken: stok})
	if err == nil || !errors.Is(err, sqlitestore.ErrCorrupt) || !strings.Contains(err.Error(), "db-check") {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(junk) {
		t.Fatal("the damaged database must be left untouched")
	}
	// an unknown backend is a clear error too
	if _, err := New(Config{DataDir: t.TempDir(), WorkerToken: wtok, SubmitToken: stok, Store: "postgres"}); err == nil || !strings.Contains(err.Error(), "unknown store") {
		t.Fatalf("%v", err)
	}
}

// Two servers on one data directory: the second is refused instead of both writing.
func TestSecondServerOnSameDataDirIsRefused(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Store = StoreSQLite })
	_, err := New(Config{DataDir: e.dir, WorkerToken: wtok, SubmitToken: stok})
	if err == nil || !errors.Is(err, sqlitestore.ErrLocked) {
		t.Fatalf("%v", err)
	}
}
