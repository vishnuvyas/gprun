package server

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
)

// slotCaps is a slot-aware worker: cpu CPU slots and gpus GPU slots (adapters 0..gpus-1).
func slotCaps(cpu, gpus int) *pb.Capabilities {
	c := defaultCaps()
	c.CpuSlots = uint32(cpu)
	c.MaxConcurrentJobs = uint32(cpu)
	for i := 0; i < gpus; i++ {
		c.GpuSlots = append(c.GpuSlots, &pb.GPUSlot{Index: uint32(i), Info: &pb.GPUInfo{Name: fmt.Sprintf("gpu%d", i), MaxBufferSize: 1 << 30}})
	}
	if gpus > 0 {
		c.Gpu = c.GpuSlots[0].Info
	}
	return c
}

func cpuJob(n uint32) func(*pb.JobSpec) {
	return func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{CpuSlots: n} }
}

func gpuJob(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Gpu: true} }

// finish drives an offered job to a successful end and consumes the ack.
func (f *fw) finish(o *pb.JobOffer) {
	f.run(o)
	f.result(o, 0, "ok")
	f.resultAck()
}

func (e *env) workerInfo(name string) *pb.WorkerInfo {
	e.t.Helper()
	r, err := e.jobs.Workers(context.Background(), &pb.WorkersRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, w := range r.Workers {
		if w.Name == name {
			return w
		}
	}
	e.t.Fatalf("no worker %q", name)
	return nil
}

// A 16-slot worker takes 16 single-core jobs at once; the 17th queues, with a reason, until a
// slot frees.
func TestSlotsPackSixteenOneCoreJobs(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(16, 0), nil)
	var ids []string
	for i := 0; i < 17; i++ {
		ids = append(ids, e.submit(nil))
	}
	var offers []*pb.JobOffer
	for i := 0; i < 16; i++ {
		o := w.offer()
		if o.JobId != ids[i] {
			t.Fatalf("offer %d is %s, want %s (FIFO)", i, o.JobId, ids[i])
		}
		offers = append(offers, o)
	}
	w.expectNothing(80 * time.Millisecond)
	ji := e.get(ids[16])
	if ji.Status != pb.JobStatus_QUEUED || !strings.Contains(ji.QueueReason, "waiting for 1 free cpu slots on any worker") {
		t.Fatalf("17th job: %v %q", ji.Status, ji.QueueReason)
	}
	if wi := e.workerInfo("name-w"); wi.CpuSlotsTotal != 16 || wi.CpuSlotsFree != 0 || wi.GpuSlotsTotal != 0 {
		t.Errorf("worker info: %+v", wi)
	}
	w.finish(offers[3])
	if o := w.offer(); o.JobId != ids[16] {
		t.Fatalf("freed slot went to %s", o.JobId)
	}
	if wi := e.workerInfo("name-w"); wi.CpuSlotsFree != 0 {
		t.Errorf("after the 17th was offered: %+v", wi)
	}
}

// One GPU slot is exclusive; CPU-only jobs flow around it.
func TestSlotsGPUExclusivityAndMixedJobs(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(4, 2), nil)
	g1 := e.submit(gpuJob)
	g2 := e.submit(gpuJob)
	g3 := e.submit(gpuJob)
	c1 := e.submit(nil)
	c2 := e.submit(nil)
	c3 := e.submit(nil)
	// 4 cpu slots: g1, g2 (a gpu each), g3 blocked (no gpu slot, and a cpu slot is NOT held for it),
	// then c1 and c2 use the two cpu slots that are left; c3 waits for a cpu slot.
	got := map[string]*pb.JobOffer{}
	for i := 0; i < 4; i++ {
		o := w.offer()
		got[o.JobId] = o
	}
	for _, id := range []string{g1, g2, c1, c2} {
		if got[id] == nil {
			t.Fatalf("job %s not offered: %v", id, got)
		}
	}
	w.expectNothing(80 * time.Millisecond)
	if r := e.get(g3).QueueReason; !strings.Contains(r, "no worker with a free GPU slot") {
		t.Errorf("g3 reason %q", r)
	}
	if r := e.get(c3).QueueReason; !strings.Contains(r, "free cpu slots") {
		t.Errorf("c3 reason %q", r)
	}
	if wi := e.workerInfo("name-w"); wi.CpuSlotsFree != 0 || wi.GpuSlotsTotal != 2 || wi.GpuSlotsFree != 0 {
		t.Errorf("worker info: %+v", wi)
	}
	// g1 ends: its cpu and gpu slot come back; g3 (older than c3) takes them.
	w.finish(got[g1])
	if o := w.offer(); o.JobId != g3 {
		t.Fatalf("freed gpu slot went to %s, want %s", o.JobId, g3)
	}
	// a cpu job ends: c3 gets the slot
	w.finish(got[c1])
	if o := w.offer(); o.JobId != c3 {
		t.Fatalf("freed cpu slot went to %s, want %s", o.JobId, c3)
	}
}

// A job asking for more cpu slots than any worker has is reported unschedulable (not silently
// queued) and does not hold up other jobs; it runs once a big enough worker connects.
func TestSlotsUnschedulableTooBig(t *testing.T) {
	e := newEnv(t, nil)
	small := e.connect("small", slotCaps(4, 0), nil)
	big := e.submit(cpuJob(8))
	ok := e.submit(nil)
	if o := small.offer(); o.JobId != ok {
		t.Fatalf("offered %s", o.JobId)
	}
	r := e.get(big).QueueReason
	if !strings.Contains(r, "unschedulable") || !strings.Contains(r, "needs 8 cpu slots") || !strings.Contains(r, "has 4") {
		t.Errorf("reason %q", r)
	}
	// a GPU job with no GPU slot anywhere
	g := e.submit(gpuJob)
	if r := e.get(g).QueueReason; r != "" && !strings.Contains(r, "unschedulable") {
		t.Errorf("gpu reason %q", r)
	}
	// (the cpu worker does not even match requirements.gpu: no suitable worker -> no slot verdict)
	gw := e.connect("gw", slotCaps(2, 0), func(h *pb.Hello) { h.Caps.Gpu = &pb.GPUInfo{Name: "odd"} })
	_ = gw
	e.connect("huge", slotCaps(16, 0), nil)
	eventually(t, 3*time.Second, "big job to be offered to the 16-slot worker", func() bool {
		return e.get(big).Status == pb.JobStatus_OFFERED
	})
	if got := e.get(big).WorkerName; got != "name-huge" {
		t.Errorf("worker %s", got)
	}
}

func TestSlotsUnschedulableNoGPUSlotAnywhere(t *testing.T) {
	e := newEnv(t, nil)
	e.connect("w", func() *pb.Capabilities {
		c := slotCaps(4, 0)
		c.Gpu = &pb.GPUInfo{Name: "claimed"} // says it has a GPU but offers no GPU slot: slots rule
		c.GpuSlots = nil
		return c
	}(), func(h *pb.Hello) { h.Caps.CpuSlots = 4 })
	// legacy readers see caps.gpu as one slot, so this worker can take one GPU job
	if wi := e.workerInfo("name-w"); wi.GpuSlotsTotal != 1 {
		t.Errorf("caps.gpu without slots counts as one slot: %+v", wi)
	}
	e2 := newEnv(t, nil)
	e2.connect("w", slotCaps(4, 0), nil)
	g := e2.submit(func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{MinGpuBufferBytes: 1} })
	if r := e2.get(g).QueueReason; !strings.Contains(r, "unschedulable") || !strings.Contains(r, "gpu slot") {
		t.Errorf("reason %q", r)
	}
}

// A multi-core job waiting for cores reserves the free slots, so a stream of one-core jobs
// cannot starve it.
func TestSlotsMultiCoreJobNotStarved(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(4, 0), nil)
	var run []*pb.JobOffer
	for i := 0; i < 3; i++ {
		e.submit(nil)
		run = append(run, w.offer())
	}
	wide := e.submit(cpuJob(3)) // needs 3, only 1 free
	var small []string
	for i := 0; i < 4; i++ {
		small = append(small, e.submit(nil))
	}
	w.expectNothing(100 * time.Millisecond) // the free slot is held back for `wide`, not given to a younger job
	if r := e.get(wide).QueueReason; !strings.Contains(r, "waiting for 3 free cpu slots") {
		t.Errorf("wide reason %q", r)
	}
	w.finish(run[0])
	w.expectNothing(60 * time.Millisecond) // 2 free + 0 younger-job slots: still short of 3
	w.finish(run[1])
	o := w.offer()
	if o.JobId != wide {
		t.Fatalf("after cores freed, %s was offered instead of the older wide job", o.JobId)
	}
	_ = small
}

// Best fit: a CPU job avoids stranding GPU slots, and still prefers CPU-only workers.
func TestSlotsBestFit(t *testing.T) {
	e := newEnv(t, nil)
	// "cramped" has more memory but only 2 cores for 2 GPUs: a 1-core CPU job there leaves 1 core for 2
	// idle GPUs. "roomy" has cores to spare.
	cramped := e.connect("cramped", slotCaps(2, 2), func(h *pb.Hello) { h.Caps.Available.MemoryBytes = 64 << 30 })
	roomy := e.connect("roomy", slotCaps(8, 2), nil)
	j := e.submit(nil)
	if o := roomy.offer(); o.JobId != j {
		t.Fatal("wrong job")
	}
	cramped.expectNothing(50 * time.Millisecond)
	// a CPU-only worker still wins over any GPU worker
	cpuOnly := e.connect("cpuonly", slotCaps(2, 0), func(h *pb.Hello) { h.Caps.Available.MemoryBytes = 1 << 30 })
	j2 := e.submit(nil)
	if o := cpuOnly.offer(); o.JobId != j2 {
		t.Fatal("cpu-only worker not preferred")
	}
}

// A worker that refuses an offer only because its slots are taken: the job is re-queued without
// using an attempt, and is retried after a short cooldown (not the long reject cooldown).
func TestSlotsBusyRejectRetriesSoon(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.RejectCooldown = 10 * time.Minute })
	w := e.connect("w", slotCaps(2, 0), nil)
	id := e.submit(nil)
	o := w.offer()
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobAck{JobAck: &pb.JobAck{
		JobId: o.JobId, Attempt: o.Attempt, Accepted: false, Reason: "no free slots", SlotsBusy: true}}})
	e.waitStatus(id, pb.JobStatus_QUEUED)
	// the cooldown is capped at slotBusyRetry, measured on the server's clock
	w.expectNothing(60 * time.Millisecond)
	e.advance(slotBusyRetry + time.Second)
	e.srv.wake()
	o2 := w.offer()
	if o2.JobId != id || o2.Attempt != o.Attempt {
		t.Fatalf("re-offer %v after %v: the attempt must not be consumed", o2, o)
	}
	// a plain rejection keeps the long cooldown
	w.ack(o2, false, "label mismatch")
	e.waitStatus(id, pb.JobStatus_QUEUED)
	e.advance(slotBusyRetry + time.Second)
	e.srv.wake()
	w.expectNothing(80 * time.Millisecond)
}

// Usage is rebuilt from the jobs a reconnecting worker lists (and from persisted state after a
// server restart), so the server never over-offers a worker that is still busy.
func TestSlotsAccountingAfterReconnectAndRestart(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = time.Hour })
	caps := slotCaps(4, 1)
	w := e.connect("w", caps, nil)
	g := e.submit(gpuJob)
	c1 := e.submit(cpuJob(2))
	og, oc := w.offer(), w.offer()
	if og.JobId != g || oc.JobId != c1 {
		t.Fatal("offers")
	}
	w.run(og)
	w.run(oc)
	e.waitStatus(g, pb.JobStatus_RUNNING)
	e.waitStatus(c1, pb.JobStatus_RUNNING)
	wi := e.workerInfo("name-w")
	if wi.CpuSlotsFree != 1 || wi.GpuSlotsFree != 0 {
		t.Fatalf("worker info %+v", wi)
	}
	w.drop()
	eventually(t, 3*time.Second, "worker to be seen as gone", func() bool { return !e.workerInfo("name-w").Connected })
	// no offers while it is away; after reconnecting with both jobs the usage is the same
	hello := func(running ...*pb.RunningJob) func(*pb.Hello) {
		return func(h *pb.Hello) { h.Running = running }
	}
	w = e.connect("w", caps, hello(
		&pb.RunningJob{JobId: og.JobId, Attempt: og.Attempt, Phase: pb.JobPhase_PHASE_RUNNING, Slots: &pb.SlotAssignment{CpuSlots: []uint32{0}, GpuIndex: ptr(uint32(0))}},
		&pb.RunningJob{JobId: oc.JobId, Attempt: oc.Attempt, Phase: pb.JobPhase_PHASE_RUNNING, Slots: &pb.SlotAssignment{CpuSlots: []uint32{1, 2}}},
	))
	if wi := e.workerInfo("name-w"); wi.CpuSlotsFree != 1 || wi.GpuSlotsFree != 0 {
		t.Fatalf("after reconnect %+v", wi)
	}
	ji := e.get(g)
	if len(ji.Slots.GetCpuSlots()) != 1 || ji.Slots.GpuIndex == nil || *ji.Slots.GpuIndex != 0 {
		t.Errorf("job slots after reattach: %+v", ji.Slots)
	}
	more := []string{e.submit(nil), e.submit(nil), e.submit(gpuJob)}
	if o := w.offer(); o.JobId != more[0] {
		t.Fatalf("offered %s", o.JobId)
	}
	w.expectNothing(80 * time.Millisecond) // the one free cpu slot is taken; the gpu job needs the busy gpu

	// Server restart: the two running jobs are orphaned from disk and still hold their slots
	// before the worker is back.
	e.restart()
	for _, id := range []string{g, c1} {
		if e.get(id).Status != pb.JobStatus_RUNNING {
			t.Fatalf("job %s not RUNNING after restart", id)
		}
	}
	w3 := e.connect("w", caps, hello(
		&pb.RunningJob{JobId: og.JobId, Attempt: og.Attempt, Phase: pb.JobPhase_PHASE_RUNNING},
		&pb.RunningJob{JobId: oc.JobId, Attempt: oc.Attempt, Phase: pb.JobPhase_PHASE_RUNNING},
	))
	// the (requeued) younger jobs: exactly one cpu slot was free for them, no gpu slot
	if o := w3.offer(); o.JobId != more[0] {
		t.Fatalf("after restart offered %s", o.JobId)
	}
	w3.expectNothing(80 * time.Millisecond)
	if wi := e.workerInfo("name-w"); wi.CpuSlotsFree != 0 || wi.GpuSlotsFree != 0 || len(wi.RunningJobIds) != 3 {
		t.Fatalf("after restart %+v", wi)
	}

	// reconnecting WITHOUT a job it had: the attempt is abandoned and the slots are freed
	w3.drop()
	eventually(t, 3*time.Second, "disconnect", func() bool { return !e.workerInfo("name-w").Connected })
	w4 := e.connect("w", caps, hello(&pb.RunningJob{JobId: oc.JobId, Attempt: oc.Attempt, Phase: pb.JobPhase_PHASE_RUNNING}))
	// the gpu job was abandoned (attempt budget used) and, being the oldest queued job, is offered
	// first: its gpu slot and cpu slot were free again
	o := w4.offer()
	if o.JobId != g || o.Attempt <= og.Attempt {
		t.Fatalf("offered %s attempt %d, want the abandoned gpu job %s re-queued", o.JobId, o.Attempt, g)
	}
	if o2 := w4.offer(); o2.JobId != more[0] {
		t.Fatalf("then %s", o2.JobId)
	}
	w4.expectNothing(60 * time.Millisecond) // c1 (2) + gpu job (1) + one cpu job (1) = 4 slots
}

func ptr[T any](v T) *T { return &v }

// Old workers (no cpu_slots) keep the old model: max_concurrent_jobs slots, one shared GPU.
func TestSlotsLegacyWorker(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("old", gpuCaps(), func(h *pb.Hello) { h.Caps.MaxConcurrentJobs = 2 })
	a, b, c := e.submit(gpuJob), e.submit(gpuJob), e.submit(gpuJob)
	if w.offer().JobId != a || w.offer().JobId != b {
		t.Fatal("two shared-GPU jobs expected")
	}
	w.expectNothing(60 * time.Millisecond)
	if wi := e.workerInfo("name-old"); wi.CpuSlotsTotal != 2 || wi.CpuSlotsFree != 0 {
		t.Errorf("%+v", wi)
	}
	if r := e.get(c).QueueReason; !strings.Contains(r, "free cpu slots") {
		t.Errorf("reason %q", r)
	}
}

func TestSlotsSubmitValidation(t *testing.T) {
	e := newEnv(t, nil)
	_, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: e.spec(cpuJob(maxSlots + 1))})
	if err == nil || !strings.Contains(err.Error(), "cpu_slots") {
		t.Errorf("err %v", err)
	}
	if _, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: e.spec(cpuJob(maxSlots))}); err != nil {
		t.Errorf("max accepted: %v", err)
	}
}

func TestSlotsHelloValidation(t *testing.T) {
	e := newEnv(t, nil)
	c := slotCaps(4, 0)
	c.CpuSlots = maxSlots + 1
	f := e.connectRaw(wtok, &pb.Hello{WorkerId: "x", Name: "x", Caps: c})
	if m := f.recv(); m.GetReject() == nil {
		t.Errorf("oversized cpu_slots accepted: %v", m)
	}
}

func TestSlotsJobStateReportsAssignment(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", slotCaps(4, 2), nil)
	id := e.submit(gpuJob)
	o := w.offer()
	w.ack(o, true, "")
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobState{JobState: &pb.JobState{
		JobId: o.JobId, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_STAGING,
		Slots: &pb.SlotAssignment{CpuSlots: []uint32{2}, GpuIndex: ptr(uint32(1))}, FreeCpuSlots: 3, FreeGpuSlots: 1}}})
	eventually(t, 3*time.Second, "slots on the job", func() bool { return e.get(id).Slots != nil })
	s := e.get(id).Slots
	if len(s.CpuSlots) != 1 || s.CpuSlots[0] != 2 || *s.GpuIndex != 1 {
		t.Errorf("slots %+v", s)
	}
}

// Many jobs with random outcomes (success, failure, a busy refusal, cancel while running): when
// everything has ended every worker has all its slots free and holds no job.
func TestSlotsNoLeakRandomOutcomes(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.RejectCooldown = 20 * time.Millisecond })
	w := e.connect("w", slotCaps(5, 2), nil)
	r := rand.New(rand.NewSource(3))
	const total = 60
	ids := make([]string, 0, total)
	for i := 0; i < total; i++ {
		switch r.Intn(3) {
		case 0:
			ids = append(ids, e.submit(gpuJob))
		case 1:
			ids = append(ids, e.submit(cpuJob(uint32(1+r.Intn(3)))))
		default:
			ids = append(ids, e.submit(nil))
		}
	}
	cancelled := map[string]bool{}
	running := map[string]*pb.JobOffer{}
	busyOnce := map[string]bool{}
	deadline := time.Now().Add(30 * time.Second)
	done := func() bool {
		for _, id := range ids {
			if !isTerminal(e.get(id).Status) {
				return false
			}
		}
		return true
	}
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("jobs did not all finish")
		}
		var m *pb.ServerMessage
		select {
		case m = <-w.in:
		case <-time.After(30 * time.Millisecond):
			// nothing offered: finish one of the running jobs to free slots
			for id, o := range running {
				delete(running, id)
				w.result(o, 0, "ok")
				break
			}
			continue
		}
		switch {
		case m.GetOffer() != nil:
			o := m.GetOffer()
			switch k := r.Intn(10); {
			case k == 0 && !busyOnce[o.JobId]: // refuse as busy, once per job
				busyOnce[o.JobId] = true
				w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobAck{JobAck: &pb.JobAck{
					JobId: o.JobId, Attempt: o.Attempt, Reason: "no free slots", SlotsBusy: true}}})
			default:
				w.run(o)
				switch k {
				case 1, 2: // fails
					w.result(o, 3, "guest_exit")
				case 3: // user cancels it while it runs
					cancelled[o.JobId] = true
					running[o.JobId] = o
					e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: o.JobId})
				case 4, 5:
					running[o.JobId] = o // ends later
				default:
					w.result(o, 0, "ok")
				}
			}
		case m.GetCancel() != nil:
			c := m.GetCancel()
			if o := running[c.JobId]; o != nil {
				delete(running, c.JobId)
				w.result(o, 130, "canceled")
			}
		}
	}
	for id := range running {
		t.Errorf("%s still running at the fake worker", id)
	}
	eventually(t, 5*time.Second, "all slots free", func() bool {
		wi := e.workerInfo("name-w")
		return wi.CpuSlotsFree == 5 && wi.GpuSlotsFree == 2 && len(wi.RunningJobIds) == 0
	})
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	for _, wk := range e.srv.workers {
		if len(wk.running) != 0 {
			t.Errorf("worker %s still holds %d jobs", wk.name, len(wk.running))
		}
	}
	for id := range cancelled {
		if st := e.srv.jobs[id].status; st != pb.JobStatus_CANCELED && st != pb.JobStatus_SUCCEEDED && st != pb.JobStatus_FAILED {
			t.Errorf("cancelled job %s ended %v", id, st)
		}
	}
}
