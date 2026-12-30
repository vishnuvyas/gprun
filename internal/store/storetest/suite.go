// Package storetest is the conformance suite for store.Store backends. Each backend's tests call
// Run (and RunCrash) with a factory; a behavior that is not in this suite is not part of the
// contract.
package storetest

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

// Factory opens (or reopens) a store rooted at dir. Opening the same dir again after Close must see
// everything that was written.
type Factory func(t testing.TB, dir string) store.Store

var epoch = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// Digest returns a valid-looking digest for tests.
func Digest(n int) string { return fmt.Sprintf("sha256:%064x", n) }

// Rec builds a record: job id, created = epoch+offset, status, priority.
func Rec(id string, offset time.Duration, st pb.JobStatus, prio int32) *store.JobRecord {
	created := epoch.Add(offset)
	info := &pb.JobInfo{JobId: id, Status: st, Priority: prio, Created: timestamppb.New(created)}
	switch st {
	case pb.JobStatus_SUCCEEDED, pb.JobStatus_FAILED, pb.JobStatus_CANCELED:
		info.Finished = timestamppb.New(created.Add(time.Minute))
	}
	return &store.JobRecord{
		Info:    info,
		Spec:    &pb.JobSpec{Name: "name-" + id, Package: &pb.BlobRef{Digest: Digest(1), Size: 10}, Priority: prio},
		Attempt: 1, MaxAttempts: 3,
	}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ids(recs []*store.JobRecord) []string {
	var out []string
	for _, r := range recs {
		out = append(out, r.ID())
	}
	return out
}

func eq(t testing.TB, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s: got %v want %v", what, got, want)
	}
}

// Run executes the whole suite.
func Run(t *testing.T, f Factory) {
	open := func(t *testing.T) store.Store {
		t.Helper()
		s := f(t, t.TempDir())
		t.Cleanup(func() { s.Close() })
		return s
	}
	t.Run("CRUD", func(t *testing.T) { testCRUD(t, f) })
	t.Run("WorkerHistory", func(t *testing.T) { testWorkerHistory(t, open(t)) })
	t.Run("Events", func(t *testing.T) { testEvents(t, open(t)) })
	t.Run("EventsBeforeJobRecord", func(t *testing.T) { testEventsBeforeJob(t, f) })
	t.Run("ListFilters", func(t *testing.T) { testList(t, open(t)) })
	t.Run("QueueOrder", func(t *testing.T) { testQueueOrder(t, f) })
	t.Run("Retention", func(t *testing.T) { testRetention(t, open(t)) })
	t.Run("ReferencedDigests", func(t *testing.T) { testDigests(t, open(t)) })
	t.Run("BlobUse", func(t *testing.T) { testBlobUse(t, f) })
	t.Run("Import", func(t *testing.T) { testImport(t, open(t)) })
	t.Run("Concurrent", func(t *testing.T) { testConcurrent(t, open(t)) })
	t.Run("Persistence", func(t *testing.T) { testPersistence(t, f) })
	t.Run("Closed", func(t *testing.T) { testClosed(t, f) })
}

func testCRUD(t *testing.T, f Factory) {
	s := f(t, t.TempDir())
	defer s.Close()
	if _, err := s.GetJob("nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}
	r := Rec("j1", 0, pb.JobStatus_QUEUED, 5)
	r.Spec.Args = []string{"a", "b"}
	r.Spec.Params = map[string]string{"k": "v"}
	r.Spec.Labels = map[string]string{"l": "w"}
	r.Spec.Inputs = []*pb.InputFile{{Path: "in/x", Blob: &pb.BlobRef{Digest: Digest(2), Size: 7}}}
	r.Spec.Requirements = &pb.Requirements{Gpu: true, CpuSlots: 3}
	must(t, s.PutJob(r))
	got, err := s.GetJob("j1")
	must(t, err)
	if !proto.Equal(got.Spec, r.Spec) {
		t.Fatalf("spec: %v vs %v", got.Spec, r.Spec)
	}
	if got.Info.Priority != 5 || got.Info.Status != pb.JobStatus_QUEUED || got.Attempt != 1 || got.MaxAttempts != 3 || got.Events != 0 {
		t.Fatalf("record: %+v %v", got, got.Info)
	}
	if got.Info.Spec != nil {
		t.Fatal("Info.Spec must be nil on read")
	}
	if !got.Info.Created.AsTime().Equal(r.Info.Created.AsTime()) {
		t.Fatal("created lost")
	}

	// update: the scalar state changes, the spec is immutable
	r2 := Rec("j1", 0, pb.JobStatus_RUNNING, 9)
	r2.Spec = r.Spec // the spec is written by the first PutJob; the server never changes it
	r2.WorkerID, r2.Attempt, r2.Offered, r2.Lost, r2.CancelReq = "w1", 4, true, 2, true
	r2.Info.WorkerName = "worker one"
	r2.Info.Outputs = []*pb.OutputFile{{Path: "o", Blob: &pb.BlobRef{Digest: Digest(3), Size: 1}}}
	r2.Info.Slots = &pb.SlotAssignment{CpuSlots: []uint32{1, 2}}
	must(t, s.PutJob(r2))
	got, err = s.GetJob("j1")
	must(t, err)
	if got.Info.Status != pb.JobStatus_RUNNING || got.Info.Priority != 9 || got.WorkerID != "w1" || got.Attempt != 4 ||
		!got.Offered || got.Lost != 2 || !got.CancelReq || got.Info.WorkerName != "worker one" ||
		len(got.Info.Outputs) != 1 || got.Info.Slots.CpuSlots[1] != 2 {
		t.Fatalf("updated: %+v %v", got, got.Info)
	}
	all, err := s.LoadJobs()
	must(t, err)
	if len(all) != 1 || all[0].ID() != "j1" {
		t.Fatalf("load: %v", ids(all))
	}
}

func testEvents(t *testing.T, s store.Store) {
	must(t, s.PutJob(Rec("a", 0, pb.JobStatus_QUEUED, 0)))
	must(t, s.PutJob(Rec("b", time.Second, pb.JobStatus_QUEUED, 0)))
	if _, err := s.ReadEvents("ghost", 0, func(store.Event) error { return nil }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("events of unknown job: %v", err)
	}
	for i := 1; i <= 1200; i++ { // more than one read page
		seq, err := s.AppendEvent("a", uint32(i%4), []byte(fmt.Sprintf(`{"i":%d}`, i)))
		must(t, err)
		if seq != uint64(i) {
			t.Fatalf("seq %d want %d", seq, i)
		}
		if i%100 == 0 {
			if _, err := s.AppendEvent("b", 1, []byte(`{"b":1}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(job string, after uint64) []store.Event {
		var out []store.Event
		last, err := s.ReadEvents(job, after, func(ev store.Event) error { out = append(out, ev); return nil })
		must(t, err)
		if len(out) > 0 && last != out[len(out)-1].Seq {
			t.Fatalf("last %d vs %d", last, out[len(out)-1].Seq)
		}
		return out
	}
	all := read("a", 0)
	if len(all) != 1200 {
		t.Fatalf("got %d events", len(all))
	}
	for i, ev := range all {
		if ev.Seq != uint64(i+1) || ev.Attempt != uint32((i+1)%4) || string(ev.JSON) != fmt.Sprintf(`{"i":%d}`, i+1) {
			t.Fatalf("event %d: %+v %s", i, ev, ev.JSON)
		}
	}
	if tail := read("a", 1190); len(tail) != 10 || tail[0].Seq != 1191 {
		t.Fatalf("tail: %d", len(tail))
	}
	if none := read("a", 1200); len(none) != 0 {
		t.Fatal("nothing after the end")
	}
	if b := read("b", 0); len(b) != 12 {
		t.Fatalf("job b has its own seq space: %d", len(b))
	}
	if n, err := s.EventCount("a"); err != nil || n != 1200 {
		t.Fatalf("count %d %v", n, err)
	}
	// a failing callback stops the replay and reports the last delivered seq
	boom := errors.New("boom")
	var seen int
	last, err := s.ReadEvents("a", 0, func(ev store.Event) error {
		seen++
		if seen == 3 {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) || last != 2 {
		t.Fatalf("callback error: %v last=%d", err, last)
	}
	// the byte payload is stored verbatim, large ones included
	big := bytes.Repeat([]byte("x"), 900<<10)
	big[0] = '{'
	seq, err := s.AppendEvent("b", 0, big)
	must(t, err)
	got := read("b", seq-1)
	if len(got) != 1 || !bytes.Equal(got[0].JSON, big) {
		t.Fatal("large event corrupted")
	}
	// the caller may reuse its buffer right after AppendEvent returns
	buf := []byte(`{"reuse":1}`)
	seq, err = s.AppendEvent("b", 0, buf)
	must(t, err)
	copy(buf, `{"reuse":2}`)
	if got := read("b", seq-1); string(got[0].JSON) != `{"reuse":1}` {
		t.Fatalf("store kept the caller's buffer: %s", got[0].JSON)
	}
	// LoadJobs reports the event counts
	recs, err := s.LoadJobs()
	must(t, err)
	if recs[0].Events != 1200 || recs[1].Events != 14 {
		t.Fatalf("Events: %d %d", recs[0].Events, recs[1].Events)
	}
}

func testEventsBeforeJob(t *testing.T, f Factory) {
	s := f(t, t.TempDir())
	defer s.Close()
	// the server emits a job's first event before it persists the record
	seq, err := s.AppendEvent("early", 0, []byte(`{"type":"job_state"}`))
	must(t, err)
	if seq != 1 {
		t.Fatal(seq)
	}
	must(t, s.PutJob(Rec("early", 0, pb.JobStatus_QUEUED, 0)))
	seq, err = s.AppendEvent("early", 0, []byte(`{"n":2}`))
	must(t, err)
	if seq != 2 {
		t.Fatal(seq)
	}
	r, err := s.GetJob("early")
	must(t, err)
	if r.Events != 2 {
		t.Fatalf("events %d", r.Events)
	}
}

func testList(t *testing.T, s store.Store) {
	sts := []pb.JobStatus{pb.JobStatus_QUEUED, pb.JobStatus_RUNNING, pb.JobStatus_SUCCEEDED, pb.JobStatus_FAILED, pb.JobStatus_QUEUED}
	for i, st := range sts {
		must(t, s.PutJob(Rec(fmt.Sprintf("j%d", i), time.Duration(i)*time.Second, st, 0)))
	}
	list := func(f store.ListFilter) []string {
		recs, err := s.ListJobs(f)
		must(t, err)
		return ids(recs)
	}
	eq(t, "newest first", list(store.ListFilter{}), []string{"j4", "j3", "j2", "j1", "j0"})
	eq(t, "status", list(store.ListFilter{Statuses: []pb.JobStatus{pb.JobStatus_QUEUED}}), []string{"j4", "j0"})
	eq(t, "two statuses", list(store.ListFilter{Statuses: []pb.JobStatus{pb.JobStatus_SUCCEEDED, pb.JobStatus_FAILED}}), []string{"j3", "j2"})
	eq(t, "limit", list(store.ListFilter{Limit: 2}), []string{"j4", "j3"})
	eq(t, "page 2", list(store.ListFilter{Limit: 2, Offset: 2}), []string{"j2", "j1"})
	eq(t, "page 3", list(store.ListFilter{Limit: 2, Offset: 4}), []string{"j0"})
	eq(t, "past the end", list(store.ListFilter{Limit: 2, Offset: 9}), nil)
	eq(t, "name prefix", list(store.ListFilter{NamePrefix: "name-j1"}), []string{"j1"})
	eq(t, "name prefix is case sensitive", list(store.ListFilter{NamePrefix: "NAME-"}), nil)
	eq(t, "prefix and status", list(store.ListFilter{NamePrefix: "name-j", Statuses: []pb.JobStatus{pb.JobStatus_RUNNING}}), []string{"j1"})
	// name prefixes with LIKE wildcards are literal
	r := Rec("w", 10*time.Second, pb.JobStatus_QUEUED, 0)
	r.Spec.Name = "100%_done"
	must(t, s.PutJob(r))
	eq(t, "wildcards are literal", list(store.ListFilter{NamePrefix: "100%_"}), []string{"w"})
	eq(t, "wildcards are literal 2", list(store.ListFilter{NamePrefix: "1%"}), nil)
}

func testQueueOrder(t *testing.T, f Factory) {
	dir := t.TempDir()
	s := f(t, dir)
	// id order is the last tie-breaker; created times are distinct except for q3/q4
	put := func(id string, off time.Duration, prio int32) {
		must(t, s.PutJob(Rec(id, off, pb.JobStatus_QUEUED, prio)))
	}
	put("q1", 1*time.Second, 0)
	put("q2", 2*time.Second, 10)
	put("q3", 3*time.Second, 0)
	put("q4", 3*time.Second, 0)
	put("q5", 5*time.Second, 10)
	put("q6", 6*time.Second, -5)
	put("q7", 7*time.Second, 100)
	must(t, s.PutJob(Rec("run", 0, pb.JobStatus_RUNNING, 1000))) // not queued: never listed
	want := []string{"q7", "q2", "q5", "q1", "q3", "q4", "q6"}
	check := func(s store.Store) {
		recs, err := s.ListJobs(store.ListFilter{Queue: true})
		must(t, err)
		eq(t, "queue order", ids(recs), want)
	}
	check(s)
	// reprioritize: q6 to the top; it keeps its place among equals by submit time
	must(t, s.PutJob(Rec("q6", 6*time.Second, pb.JobStatus_QUEUED, 101)))
	want = []string{"q6", "q7", "q2", "q5", "q1", "q3", "q4"}
	check(s)
	must(t, s.Close())
	s = f(t, dir) // the queue survives a restart in the same order
	defer s.Close()
	check(s)
	recs, err := s.ListJobs(store.ListFilter{Queue: true, Limit: 2})
	must(t, err)
	eq(t, "queue limit", ids(recs), []string{"q6", "q7"})
}

func finishedRec(id string, finished time.Time, st pb.JobStatus) *store.JobRecord {
	r := Rec(id, 0, st, 0)
	r.Info.Finished = timestamppb.New(finished)
	return r
}

func testRetention(t *testing.T, s store.Store) {
	old := epoch.Add(-100 * 24 * time.Hour)
	for i := 0; i < 7; i++ {
		must(t, s.PutJob(finishedRec(fmt.Sprintf("old%d", i), old.Add(time.Duration(i)*time.Second), pb.JobStatus_SUCCEEDED)))
		_, err := s.AppendEvent(fmt.Sprintf("old%d", i), 0, []byte(`{"x":1}`))
		must(t, err)
	}
	must(t, s.PutJob(finishedRec("oldfail", old, pb.JobStatus_FAILED)))
	must(t, s.PutJob(finishedRec("oldcancel", old, pb.JobStatus_CANCELED)))
	must(t, s.PutJob(finishedRec("recent", epoch, pb.JobStatus_SUCCEEDED)))
	must(t, s.PutJob(Rec("live", -200*24*time.Hour, pb.JobStatus_RUNNING, 0))) // ancient but not finished
	must(t, s.PutJob(Rec("queued", -200*24*time.Hour, pb.JobStatus_QUEUED, 0)))
	_, err := s.AppendEvent("live", 0, []byte(`{"x":1}`))
	must(t, err)

	gone, err := s.PruneFinished(epoch.Add(-30*24*time.Hour), 3) // several batches
	must(t, err)
	sort.Strings(gone)
	eq(t, "pruned", gone, []string{"old0", "old1", "old2", "old3", "old4", "old5", "old6", "oldcancel", "oldfail"})
	left, err := s.LoadJobs()
	must(t, err)
	got := ids(left)
	sort.Strings(got)
	eq(t, "remaining", got, []string{"live", "queued", "recent"})
	if _, err := s.GetJob("old0"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("pruned job still there: %v", err)
	}
	if _, err := s.ReadEvents("old0", 0, func(store.Event) error { return nil }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("events of a pruned job: %v", err)
	}
	if n, _ := s.EventCount("live"); n != 1 {
		t.Fatal("live job lost its events")
	}
	again, err := s.PruneFinished(epoch.Add(-30*24*time.Hour), 3)
	must(t, err)
	if len(again) != 0 {
		t.Fatalf("second prune deleted %v", again)
	}
	// a re-used id starts a fresh event log
	must(t, s.PutJob(Rec("old0", 0, pb.JobStatus_QUEUED, 0)))
	seq, err := s.AppendEvent("old0", 0, []byte(`{}`))
	must(t, err)
	if seq != 1 {
		t.Fatalf("seq after delete+recreate: %d", seq)
	}
	// explicit delete, missing ids ignored
	must(t, s.DeleteJobs([]string{"live", "queued", "nothing-here"}))
	if _, err := s.GetJob("live"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("DeleteJobs")
	}
}

func testDigests(t *testing.T, s store.Store) {
	a := Rec("a", 0, pb.JobStatus_QUEUED, 0)
	a.Spec.Package = &pb.BlobRef{Digest: Digest(10)}
	a.Spec.Inputs = []*pb.InputFile{
		{Path: "i1", Blob: &pb.BlobRef{Digest: Digest(11)}},
		{Path: "i2", Blob: &pb.BlobRef{Digest: Digest(11)}},        // duplicate
		{Path: "i3", Shared: &pb.SharedPath{Root: "r", Path: "p"}}, // no blob
	}
	must(t, s.PutJob(a))
	b := Rec("b", time.Second, pb.JobStatus_RUNNING, 0)
	b.Spec.Package = &pb.BlobRef{Digest: Digest(10)}
	must(t, s.PutJob(b))
	list := func() []string {
		d, err := s.ReferencedDigests()
		must(t, err)
		sort.Strings(d)
		return d
	}
	eq(t, "inputs", list(), []string{Digest(10), Digest(11)})
	b.Info.Status = pb.JobStatus_SUCCEEDED
	b.Info.Outputs = []*pb.OutputFile{{Path: "o1", Blob: &pb.BlobRef{Digest: Digest(12)}}, {Path: "o2", Blob: &pb.BlobRef{Digest: Digest(10)}}}
	must(t, s.PutJob(b))
	eq(t, "outputs", list(), []string{Digest(10), Digest(11), Digest(12)})
	b.Info.Outputs = []*pb.OutputFile{{Path: "o1", Blob: &pb.BlobRef{Digest: Digest(13)}}}
	must(t, s.PutJob(b))
	eq(t, "outputs replaced", list(), []string{Digest(10), Digest(11), Digest(13)})
	must(t, s.DeleteJobs([]string{"b"}))
	eq(t, "after delete", list(), []string{Digest(10), Digest(11)})
	must(t, s.DeleteJobs([]string{"a"}))
	eq(t, "empty", list(), nil)
}

func testBlobUse(t *testing.T, f Factory) {
	dir := t.TempDir()
	s := f(t, dir)
	m, err := s.LoadBlobUse()
	must(t, err)
	if len(m) != 0 {
		t.Fatal("fresh store has blob use")
	}
	t1, t2 := epoch, epoch.Add(time.Hour)
	must(t, s.TouchBlobs(map[string]time.Time{Digest(1): t1, Digest(2): t1}))
	must(t, s.TouchBlobs(map[string]time.Time{Digest(2): t2, Digest(3): t2}))
	must(t, s.ForgetBlobs([]string{Digest(1), Digest(99)}))
	must(t, s.Close())
	s = f(t, dir)
	defer s.Close()
	m, err = s.LoadBlobUse()
	must(t, err)
	if len(m) != 2 || !m[Digest(2)].Equal(t2) || !m[Digest(3)].Equal(t2) {
		t.Fatalf("blob use: %v", m)
	}
}

func testImport(t *testing.T, s store.Store) {
	r := Rec("imp", 0, pb.JobStatus_SUCCEEDED, 3)
	r.Info.Outputs = []*pb.OutputFile{{Path: "o", Blob: &pb.BlobRef{Digest: Digest(5)}}}
	evs := []store.Event{{Seq: 1, Attempt: 0, JSON: []byte(`{"a":1}`)}, {Seq: 2, Attempt: 1, JSON: []byte(`{"a":2}`)}, {Seq: 3, Attempt: 1, JSON: []byte(`{"a":3}`)}}
	ok, err := s.ImportJob(r, evs)
	must(t, err)
	if !ok {
		t.Fatal("first import should import")
	}
	ok, err = s.ImportJob(r, evs)
	must(t, err)
	if ok {
		t.Fatal("second import must be a no-op")
	}
	got, err := s.GetJob("imp")
	must(t, err)
	if got.Events != 3 || got.Info.Priority != 3 {
		t.Fatalf("%+v", got)
	}
	var back []store.Event
	_, err = s.ReadEvents("imp", 1, func(e store.Event) error { back = append(back, e); return nil })
	must(t, err)
	if len(back) != 2 || back[0].Seq != 2 || back[0].Attempt != 1 || string(back[1].JSON) != `{"a":3}` {
		t.Fatalf("%+v", back)
	}
	seq, err := s.AppendEvent("imp", 0, []byte(`{"a":4}`))
	must(t, err)
	if seq != 4 {
		t.Fatalf("append after import: %d", seq)
	}
	d, _ := s.ReferencedDigests()
	if len(d) != 2 { // package + output
		t.Fatalf("digests %v", d)
	}
}

func testConcurrent(t *testing.T, s store.Store) {
	const jobs, perJob = 6, 300
	for i := 0; i < jobs; i++ {
		must(t, s.PutJob(Rec(fmt.Sprintf("c%d", i), time.Duration(i)*time.Second, pb.JobStatus_RUNNING, int32(i))))
	}
	var wg sync.WaitGroup
	var stop atomic.Bool
	errc := make(chan error, 64)
	fail := func(err error) {
		select {
		case errc <- err:
		default:
		}
	}
	// two writers per job append events concurrently; the seqs must come out unique and gapless
	for i := 0; i < jobs; i++ {
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < perJob/2; k++ {
					if _, err := s.AppendEvent(fmt.Sprintf("c%d", i), uint32(w), []byte(fmt.Sprintf(`{"w":%d,"k":%d}`, w, k))); err != nil {
						fail(err)
						return
					}
				}
			}()
		}
	}
	// job-state writers
	var writers sync.WaitGroup
	for i := 0; i < jobs; i++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for k := 0; k < 30; k++ {
				r := Rec(fmt.Sprintf("c%d", i), time.Duration(i)*time.Second, pb.JobStatus_RUNNING, int32(i))
				r.Attempt = uint32(k + 1)
				if err := s.PutJob(r); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	// readers: replay logs and list while the writers run
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				for i := 0; i < jobs; i++ {
					var prev uint64
					_, err := s.ReadEvents(fmt.Sprintf("c%d", i), 0, func(ev store.Event) error {
						if ev.Seq != prev+1 {
							return fmt.Errorf("gap: %d after %d", ev.Seq, prev)
						}
						prev = ev.Seq
						return nil
					})
					if err != nil {
						fail(err)
						return
					}
				}
				if _, err := s.ListJobs(store.ListFilter{Queue: true}); err != nil {
					fail(err)
					return
				}
				if _, err := s.LoadJobs(); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	writers.Wait()
	// wait for the event appenders (the first 2*jobs goroutines) by polling the counts
	deadline := time.Now().Add(60 * time.Second)
	for {
		done := true
		for i := 0; i < jobs; i++ {
			if n, _ := s.EventCount(fmt.Sprintf("c%d", i)); n != perJob {
				done = false
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("appenders did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	must(t, s.Sync())
	stop.Store(true)
	wg.Wait()
	select {
	case err := <-errc:
		t.Fatal(err)
	default:
	}
	for i := 0; i < jobs; i++ {
		n := 0
		_, err := s.ReadEvents(fmt.Sprintf("c%d", i), 0, func(ev store.Event) error {
			n++
			if ev.Seq != uint64(n) {
				return fmt.Errorf("seq %d at position %d", ev.Seq, n)
			}
			return nil
		})
		must(t, err)
		if n != perJob {
			t.Fatalf("job c%d has %d events", i, n)
		}
	}
}

func testPersistence(t *testing.T, f Factory) {
	dir := t.TempDir()
	s := f(t, dir)
	r := Rec("p1", 0, pb.JobStatus_QUEUED, 7)
	r.Spec.Inputs = []*pb.InputFile{{Path: "in", Blob: &pb.BlobRef{Digest: Digest(4), Size: 9}}}
	must(t, s.PutJob(r))
	for i := 0; i < 10; i++ {
		_, err := s.AppendEvent("p1", 0, []byte(fmt.Sprintf(`{"i":%d}`, i)))
		must(t, err)
	}
	must(t, s.Close())
	s = f(t, dir)
	defer s.Close()
	got, err := s.GetJob("p1")
	must(t, err)
	if got.Events != 10 || got.Info.Priority != 7 || !proto.Equal(got.Spec, r.Spec) {
		t.Fatalf("%+v", got)
	}
	seq, err := s.AppendEvent("p1", 0, []byte(`{}`))
	must(t, err)
	if seq != 11 {
		t.Fatalf("seq continues after reopen: %d", seq)
	}
	st, err := s.Stats()
	must(t, err)
	if st.Jobs != 1 || st.Events != 11 || st.JobsByStatus[pb.JobStatus_QUEUED] != 1 {
		t.Fatalf("stats %+v", st)
	}
	d, _ := s.ReferencedDigests()
	if len(d) != 2 {
		t.Fatalf("%v", d)
	}
}

func testClosed(t *testing.T, f Factory) {
	s := f(t, t.TempDir())
	must(t, s.Close())
	must(t, s.Close()) // idempotent
	if err := s.PutJob(Rec("x", 0, pb.JobStatus_QUEUED, 0)); err == nil {
		t.Fatal("PutJob on a closed store must fail")
	}
	if _, err := s.AppendEvent("x", 0, []byte(`{}`)); err == nil {
		t.Fatal("AppendEvent on a closed store must fail")
	}
}
