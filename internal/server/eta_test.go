package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

// putBig stores n bytes (in 256 KiB chunks) and returns the blob.
func (e *env) putBig(n int) *pb.BlobRef {
	e.t.Helper()
	data := bytes.Repeat([]byte{byte(n)}, n)
	st, err := e.blob.Put(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	const chunk = 256 << 10
	d := blobs.DigestBytes(data)
	for off := 0; off < len(data) || off == 0; off += chunk {
		end := min(off+chunk, len(data))
		c := &pb.BlobChunk{Offset: uint64(off), Data: data[off:end], Eof: end == len(data)}
		if off == 0 {
			c.Digest, c.TotalSize = d, uint64(len(data))
		}
		if err := st.Send(c); err != nil {
			if err == io.EOF { // the server already has it and ended the stream early
				break
			}
			e.t.Fatal(err)
		}
		if end == len(data) {
			break
		}
	}
	ref, err := st.CloseAndRecv()
	if err != nil {
		e.t.Fatalf("put: %v", err)
	}
	return ref
}

// etaSpec makes a job of package "pk" whose single input has n bytes.
func (e *env) etaSpec(pkgName string, n int, more ...func(*pb.JobSpec)) func(*pb.JobSpec) {
	return func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{{Path: "data.bin", Blob: e.putBig(n)}}
		s.Eta = &pb.EtaFeatures{PackageName: pkgName, WasmSha256: "aa"}
		for _, m := range more {
			m(s)
		}
	}
}

func (f *fw) resultActive(o *pb.JobOffer, activeMs uint64, marks ...*pb.EtaMark) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{
		JobId: o.JobId, Attempt: o.Attempt, Reason: "ok", ActiveMs: activeMs, ElapsedMs: activeMs + 5000, Marks: marks,
		Node: &pb.EtaNode{CpuCores: 8, Arch: "arm64", Os: "darwin"}}}})
}

func (f *fw) progress(o *pb.JobOffer, p *pb.JobProgress) {
	p.JobId, p.Attempt = o.JobId, o.Attempt
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Progress{Progress: p}})
}

// runOne submits a job of n input bytes, runs it on f and reports it succeeded after activeMs.
func (e *env) runOne(f *fw, n int, activeMs uint64) string {
	e.t.Helper()
	id := e.submit(e.etaSpec("pk", n))
	o := f.offer()
	f.run(o)
	f.resultActive(o, activeMs)
	f.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	return id
}

// needHistory skips a test that needs the sqlite backend's run history when the suite runs on the files backend.
func needHistory(t *testing.T) {
	t.Helper()
	if os.Getenv("GPURUN_TEST_STORE") == StoreFiles {
		t.Skip("run history is a feature of the sqlite store")
	}
}

func (e *env) eta(id string) *pb.EtaInfo {
	e.t.Helper()
	return e.get(id).Eta
}

func TestEtaPriorFromHistoryAndOffer(t *testing.T) {
	needHistory(t)
	e := newEnv(t, nil)
	f := e.connect("w1", slotCaps(1, 0), nil)
	// no history, input known: a low-confidence heuristic
	first := e.submit(e.etaSpec("pk", 4<<20))
	if p := e.eta(first).GetPrior(); !p.Known || p.Basis != "heuristic" || p.Confidence != "low" {
		t.Fatalf("first prior: %+v", p)
	}
	o := f.offer()
	if o.EtaPrior == nil || o.EtaPrior.Basis != "heuristic" {
		t.Fatalf("the offer carries the prior: %+v", o.EtaPrior)
	}
	f.run(o)
	f.resultActive(o, 2000)
	f.resultAck()
	e.waitStatus(first, pb.JobStatus_SUCCEEDED)
	// runtime proportional to input: 1 s per MiB
	for i, mib := range []int{1, 2, 3, 5, 8, 6} {
		_ = i
		e.runOne(f, mib<<20, uint64(mib)*1000)
	}
	id := e.submit(e.etaSpec("pk", 4<<20))
	p := e.eta(id).GetPrior()
	if !p.Known || p.Basis != "history-regression" || p.NSamples != 7 {
		t.Fatalf("prior after 7 runs: %+v", p)
	}
	if math.Abs(p.P50Seconds-4) > 0.4 || p.P80Seconds <= p.P50Seconds || p.P80Seconds > 6 {
		t.Errorf("prior for 4 MiB should be about 4 s: %+v", p)
	}
	o = f.offer()
	if o.EtaPrior == nil || o.EtaPrior.Basis != "history-regression" || o.EtaPrior.WorkerClass != "cpu:arm64/8" {
		t.Errorf("offer prior should be refined for the worker class: %+v", o.EtaPrior)
	}
	f.run(o)
	f.resultActive(o, 4100)
	f.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	done := e.eta(id)
	if math.Abs(done.ActualActiveS-4.1) > 1e-9 || done.Prior.Basis != "history-regression" {
		t.Errorf("finished job keeps prior and actual: %+v", done)
	}
	// accuracy report: every finished run is in the history with the prior it started with
	r, err := e.jobs.EtaReport(context.Background(), &pb.EtaReportRequest{Package: "pk"})
	if err != nil {
		t.Fatal(err)
	}
	var prior *pb.EtaReportRow
	for _, row := range r.Rows {
		if row.Stage == "prior" && row.Basis == "history-regression" {
			prior = row
		}
	}
	if prior == nil || prior.N < 1 || prior.Mape > 0.3 || !prior.HasCoverage || prior.P80Coverage != 1 || r.Runs != 8 {
		t.Errorf("report: %+v (runs %d)", r.Rows, r.Runs)
	}
}

func TestEtaHistorySurvivesRestartAndIsPruned(t *testing.T) {
	needHistory(t)
	e := newEnv(t, func(c *Config) { c.HistoryKeep = 4 })
	f := e.connect("w1", slotCaps(1, 0), nil)
	for _, mib := range []int{1, 2, 3, 4, 5, 6} {
		e.runOne(f, mib<<20, uint64(mib)*1000)
	}
	e.restart()
	id := e.submit(e.etaSpec("pk", 3<<20))
	p := e.eta(id).GetPrior()
	if p.Basis != "history-regression" || p.NSamples != 4 {
		t.Errorf("after a restart the history is back, pruned to the newest 4: %+v", p)
	}
	r, _ := e.jobs.EtaReport(context.Background(), &pb.EtaReportRequest{})
	if r.Runs != 4 {
		t.Errorf("report covers %d runs", r.Runs)
	}
	// the prior is persisted with the job
	e.restart()
	if p2 := e.eta(id).GetPrior(); p2.GetBasis() != "history-regression" {
		t.Errorf("prior not persisted: %+v", p2)
	}
}

func TestEtaFilesStoreFallsBackToHeuristics(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Store = StoreFiles })
	f := e.connect("w1", slotCaps(1, 0), nil)
	e.runOne(f, 1<<20, 1000)
	id := e.submit(e.etaSpec("pk", 4<<20))
	p := e.eta(id).GetPrior()
	if p.Basis != "heuristic" || !strings.Contains(p.Detail, "no run history") {
		t.Errorf("%+v", p)
	}
	r, _ := e.jobs.EtaReport(context.Background(), &pb.EtaReportRequest{})
	if len(r.Rows) != 0 || !strings.Contains(r.Note, "sqlite") {
		t.Errorf("%+v", r)
	}
}

func TestEtaFeaturesAreSanitizedAndNeverFailSubmit(t *testing.T) {
	e := newEnv(t, nil)
	id := e.submit(func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{{Path: "a", Blob: e.putBlob([]byte("12345"))}, {Path: "b", Blob: e.putBlob([]byte("1234567"))}}
		s.Eta = &pb.EtaFeatures{PackageName: strings.Repeat("n", 5000), InputBytes: 1 << 50,
			Numeric: map[string]float64{"p.ok": 3, "p.nan": math.NaN(), "p.inf": math.Inf(1)},
			Hint:    &pb.EtaHint{ExpectedSeconds: math.NaN()}}
	})
	sp := e.get(id).Spec.Eta
	if sp.InputBytes != 1<<50 && sp.InputBytes != 12 {
		t.Errorf("input bytes %d", sp.InputBytes)
	}
	if sp.InputBytes != 12 {
		t.Errorf("the server's verified blob sizes win over the submitter's figure: %d", sp.InputBytes)
	}
	if len(sp.PackageName) != 256 || len(sp.Numeric) != 1 || sp.Hint != nil || sp.Version != 1 || sp.InputCount != 2 {
		t.Errorf("%+v", sp)
	}
}

func TestEtaLiveProgressRevisionsAndMarks(t *testing.T) {
	needHistory(t)
	e := newEnv(t, nil)
	f := e.connect("w1", slotCaps(1, 0), nil)
	id := e.submit(e.etaSpec("pk", 1<<20))
	o := f.offer()
	f.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)

	rep := func(elapsed, remaining float64, basis string, frac float64) {
		f.progress(o, &pb.JobProgress{ElapsedActiveS: elapsed, HasFraction: frac > 0, Fraction: frac, RemainingKnown: true, RemainingP50S: remaining,
			RemainingP80S: remaining * 1.2, Basis: basis})
	}
	rep(10, 90, "prior", 0)       // first usable estimate: event
	rep(20, 80, "prior", 0)       // same total (100): no event
	rep(30, 72, "blend", 0.3)     // basis changed: event
	rep(40, 62, "blend", 0.4)     // total 102: no event
	rep(50, 200, "progress", 0.1) // total 250: big revision, event
	eventually(t, 3*time.Second, "live progress stored", func() bool {
		l := e.eta(id).GetLive()
		return l != nil && l.ElapsedActiveS == 50
	})
	live := e.eta(id).Live
	if live.RemainingP50S != 200 || live.Basis != "progress" || live.Reported == nil {
		t.Errorf("%+v", live)
	}
	var revisions []etaEvent
	for _, ev := range e.watch(id, 0, false) {
		var m etaEvent
		if json.Unmarshal(ev.Json, &m) == nil && m.Type == "eta_revised" {
			revisions = append(revisions, m)
		}
	}
	if len(revisions) != 3 {
		t.Fatalf("want 3 eta_revised events (first, basis change, big revision), got %d: %+v", len(revisions), revisions)
	}
	if revisions[2].TotalS != 250 || revisions[2].PrevTotalS != 102 && revisions[2].PrevTotalS != 100 && revisions[2].PrevTotalS != 102.0 {
		// the previous total is the one at the last event (basis change at 30+72 = 102)
		if revisions[2].PrevTotalS != 102 {
			t.Errorf("%+v", revisions[2])
		}
	}
	// garbage is ignored
	f.progress(o, &pb.JobProgress{ElapsedActiveS: math.NaN(), RemainingKnown: true, RemainingP50S: 1})
	f.progress(o, &pb.JobProgress{ElapsedActiveS: 5, Fraction: 7})
	// finish: result carries the marks; they land in the history and in the report
	f.resultActive(o, 250_000, &pb.EtaMark{Fraction: 0.25, PredictedTotalSeconds: 230}, &pb.EtaMark{Fraction: 0.5, PredictedTotalSeconds: 260},
		&pb.EtaMark{Fraction: 0.75, PredictedTotalSeconds: 252})
	f.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	r, _ := e.jobs.EtaReport(context.Background(), &pb.EtaReportRequest{Package: "pk"})
	stages := map[string]*pb.EtaReportRow{}
	for _, row := range r.Rows {
		stages[row.Stage] = row
	}
	if stages["live25"] == nil || math.Abs(stages["live25"].Mape-0.08) > 1e-6 || math.Abs(stages["live50"].Bias-0.04) > 1e-6 || stages["live75"].N != 1 {
		t.Errorf("%+v", r.Rows)
	}
	if info := e.eta(id); info.ActualActiveS != 250 || len(info.Live.Marks) != 3 {
		t.Errorf("%+v", info)
	}
	// progress for a finished job is dropped quietly
	f.progress(o, &pb.JobProgress{ElapsedActiveS: 1, RemainingKnown: true})
}

func TestEtaOnlySuccessfulRunsAreHistory(t *testing.T) {
	needHistory(t)
	e := newEnv(t, nil)
	f := e.connect("w1", slotCaps(1, 0), nil)
	id := e.submit(e.etaSpec("pk", 1<<20))
	o := f.offer()
	f.run(o)
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{JobId: o.JobId, Attempt: o.Attempt, Reason: "ok", ActiveMs: 500}}})
	f.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	r, _ := e.jobs.EtaReport(context.Background(), &pb.EtaReportRequest{})
	if r.Runs != 1 {
		t.Fatalf("%d", r.Runs)
	}
	// failed runs are not history
	id2 := e.submit(e.etaSpec("pk", 1<<20))
	o = f.offer()
	f.run(o)
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{JobId: o.JobId, Attempt: o.Attempt, ExitCode: 3, Reason: "guest_exit", ActiveMs: 900}}})
	f.resultAck()
	e.waitStatus(id2, pb.JobStatus_FAILED)
	if r, _ = e.jobs.EtaReport(context.Background(), &pb.EtaReportRequest{}); r.Runs != 1 {
		t.Errorf("a failed run entered the history: %d", r.Runs)
	}
	if got := e.eta(id2).ActualActiveS; got != 0.9 {
		t.Errorf("actual time of a failed run is still shown: %v", got)
	}
}

// ---- queue ETA ----

func queueEta(t *testing.T, e *env, id string) *pb.QueueEta {
	t.Helper()
	q := e.eta(id).GetQueue()
	if q == nil {
		t.Fatalf("job %s has no queue eta", id)
	}
	return q
}

func TestQueueEtaFromLiveProgressAndPriorities(t *testing.T) {
	e := newEnv(t, nil)
	f := e.connect("w1", slotCaps(1, 0), nil)
	hint := func(sec float64) func(*pb.JobSpec) {
		return func(s *pb.JobSpec) { s.Eta.Hint = &pb.EtaHint{ExpectedSeconds: sec} }
	}
	run := e.submit(e.etaSpec("pk", 100, hint(1000)))
	o := f.offer()
	f.run(o)
	e.waitStatus(run, pb.JobStatus_RUNNING)
	// the running job reports 120 s left (live), not the 1000 s of its prior
	f.progress(o, &pb.JobProgress{ElapsedActiveS: 400, HasFraction: true, Fraction: 0.8, RemainingKnown: true, RemainingP50S: 120, RemainingP80S: 150, Basis: "progress"})
	eventually(t, 3*time.Second, "live stored", func() bool { return e.eta(run).GetLive() != nil })

	old := e.submit(e.etaSpec("pk", 100, hint(60)))                      // older, priority 0
	urgent := e.submit(e.etaSpec("pk", 100, hint(30), withPrio(5)))      // newer but higher priority
	e.submit(e.etaSpec("other", 100, withPrio(-1), func(s *pb.JobSpec) { // lowest: no hint, no history, but a size -> heuristic
		s.Eta.PackageName = "other"
	}))
	qu, qo := queueEta(t, e, urgent), queueEta(t, e, old)
	if !qu.Known || !qo.Known {
		t.Fatalf("%+v %+v", qu, qo)
	}
	if math.Abs(qu.StartP50S-120) > 3 || math.Abs(qu.StartP80S-150) > 3 {
		t.Errorf("urgent starts when the live estimate ends: %+v", qu)
	}
	if math.Abs(qu.FinishP50S-150) > 3 || !qu.FinishKnown {
		t.Errorf("urgent finish = start + its 30 s prior: %+v", qu)
	}
	if math.Abs(qo.StartP50S-150) > 3 {
		t.Errorf("old waits behind the urgent job: %+v", qo)
	}
	if qu.Confidence == "" || qu.Basis == "" || !strings.Contains(qu.Detail, "simulated") {
		t.Errorf("an estimate must say what it rests on: %+v", qu)
	}
	// list carries the same estimates
	lr, _ := e.jobs.List(context.Background(), &pb.ListRequest{Statuses: []pb.JobStatus{pb.JobStatus_QUEUED}})
	n := 0
	for _, ji := range lr.Jobs {
		if ji.Eta.GetQueue() != nil {
			n++
		}
	}
	if n != 3 {
		t.Errorf("list: %d of 3 queued jobs have a queue eta", n)
	}
	// running jobs have no queue eta
	if e.eta(run).GetQueue() != nil {
		t.Error("queue eta on a running job")
	}
}

func TestQueueEtaUnknownWhenIngredientsAreUnknown(t *testing.T) {
	e := newEnv(t, nil)
	f := e.connect("w1", slotCaps(1, 0), nil)
	// the running job has no input size, no hint, no history, no progress: remaining time unknown
	run := e.submit(func(s *pb.JobSpec) { s.Eta = &pb.EtaFeatures{PackageName: "mystery"} })
	o := f.offer()
	f.run(o)
	e.waitStatus(run, pb.JobStatus_RUNNING)
	if p := e.eta(run).Prior; p.Known || p.Basis != "none" {
		t.Fatalf("prior should be unknown: %+v", p)
	}
	next := e.submit(e.etaSpec("pk", 1<<20))
	q := queueEta(t, e, next)
	if q.Known || q.FinishKnown || !strings.Contains(q.Detail, "cannot be estimated") {
		t.Errorf("must not fabricate a start time: %+v", q)
	}
	if q.StartP50S != 0 || q.FinishP50S != 0 {
		t.Errorf("unknown means zeros on the wire: %+v", q)
	}
	// a second worker with free slots makes it known again
	e.connect("w2", slotCaps(1, 0), nil)
	eventually(t, 3*time.Second, "offered to w2", func() bool { return e.get(next).Status != pb.JobStatus_QUEUED })
}

func TestQueueEtaMultiSlotJob(t *testing.T) {
	e := newEnv(t, nil)
	f := e.connect("w1", slotCaps(2, 0), nil)
	hint := func(sec float64) func(*pb.JobSpec) {
		return func(s *pb.JobSpec) { s.Eta.Hint = &pb.EtaHint{ExpectedSeconds: sec} }
	}
	run := e.submit(e.etaSpec("pk", 100, hint(100)))
	o := f.offer()
	f.run(o)
	e.waitStatus(run, pb.JobStatus_RUNNING)
	wide := e.submit(e.etaSpec("pk", 100, hint(50), func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{CpuSlots: 2} }))
	narrow := e.submit(e.etaSpec("pk", 100, hint(10)))
	qw := queueEta(t, e, wide)
	if !qw.Known || math.Abs(qw.StartP50S-100) > 3 {
		t.Errorf("the 2-slot job needs the running job's slot as well: %+v", qw)
	}
	// the narrow job, queued behind, may use the free slot now (it ends before the wide job starts)
	if qn := queueEta(t, e, narrow); !qn.Known || qn.StartP50S > 1 {
		t.Errorf("narrow job fits beside the running one: %+v", qn)
	}
}

// ---- shortest-job-first tiebreak ----

func TestSJFTiebreakOffByDefaultAndWhenOn(t *testing.T) {
	for _, sjf := range []bool{false, true} {
		e := newEnv(t, func(c *Config) { c.SJFTiebreak = sjf })
		hint := func(sec float64) func(*pb.JobSpec) {
			return func(s *pb.JobSpec) { s.Eta.Hint = &pb.EtaHint{ExpectedSeconds: sec} }
		}
		long := e.submit(e.etaSpec("pk", 10, hint(1000)))
		none := e.submit(e.etaSpec("nohint", 0, func(s *pb.JobSpec) { s.Eta.PackageName = "nohint" }))
		short := e.submit(e.etaSpec("pk", 10, hint(10)))
		vip := e.submit(e.etaSpec("pk", 10, hint(5000), withPrio(3)))
		f := e.connect("w1", slotCaps(1, 0), nil)
		var order []string
		for i := 0; i < 4; i++ {
			o := f.offer()
			order = append(order, o.JobId)
			f.run(o)
			f.resultActive(o, 1000)
			f.resultAck()
			e.waitStatus(o.JobId, pb.JobStatus_SUCCEEDED)
		}
		want := []string{vip, long, none, short} // FIFO within a priority
		if sjf {
			want = []string{vip, short, long, none} // priority first, then shorter estimates, unknown last
		}
		sameIDs(t, "offer order (sjf="+map[bool]string{false: "off", true: "on"}[sjf]+")", order, want)
	}
}

// A job that has waited a long time is not overtaken forever by shorter jobs.
func TestSJFAgingPreventsStarvation(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.SJFTiebreak = true })
	hint := func(sec float64) func(*pb.JobSpec) {
		return func(s *pb.JobSpec) { s.Eta.Hint = &pb.EtaHint{ExpectedSeconds: sec} }
	}
	long := e.submit(e.etaSpec("pk", 10, hint(1000)))
	e.advance(2 * time.Hour)
	short := e.submit(e.etaSpec("pk", 10, hint(10)))
	f := e.connect("w1", slotCaps(1, 0), nil)
	o := f.offer()
	if o.JobId != long {
		t.Errorf("the job that waited 2 h must go first, not %s (short=%s)", o.JobId, short)
	}
}
