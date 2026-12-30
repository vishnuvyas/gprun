package storetest

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

func wrec(id, worker string, offset time.Duration, st pb.JobStatus, name string, gpu bool) *store.JobRecord {
	r := Rec(id, offset, st, 0)
	r.WorkerID = worker
	r.Spec.Name = name
	r.Spec.Requirements = &pb.Requirements{Gpu: gpu}
	r.Spec.Eta = &pb.EtaFeatures{PackageName: "pkg-" + name}
	return r
}

// testWorkerHistory pins the per-worker history queries of the web dashboard.
func testWorkerHistory(t *testing.T, s store.Store) {
	// worker A: 10 jobs a0..a9 (oldest first), alternating gpu, statuses cycle.
	sts := []pb.JobStatus{pb.JobStatus_SUCCEEDED, pb.JobStatus_FAILED, pb.JobStatus_CANCELED, pb.JobStatus_RUNNING, pb.JobStatus_SUCCEEDED}
	for i := 0; i < 10; i++ {
		must(t, s.PutJob(wrec(fmt.Sprintf("a%d", i), "wA", time.Duration(i)*time.Second, sts[i%5], fmt.Sprintf("Train%d", i), i%2 == 1)))
	}
	must(t, s.PutJob(wrec("b0", "wB", 3*time.Second, pb.JobStatus_SUCCEEDED, "other", false)))
	must(t, s.PutJob(wrec("q0", "", 4*time.Second, pb.JobStatus_QUEUED, "queued", false)))

	idsOf := func(p store.WorkerJobsPage) []string { return ids(p.Records) }
	bp := func(b bool) *bool { return &b }

	p, err := s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA"})
	must(t, err)
	eq(t, "all newest first", idsOf(p), []string{"a9", "a8", "a7", "a6", "a5", "a4", "a3", "a2", "a1", "a0"})
	if p.Total != 10 {
		t.Errorf("total %d", p.Total)
	}
	if p.Records[0].Spec == nil || p.Records[0].Info == nil || p.Records[0].WorkerID != "wA" || p.Records[0].Spec.Name != "Train9" {
		t.Errorf("record not fully populated: %+v", p.Records[0])
	}

	// Keyset pagination: pages of 4 reach every job exactly once.
	var seen []string
	var cur *store.JobCursor
	for pages := 0; pages < 10; pages++ {
		pg, err := s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Limit: 4, Before: cur})
		must(t, err)
		if len(pg.Records) == 0 {
			break
		}
		seen = append(seen, idsOf(pg)...)
		last := pg.Records[len(pg.Records)-1]
		cur = &store.JobCursor{Created: last.Info.Created.AsTime(), ID: last.ID()}
	}
	eq(t, "paged", seen, []string{"a9", "a8", "a7", "a6", "a5", "a4", "a3", "a2", "a1", "a0"})

	// A job inserted while paging (newer than every cursor) does not shift the next page.
	pg1, err := s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Limit: 3})
	must(t, err)
	must(t, s.PutJob(wrec("a10", "wA", time.Hour, pb.JobStatus_SUCCEEDED, "late", false)))
	last := pg1.Records[2]
	pg2, err := s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Limit: 3, Before: &store.JobCursor{Created: last.Info.Created.AsTime(), ID: last.ID()}})
	must(t, err)
	eq(t, "page 2 after concurrent insert", idsOf(pg2), []string{"a6", "a5", "a4"})
	must(t, s.DeleteJobs([]string{"a10"}))

	// Same timestamps: the id breaks the tie, in both directions.
	must(t, s.PutJob(wrec("t1", "wT", 0, pb.JobStatus_SUCCEEDED, "tie", false)))
	must(t, s.PutJob(wrec("t2", "wT", 0, pb.JobStatus_SUCCEEDED, "tie", false)))
	must(t, s.PutJob(wrec("t3", "wT", 0, pb.JobStatus_SUCCEEDED, "tie", false)))
	pt, err := s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wT", Limit: 2})
	must(t, err)
	eq(t, "tie page 1", idsOf(pt), []string{"t3", "t2"})
	pt, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wT", Limit: 2, Before: &store.JobCursor{Created: epoch, ID: "t2"}})
	must(t, err)
	eq(t, "tie page 2", idsOf(pt), []string{"t1"})

	// Filters.
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Statuses: []pb.JobStatus{pb.JobStatus_FAILED, pb.JobStatus_CANCELED}})
	must(t, err)
	eq(t, "status", idsOf(p), []string{"a7", "a6", "a2", "a1"})
	if p.Total != 4 {
		t.Errorf("status total %d", p.Total)
	}
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", GPU: bp(true)})
	must(t, err)
	eq(t, "gpu", idsOf(p), []string{"a9", "a7", "a5", "a3", "a1"})
	if p.Total != 5 {
		t.Errorf("gpu total %d", p.Total)
	}
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", GPU: bp(false), Statuses: []pb.JobStatus{pb.JobStatus_SUCCEEDED}, Limit: 2})
	must(t, err)
	eq(t, "cpu+succeeded", idsOf(p), []string{"a4", "a0"})
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Text: "TRAIN3"})
	must(t, err)
	eq(t, "text on name, case-insensitive", idsOf(p), []string{"a3"})
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Text: "pkg-train7"})
	must(t, err)
	eq(t, "text on package", idsOf(p), []string{"a7"})
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Text: "a5"})
	must(t, err)
	eq(t, "text on id", idsOf(p), []string{"a5"})
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wA", Text: "train", Limit: 3})
	must(t, err)
	if len(p.Records) != 3 || (p.Total != 10 && p.Total != -1) {
		t.Errorf("text paging: %d records, total %d", len(p.Records), p.Total)
	}
	p, err = s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "nobody"})
	must(t, err)
	if len(p.Records) != 0 || p.Total != 0 {
		t.Errorf("unknown worker: %+v", p)
	}
	if _, err := s.QueryWorkerJobs(store.WorkerJobsFilter{}); err == nil {
		t.Error("empty worker id accepted")
	}

	// Totals count finished jobs only and per worker.
	tot, err := s.WorkerTotals()
	must(t, err)
	if got := tot["wA"]; got != (store.WorkerTotals{Succeeded: 4, Failed: 2, Canceled: 2}) {
		t.Errorf("wA totals %+v", got)
	}
	if got := tot["wB"]; got != (store.WorkerTotals{Succeeded: 1}) {
		t.Errorf("wB totals %+v", got)
	}
	if _, ok := tot[""]; ok {
		t.Error("jobs without a worker counted")
	}

	// A status change is visible.
	r := wrec("a3", "wA", 3*time.Second, pb.JobStatus_FAILED, "Train3", true)
	must(t, s.PutJob(r))
	tot, _ = s.WorkerTotals()
	if tot["wA"].Failed != 3 || tot["wA"].Canceled != 2 {
		t.Errorf("after update %+v", tot["wA"])
	}

	// BlobReferenced: package digest (shared by every Rec), an input and an output of a job.
	ref := wrec("r1", "wR", 0, pb.JobStatus_SUCCEEDED, "refs", false)
	ref.Spec.Inputs = []*pb.InputFile{{Path: "in", Blob: &pb.BlobRef{Digest: Digest(77), Size: 1}}}
	ref.Info.Outputs = []*pb.OutputFile{{Path: "out", Blob: &pb.BlobRef{Digest: Digest(78), Size: 1}}}
	must(t, s.PutJob(ref))
	for d, want := range map[string]bool{Digest(1): true, Digest(77): true, Digest(78): true, Digest(79): false} {
		got, err := s.BlobReferenced(d)
		must(t, err)
		if got != want {
			t.Errorf("BlobReferenced(%s) = %v", d[:15], got)
		}
	}

	// Concurrent writers and readers under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_ = s.PutJob(wrec(fmt.Sprintf("c%d-%d", g, i), "wC", time.Duration(i)*time.Millisecond, pb.JobStatus_SUCCEEDED, "c", false))
			}
		}(g)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := s.QueryWorkerJobs(store.WorkerJobsFilter{WorkerID: "wC", Limit: 10}); err != nil {
					t.Error(err)
				}
				if _, err := s.WorkerTotals(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}
