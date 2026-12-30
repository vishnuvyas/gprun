package sqlitestore

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/store/storetest"
)

// The per-worker queries must be index range scans (migration 0003), not table scans or sorts.
func TestWorkerQueryPlans(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "gpurun.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 50; i++ {
		r := storetest.Rec(fmt.Sprintf("j%02d", i), time.Duration(i)*time.Second, pb.JobStatus_SUCCEEDED, 0)
		r.WorkerID = "w1"
		if err := s.PutJob(r); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(q string, args ...any) string {
		rows, err := s.rdb.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, detail)
		}
		return strings.Join(out, " | ")
	}
	hist := plan("SELECT "+jobCols+", submitted_at FROM jobs WHERE worker_id = ? AND status IN (?,?) AND (submitted_at < ? OR (submitted_at = ? AND id < ?)) ORDER BY submitted_at DESC, id DESC LIMIT ?",
		"w1", 6, 7, 5, 5, "x", 10)
	if !strings.Contains(hist, "jobs_worker_hist") || strings.Contains(hist, "TEMP B-TREE") || strings.Contains(hist, "SCAN jobs") && !strings.Contains(hist, "USING INDEX") {
		t.Errorf("history plan: %s", hist)
	}
	count := plan("SELECT COUNT(*) FROM jobs WHERE worker_id = ? AND status IN (?,?)", "w1", 6, 7)
	if !strings.Contains(count, "USING COVERING INDEX jobs_worker_status") && !strings.Contains(count, "jobs_worker_status") {
		t.Errorf("count plan: %s", count)
	}
	tot := plan("SELECT worker_id, status, COUNT(*) FROM jobs INDEXED BY jobs_worker_status WHERE worker_id <> '' AND status IN (?, ?, ?) GROUP BY worker_id, status", 6, 7, 8)
	if strings.Contains(tot, "TEMP B-TREE") || !strings.Contains(tot, "INDEX") {
		t.Errorf("totals plan: %s", tot)
	}
}
