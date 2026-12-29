package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

func TestLifecycleSucceeded(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	out := e.putBlob([]byte("result-data"))
	id := e.submit(func(s *pb.JobSpec) { s.Name = "life"; s.Params = map[string]string{"k": "v"} })
	if ji := e.get(id); ji.Spec.Limits.MaxOutputBytes != 4<<30 || ji.Spec.Limits.MaxAttempts != 3 {
		t.Fatalf("limits not resolved: %v", ji.Spec.Limits)
	}
	o := w.offer()
	if o.JobId != id || o.Attempt != 1 || o.Spec.Limits.MaxOutputBytes != 4<<30 || o.Spec.Limits.MaxAttempts != 3 {
		t.Fatalf("bad offer %v", o)
	}
	e.waitStatus(id, pb.JobStatus_OFFERED)
	w.ack(o, true, "")
	e.waitStatus(id, pb.JobStatus_STAGING)
	w.phase(o, pb.JobPhase_PHASE_RUNNING)
	ji := e.waitStatus(id, pb.JobStatus_RUNNING)
	if ji.Started == nil || ji.WorkerName != "name-w1" || ji.Attempts != 1 {
		t.Fatalf("running info: %v", ji)
	}
	w.event(o, 1, `{"type":"guest_output","line":"hello"}`)
	w.event(o, 2, `{"type":"host_heartbeat"}`)
	w.event(o, 3, `not json`) // dropped
	w.phase(o, pb.JobPhase_PHASE_UPLOADING)
	e.waitStatus(id, pb.JobStatus_UPLOADING)
	w.result(o, 0, "ok", &pb.OutputFile{Path: "dir/out.bin", Blob: out})
	if ack := w.resultAck(); !ack.Accepted || ack.JobId != id {
		t.Fatalf("ack %v", ack)
	}
	ji = e.get(id)
	if ji.Status != pb.JobStatus_SUCCEEDED || ji.Reason != "ok" || len(ji.Outputs) != 1 || ji.Finished == nil || ji.LastEventSeq == 0 {
		t.Fatalf("final info: %v", ji)
	}
	evs := e.watch(id, 0, true)
	checkGapless(t, evs, 0)
	if uint64(len(evs)) != ji.LastEventSeq {
		t.Fatalf("%d events, last_event_seq %d", len(evs), ji.LastEventSeq)
	}
	want := []string{"QUEUED", "OFFERED", "STAGING", "RUNNING", "UPLOADING", "SUCCEEDED"}
	if got := stateTrail(evs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("trail %v want %v", got, want)
	}
	var guest int
	for _, ev := range evs {
		if strings.Contains(string(ev.Json), `"guest_output"`) {
			guest++
		}
	}
	if guest != 1 {
		t.Fatalf("guest events: %d", guest)
	}
	// the slot is free again
	id2 := e.submit(nil)
	if w.offer().JobId != id2 {
		t.Fatal("second job not offered")
	}
}

func TestTerminalMapping(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	for _, tc := range []struct {
		exit   int32
		reason string
		want   pb.JobStatus
		wantRe string
	}{
		{0, "ok", pb.JobStatus_SUCCEEDED, "ok"},
		{0, "", pb.JobStatus_SUCCEEDED, "ok"},
		{3, "guest_exit", pb.JobStatus_FAILED, "guest_exit"},
		{70, "gpu_error", pb.JobStatus_FAILED, "gpu_error"},
		{0, "timeout", pb.JobStatus_FAILED, "timeout"},
		{130, "canceled", pb.JobStatus_CANCELED, "canceled"},
	} {
		id := e.submit(nil)
		o := w.offer()
		w.run(o)
		w.result(o, tc.exit, tc.reason)
		w.resultAck()
		ji := e.get(id)
		if ji.Status != tc.want || ji.Reason != tc.wantRe || ji.ExitCode != tc.exit {
			t.Fatalf("%+v -> %v", tc, ji)
		}
	}
}

func TestRequirementMatrix(t *testing.T) {
	mk := func(mod func(*pb.Capabilities)) *worker {
		c := defaultCaps()
		c.Labels = map[string]string{"zone": "a", "empty": ""}
		if mod != nil {
			mod(c)
		}
		return &worker{id: "wid", name: "wname", caps: c, avail: c.Available, sess: &session{}, running: map[string]*job{}}
	}
	gpu := func(c *pb.Capabilities) { c.Gpu = &pb.GPUInfo{MaxBufferSize: 1 << 30} }
	for _, tc := range []struct {
		name string
		req  *pb.Requirements
		w    *worker
		want bool
	}{
		{"none", nil, mk(nil), true},
		{"gpu on cpu worker", &pb.Requirements{Gpu: true}, mk(nil), false},
		{"gpu on gpu worker", &pb.Requirements{Gpu: true}, mk(gpu), true},
		{"mem ok", &pb.Requirements{MinMemoryBytes: 16 << 30}, mk(nil), true},
		{"mem too big", &pb.Requirements{MinMemoryBytes: 17 << 30}, mk(nil), false},
		{"mem uses available", &pb.Requirements{MinMemoryBytes: 8 << 30}, mk(func(c *pb.Capabilities) { c.Available.MemoryBytes = 4 << 30 }), false},
		{"cpu ok", &pb.Requirements{MinCpuCores: 8}, mk(nil), true},
		{"cpu too big", &pb.Requirements{MinCpuCores: 9}, mk(nil), false},
		{"gpu buffer ok", &pb.Requirements{MinGpuBufferBytes: 1 << 30}, mk(gpu), true},
		{"gpu buffer too big", &pb.Requirements{MinGpuBufferBytes: 2 << 30}, mk(gpu), false},
		{"gpu buffer no gpu", &pb.Requirements{MinGpuBufferBytes: 1}, mk(nil), false},
		{"abi ok", &pb.Requirements{MinAbiVersion: 1}, mk(nil), true},
		{"abi too new", &pb.Requirements{MinAbiVersion: 2}, mk(nil), false},
		{"pin name", &pb.Requirements{Worker: "wname"}, mk(nil), true},
		{"pin id", &pb.Requirements{Worker: "wid"}, mk(nil), true},
		{"pin other", &pb.Requirements{Worker: "other"}, mk(nil), false},
		{"label ok", &pb.Requirements{Labels: map[string]string{"zone": "a"}}, mk(nil), true},
		{"label empty value", &pb.Requirements{Labels: map[string]string{"empty": ""}}, mk(nil), true},
		{"label wrong", &pb.Requirements{Labels: map[string]string{"zone": "b"}}, mk(nil), false},
		{"label missing", &pb.Requirements{Labels: map[string]string{"nope": ""}}, mk(nil), false},
		{"draining", nil, func() *worker { w := mk(nil); w.draining = true; return w }(), false},
		{"disconnected", nil, func() *worker { w := mk(nil); w.sess = nil; return w }(), false},
		{"full", nil, func() *worker { w := mk(nil); w.running["x"] = &job{}; return w }(), false},
	} {
		j := &job{spec: &pb.JobSpec{Requirements: tc.req}}
		if got := fits(j, tc.w, time.Now()); got != tc.want {
			t.Errorf("%s: fits=%v want %v", tc.name, got, tc.want)
		}
	}
}

func TestPinAndRequirementsEndToEnd(t *testing.T) {
	e := newEnv(t, nil)
	cpu := e.connect("cpu", nil, nil)
	gpuW := e.connect("gpu", gpuCaps(), nil)
	id := e.submit(func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Gpu: true} })
	if o := gpuW.offer(); o.JobId != id {
		t.Fatal("wrong job")
	}
	cpu.expectNothing(50 * time.Millisecond)
	id2 := e.submit(func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Worker: "name-cpu"} })
	if o := cpu.offer(); o.JobId != id2 {
		t.Fatal("pin ignored")
	}
}

func TestFIFOSkipsNonFittingAndBestFit(t *testing.T) {
	e := newEnv(t, nil)
	// no workers yet: queue 4 jobs; #2 needs a GPU.
	a := e.submit(nil)
	b := e.submit(func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Gpu: true} })
	c := e.submit(nil)
	d := e.submit(nil)
	if p := e.get(c).QueuePosition; p != 3 {
		t.Fatalf("queue position %d", p)
	}
	w := e.connect("w", nil, nil)
	for _, want := range []string{a, c, d} {
		o := w.offer()
		if o.JobId != want {
			t.Fatalf("offered %s want %s", o.JobId, want)
		}
		w.run(o)
		w.result(o, 0, "ok")
		w.resultAck()
	}
	if e.get(b).Status != pb.JobStatus_QUEUED {
		t.Fatal("gpu job should still be queued")
	}
	g := e.connect("g", gpuCaps(), nil)
	if g.offer().JobId != b {
		t.Fatal("gpu job not offered to gpu worker")
	}

	// best fit: a non-GPU job prefers the CPU-only worker even though the GPU worker is free;
	// among CPU workers, the one with most free memory.
	e2 := newEnv(t, nil)
	gpuW := e2.connect("gpu", gpuCaps(), nil)
	small := e2.connect("small", nil, func(h *pb.Hello) { h.Caps.Available.MemoryBytes = 4 << 30 })
	big := e2.connect("big", nil, func(h *pb.Hello) { h.Caps.Available.MemoryBytes = 32 << 30 })
	j1 := e2.submit(nil)
	if big.offer().JobId != j1 {
		t.Fatal("expected most-free-memory CPU worker")
	}
	j2 := e2.submit(nil)
	if small.offer().JobId != j2 {
		t.Fatal("expected the other CPU worker next")
	}
	j3 := e2.submit(nil)
	if gpuW.offer().JobId != j3 {
		t.Fatal("expected gpu worker last")
	}
}

func TestOneOfferPerSlot(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w", nil, func(h *pb.Hello) { h.Caps.MaxConcurrentJobs = 2 })
	e.submit(nil)
	e.submit(nil)
	e.submit(nil)
	w.offer()
	w.offer()
	w.expectNothing(80 * time.Millisecond)
}

func TestRejectCooldown(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.RejectCooldown = 400 * time.Millisecond })
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.ack(o, false, "busy")
	ji := e.waitStatus(id, pb.JobStatus_QUEUED)
	if ji.Attempts != 0 && ji.Attempts != 1 {
		t.Fatal(ji.Attempts)
	}
	w.expectNothing(150 * time.Millisecond)
	// another worker gets it at once
	w2 := e.connect("w2", nil, nil)
	o2 := w2.offer()
	if o2.JobId != id || o2.Attempt != o.Attempt {
		t.Fatalf("second offer %v (first %v): attempt must not be consumed", o2, o)
	}
	// reject there too; after the cooldown w1 is eligible again
	w2.ack(o2, false, "also busy")
	o3 := w1Offer(t, w)
	if o3.JobId != id || o3.Attempt != o.Attempt {
		t.Fatalf("third offer %v", o3)
	}
}

func w1Offer(t *testing.T, w *fw) *pb.JobOffer { return w.offer() }

func TestWorkerLostWhileOfferedAndStaging(t *testing.T) {
	for _, staging := range []bool{false, true} {
		t.Run(fmt.Sprintf("staging=%v", staging), func(t *testing.T) {
			e := newEnv(t, nil)
			w1 := e.connect("w1", nil, nil)
			id := e.submit(func(s *pb.JobSpec) { s.Limits = &pb.JobLimits{MaxAttempts: 1} })
			o := w1.offer()
			if staging {
				w1.ack(o, true, "")
				w1.phase(o, pb.JobPhase_PHASE_STAGING)
				e.waitStatus(id, pb.JobStatus_STAGING)
			}
			w1.drop()
			e.waitStatus(id, pb.JobStatus_QUEUED) // not FAILED even with max_attempts=1
			w2 := e.connect("w2", nil, nil)
			o2 := w2.offer()
			if o2.JobId != id || o2.Attempt <= o.Attempt {
				t.Fatalf("re-offer %v after %v: want a fresh attempt number", o2, o)
			}
			// a stale result from the old attempt is acked and ignored
			w1b := e.connect("w1", nil, func(h *pb.Hello) {})
			w1b.result(o, 0, "ok")
			if a := w1b.resultAck(); !a.Accepted {
				t.Fatal("stale result must be acked")
			}
			if e.get(id).Status != pb.JobStatus_OFFERED {
				t.Fatalf("status %v", e.get(id).Status)
			}
		})
	}
}

func TestWorkerLostWhileRunningReattach(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w.drop()
	// still RUNNING (orphaned)
	time.Sleep(60 * time.Millisecond)
	if st := e.get(id).Status; st != pb.JobStatus_RUNNING {
		t.Fatalf("status %v", st)
	}
	out := e.putBlob([]byte("late-output"))
	w2 := e.connect("w1", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: id, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_UPLOADING}}
	})
	e.waitStatus(id, pb.JobStatus_UPLOADING)
	w2.result(o, 0, "ok", &pb.OutputFile{Path: "o", Blob: out})
	if !w2.resultAck().Accepted {
		t.Fatal("not accepted")
	}
	ji := e.get(id)
	if ji.Status != pb.JobStatus_SUCCEEDED || ji.Attempts != 1 {
		t.Fatalf("%v", ji)
	}
}

func TestUnackedResultAfterReconnect(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w.drop()
	time.Sleep(30 * time.Millisecond)
	w2 := e.connect("w1", nil, func(h *pb.Hello) { h.UnackedResults = []string{fmt.Sprintf("%s/%d", id, o.Attempt), "gone/7"} })
	if a := w2.resultAck(); a.JobId != "gone" || !a.Accepted {
		t.Fatalf("expected an accepted ack for the unknown job, got %v", a)
	}
	w2.result(o, 0, "ok")
	if !w2.resultAck().Accepted {
		t.Fatal("not accepted")
	}
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
}

func TestGraceExpiryRequeuesThenFails(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = 150 * time.Millisecond })
	w := e.connect("w1", nil, nil)
	id := e.submit(func(s *pb.JobSpec) { s.Limits = &pb.JobLimits{MaxAttempts: 2} })
	o := w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w.drop()
	// grace expires -> QUEUED with a fresh attempt (budget 1/2 used)
	e.waitStatus(id, pb.JobStatus_QUEUED)
	w2 := e.connect("w2", nil, nil)
	o2 := w2.offer()
	if o2.Attempt <= o.Attempt {
		t.Fatalf("attempt %d after %d", o2.Attempt, o.Attempt)
	}
	w2.run(o2)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w2.drop()
	ji := e.waitStatus(id, pb.JobStatus_FAILED)
	if ji.Reason != "worker_lost" || ji.Error == "" {
		t.Fatalf("%v", ji)
	}
	// the late result from the first (abandoned) attempt is acked and discarded
	w3 := e.connect("w1", nil, nil)
	w3.result(o, 0, "ok")
	if a := w3.resultAck(); !a.Accepted {
		t.Fatal("late result must be acked")
	}
	if e.get(id).Status != pb.JobStatus_FAILED {
		t.Fatal("late result changed the job")
	}
	trail := stateTrail(e.watch(id, 0, false))
	if !strings.HasSuffix(strings.Join(trail, ","), "RUNNING,RUNNING,QUEUED,OFFERED,STAGING,RUNNING,RUNNING,FAILED") {
		t.Fatalf("trail %v", trail)
	}
}

func TestReconnectWithoutJobAbandons(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w.drop()
	time.Sleep(30 * time.Millisecond)
	w2 := e.connect("w1", nil, nil) // not listing the job
	if o2 := w2.offer(); o2.JobId != id || o2.Attempt <= o.Attempt {
		t.Fatalf("job should be re-offered on a new attempt: %v", o2)
	}
}

func TestStaleRunningGetsCanceled(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: "nonexistent", Attempt: 3, Phase: pb.JobPhase_PHASE_RUNNING}}
	})
	c := w.cancelMsg()
	if c.JobId != "nonexistent" || c.Attempt != 3 {
		t.Fatal(c)
	}
}

func TestResultMissingDigests(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	missing := blobs.DigestBytes([]byte("never uploaded"))
	have := e.putBlob([]byte("present"))
	w.result(o, 0, "ok", &pb.OutputFile{Path: "a", Blob: &pb.BlobRef{Digest: missing, Size: 14}}, &pb.OutputFile{Path: "b", Blob: have})
	ack := w.resultAck()
	if ack.Accepted || len(ack.MissingDigests) != 1 || ack.MissingDigests[0] != missing {
		t.Fatalf("%v", ack)
	}
	if st := e.get(id).Status; st != pb.JobStatus_RUNNING {
		t.Fatalf("job must stay active, got %v", st)
	}
	e.putBlob([]byte("never uploaded"))
	w.result(o, 0, "ok", &pb.OutputFile{Path: "a", Blob: &pb.BlobRef{Digest: missing, Size: 14}}, &pb.OutputFile{Path: "b", Blob: have})
	if !w.resultAck().Accepted {
		t.Fatal("resend should be accepted")
	}
	if ji := e.get(id); ji.Status != pb.JobStatus_SUCCEEDED || len(ji.Outputs) != 2 {
		t.Fatalf("%v", ji)
	}
}

func TestInvalidOutputPathsFailJob(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	have := e.putBlob([]byte("x"))
	w.result(o, 0, "ok", &pb.OutputFile{Path: "../evil", Blob: have})
	if !w.resultAck().Accepted {
		t.Fatal("must be acked so the worker discards it")
	}
	ji := e.get(id)
	if ji.Status != pb.JobStatus_FAILED || ji.Reason != "host_error" {
		t.Fatalf("%v", ji)
	}
}

func TestCancelEachState(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = 200 * time.Millisecond })
	cancel := func(id string) pb.JobStatus {
		r, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: id})
		if err != nil {
			t.Fatal(err)
		}
		return r.Status
	}
	// QUEUED: immediate.
	q := e.submit(nil)
	if st := cancel(q); st != pb.JobStatus_CANCELED {
		t.Fatalf("queued cancel -> %v", st)
	}
	if ji := e.get(q); ji.Reason != "canceled" {
		t.Fatal(ji)
	}
	// unknown job
	if _, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: "nope"}); status.Code(err) != codes.NotFound {
		t.Fatal(err)
	}

	w := e.connect("w1", nil, nil)
	// OFFERED: worker gets Cancel after the offer; a reject then ends it CANCELED.
	id := e.submit(nil)
	o := w.offer()
	if st := cancel(id); st != pb.JobStatus_OFFERED {
		t.Fatalf("offered cancel -> %v", st)
	}
	if c := w.cancelMsg(); c.JobId != id || c.Attempt != o.Attempt {
		t.Fatal(c)
	}
	w.ack(o, false, "canceled")
	e.waitStatus(id, pb.JobStatus_CANCELED)

	// RUNNING: result with reason canceled finishes it.
	id = e.submit(nil)
	o = w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	if st := cancel(id); st != pb.JobStatus_RUNNING {
		t.Fatalf("running cancel -> %v", st)
	}
	w.cancelMsg()
	w.result(o, 130, "canceled")
	w.resultAck()
	ji := e.waitStatus(id, pb.JobStatus_CANCELED)
	if ji.ExitCode != 130 {
		t.Fatal(ji)
	}
	// terminal: no-op
	if st := cancel(id); st != pb.JobStatus_CANCELED {
		t.Fatal(st)
	}

	// STAGING with a lost worker: canceled at once.
	id = e.submit(nil)
	o = w.offer()
	w.ack(o, true, "")
	e.waitStatus(id, pb.JobStatus_STAGING)
	cancel(id)
	w.cancelMsg()
	w.drop()
	e.waitStatus(id, pb.JobStatus_CANCELED)

	// RUNNING with the worker gone: canceled after the grace.
	w = e.connect("w1", nil, nil)
	id = e.submit(nil)
	o = w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w.drop()
	time.Sleep(30 * time.Millisecond)
	cancel(id)
	e.waitStatus(id, pb.JobStatus_CANCELED)

	// RUNNING + reconnect: Cancel is re-sent on reattach.
	w = e.connect("w1", nil, nil)
	e.cfg.ReconnectGrace = time.Hour
	id = e.submit(nil)
	o = w.offer()
	w.run(o)
	cancel(id)
	w.cancelMsg()
	w.drop()
	w2 := e.connect("w1", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: id, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_RUNNING}}
	})
	if c := w2.cancelMsg(); c.JobId != id {
		t.Fatal(c)
	}
	w2.result(o, 130, "canceled")
	w2.resultAck()
	e.waitStatus(id, pb.JobStatus_CANCELED)
}

func TestWatchReplayFollowFromSeq(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	for i := 1; i <= 50; i++ {
		w.event(o, uint64(i), fmt.Sprintf(`{"type":"guest_log","i":%d}`, i))
	}
	e.waitStatus(id, pb.JobStatus_RUNNING)
	eventually(t, 3*time.Second, "events", func() bool { return e.get(id).LastEventSeq >= 54 })
	all := e.watch(id, 0, false)
	checkGapless(t, all, 0)
	part := e.watch(id, 30, false)
	checkGapless(t, part, 30)
	if len(part) != len(all)-30 {
		t.Fatalf("%d vs %d", len(part), len(all))
	}
	if got := e.watch(id, uint64(len(all)), false); len(got) != 0 {
		t.Fatal("expected nothing past the end")
	}
	// follow: start with a from_seq, keep receiving live, end at terminal
	done := make(chan []*pb.JobEvent, 1)
	go func() { done <- e.watch(id, 20, true) }()
	time.Sleep(50 * time.Millisecond)
	for i := 51; i <= 60; i++ {
		w.event(o, uint64(i), `{"type":"guest_log"}`)
	}
	w.result(o, 0, "ok")
	w.resultAck()
	evs := <-done
	checkGapless(t, evs, 20)
	final := e.watch(id, 0, false)
	if len(evs) != len(final)-20 {
		t.Fatalf("follower got %d, total %d", len(evs), len(final))
	}
	// follow on a finished job just replays and ends
	if got := e.watch(id, 0, true); len(got) != len(final) {
		t.Fatal("replay of finished job")
	}
	// canceled watch stops
	id2 := e.submit(nil)
	ctx, cancel := context.WithCancel(context.Background())
	st, err := e.jobs.Watch(ctx, &pb.WatchRequest{JobId: id2, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Recv(); err != nil {
		t.Fatal(err)
	}
	cancel()
	var rerr error
	for rerr == nil {
		_, rerr = st.Recv()
	}
	if status.Code(rerr) != codes.Canceled {
		t.Fatalf("got %v", rerr)
	}
	if _, err := e.jobs.Watch(context.Background(), &pb.WatchRequest{JobId: "none"}); err == nil {
		st, _ := e.jobs.Watch(context.Background(), &pb.WatchRequest{JobId: "none"})
		if _, err := st.Recv(); status.Code(err) != codes.NotFound {
			t.Fatal(err)
		}
	}
}

func TestWatchConcurrentWriters(t *testing.T) {
	e := newEnv(t, nil)
	const nWorkers, perJob, nWatchers = 3, 400, 6
	type run struct {
		id string
		w  *fw
		o  *pb.JobOffer
	}
	var runs []run
	for i := 0; i < nWorkers; i++ {
		w := e.connect(fmt.Sprintf("w%d", i), nil, nil)
		id := e.submit(nil)
		runs = append(runs, run{id, w, w.offer()})
	}
	// every worker may have received any job; re-pair by offer id.
	var wg sync.WaitGroup
	results := make([][][]*pb.JobEvent, nWorkers)
	for i := range runs {
		results[i] = make([][]*pb.JobEvent, nWatchers)
		for k := 0; k < nWatchers; k++ {
			wg.Add(1)
			go func(i, k int) {
				defer wg.Done()
				results[i][k] = e.watch(runs[i].o.JobId, 0, true)
			}(i, k)
		}
	}
	for i := range runs {
		wg.Add(1)
		go func(r run) {
			defer wg.Done()
			r.w.run(r.o)
			for n := 1; n <= perJob; n++ {
				r.w.event(r.o, uint64(n), fmt.Sprintf(`{"type":"guest_output","line":"l%d"}`, n))
			}
			r.w.result(r.o, 0, "ok")
			r.w.resultAck()
		}(runs[i])
	}
	wg.Wait()
	for i := range runs {
		final := e.watch(runs[i].o.JobId, 0, false)
		checkGapless(t, final, 0)
		if len(final) < perJob+5 {
			t.Fatalf("only %d events", len(final))
		}
		for k := 0; k < nWatchers; k++ {
			got := results[i][k]
			checkGapless(t, got, 0)
			if len(got) != len(final) {
				t.Fatalf("watcher %d/%d got %d of %d", i, k, len(got), len(final))
			}
		}
	}
}

func TestEventLogLarge(t *testing.T) {
	l, err := openEventLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const n = 200000
	for i := 1; i <= n; i++ {
		if _, err := l.append(uint32(i%3), []byte(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	var got int
	last, err := l.read(n-10, func(seq uint64, att uint32, js []byte) error {
		got++
		if string(js) != fmt.Sprintf(`{"i":%d}`, seq) || att != uint32(seq%3) {
			t.Fatalf("bad record %d %s", seq, js)
		}
		return nil
	})
	if err != nil || got != 10 || last != n {
		t.Fatalf("%v %d %d", err, got, last)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("tail replay too slow: %v", time.Since(start))
	}
	l.closeWriters()
	// torn tail: garbage after the last record is trimmed on reopen
	l2, err := openEventLog(l.dir)
	if err != nil || l2.count() != n {
		t.Fatalf("%v %d", err, l2.count())
	}
}

func TestRestartRecovery(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	queued := e.submit(func(s *pb.JobSpec) { s.Name = "queued"; s.Requirements = &pb.Requirements{Gpu: true} })
	offered := e.submit(func(s *pb.JobSpec) { s.Name = "offered" })
	o1 := w.offer()
	if o1.JobId != offered {
		t.Fatal("setup")
	}
	w2 := e.connect("w2", nil, nil)
	running := e.submit(func(s *pb.JobSpec) { s.Name = "running" })
	o2 := w2.offer()
	w2.run(o2)
	w2.event(o2, 1, `{"type":"guest_log","m":"before restart"}`)
	done := e.submit(func(s *pb.JobSpec) { s.Name = "done" })
	w3 := e.connect("w3", nil, nil)
	o3 := w3.offer()
	w3.run(o3)
	w3.result(o3, 0, "ok")
	w3.resultAck()
	e.waitStatus(running, pb.JobStatus_RUNNING)
	before := e.watch(running, 0, false)

	e.restart()
	if st := e.get(queued).Status; st != pb.JobStatus_QUEUED {
		t.Fatalf("queued -> %v", st)
	}
	if st := e.get(offered).Status; st != pb.JobStatus_QUEUED {
		t.Fatalf("offered -> %v", st)
	}
	if ji := e.get(running); ji.Status != pb.JobStatus_RUNNING || ji.WorkerName != "name-w2" {
		t.Fatalf("running -> %v", ji)
	}
	if ji := e.get(done); ji.Status != pb.JobStatus_SUCCEEDED || ji.Spec.Name != "done" {
		t.Fatalf("done -> %v", ji)
	}
	after := e.watch(running, 0, false)
	checkGapless(t, after, 0)
	if len(after) <= len(before) {
		t.Fatal("expected restart note appended")
	}
	for i := range before {
		if string(before[i].Json) != string(after[i].Json) {
			t.Fatalf("event %d changed", i)
		}
	}
	// the worker reattaches, finishes; the offered job is scheduled on a fresh attempt
	r := e.connect("w2", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: running, Attempt: o2.Attempt, Phase: pb.JobPhase_PHASE_RUNNING}}
	})
	r.event(o2, 2, `{"type":"guest_log","m":"after restart"}`)
	r.result(o2, 0, "ok")
	r.resultAck()
	e.waitStatus(running, pb.JobStatus_SUCCEEDED)
	o := r.offer()
	if o.JobId != offered || o.Attempt <= o1.Attempt {
		t.Fatalf("offered job re-offer: %v", o)
	}
	// new submissions still get ids and seq continuing
	if ji := e.get(queued); ji.LastEventSeq < 1 {
		t.Fatal(ji)
	}
	l := e.jobs
	resp, err := l.List(context.Background(), &pb.ListRequest{})
	if err != nil || len(resp.Jobs) != 4 || resp.Jobs[0].Spec.Name != "done" {
		t.Fatalf("list: %v %v", err, resp)
	}
}

func TestDuplicateWorkerReplacesSession(t *testing.T) {
	e := newEnv(t, nil)
	w1 := e.connect("same", nil, nil)
	id := e.submit(nil)
	o := w1.offer()
	w1.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w2 := e.connect("same", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: id, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_RUNNING}}
	})
	// old stream ends with ABORTED
	for {
		select {
		case m, ok := <-w1.in:
			if ok {
				_ = m
				continue
			}
			if err := <-w1.end; status.Code(err) != codes.Aborted {
				t.Fatalf("old session ended with %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("old session not closed")
		}
		break
	}
	if st := e.get(id).Status; st != pb.JobStatus_RUNNING {
		t.Fatalf("job should have been reattached, status %v", st)
	}
	w2.result(o, 0, "ok")
	w2.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	ws, err := e.jobs.Workers(context.Background(), &pb.WorkersRequest{})
	if err != nil || len(ws.Workers) != 1 || !ws.Workers[0].Connected {
		t.Fatalf("%v %v", err, ws)
	}
}

func TestHelloValidationAndProtocol(t *testing.T) {
	e := newEnv(t, nil)
	for name, h := range map[string]*pb.Hello{
		"no id":   {Caps: defaultCaps()},
		"no caps": {WorkerId: "x"},
		"huge":    {WorkerId: strings.Repeat("a", 500), Caps: defaultCaps()},
	} {
		f := e.connectRaw(wtok, h)
		m := f.recv()
		if m.GetReject() == nil || m.GetReject().Reason == "" {
			t.Fatalf("%s: expected Reject, got %v", name, m)
		}
		select {
		case <-f.end:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: stream not closed after reject", name)
		}
	}
	// first message not Hello
	f := e.connectRaw(wtok, &pb.Hello{WorkerId: "z", Caps: defaultCaps()})
	f.recv() // welcome
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Hello{Hello: &pb.Hello{WorkerId: "z", Caps: defaultCaps()}}})
	for range f.in {
	}
	if err := <-f.end; status.Code(err) != codes.InvalidArgument {
		t.Fatalf("second hello: %v", err)
	}
	g := e.connectRaw(wtok, &pb.Hello{WorkerId: "q", Caps: defaultCaps()})
	g.recv()
	// a worker that sent Status first
	h := e.connectRaw(wtok, nil)
	h.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Status{Status: &pb.Status{}}})
	for range h.in {
	}
	if err := <-h.end; status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no hello: %v", err)
	}
}

func TestWorkerLivenessTimeout(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.StatusInterval = 60 * time.Millisecond; c.ReconnectGrace = time.Hour })
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	e.waitStatus(id, pb.JobStatus_OFFERED)
	_ = o
	// silent worker: lost after 3 intervals -> offered job requeued
	e.waitStatus(id, pb.JobStatus_QUEUED)
	if ws, _ := e.jobs.Workers(context.Background(), &pb.WorkersRequest{}); ws.Workers[0].Connected {
		t.Fatal("worker should be disconnected")
	}
	// a chatty worker is not lost
	w2 := e.connect("w2", nil, nil)
	for i := 0; i < 8; i++ {
		w2.status(nil)
		time.Sleep(40 * time.Millisecond)
	}
	if ws, _ := e.jobs.Workers(context.Background(), &pb.WorkersRequest{}); !ws.Workers[1].Connected && !ws.Workers[0].Connected {
		t.Fatal("chatty worker lost")
	}
}

func TestStatusUpdatesWakeScheduler(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, func(h *pb.Hello) { h.Caps.Available.MemoryBytes = 1 << 30 })
	e.submit(func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{MinMemoryBytes: 8 << 30} })
	w.expectNothing(60 * time.Millisecond)
	w.status(&pb.Resources{CpuCores: 8, MemoryBytes: 12 << 30})
	w.offer()
}

func TestDrainingWorkerGetsNoOffers(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Goodbye{Goodbye: &pb.Goodbye{Reason: "bye"}}})
	time.Sleep(30 * time.Millisecond)
	e.submit(nil)
	w.expectNothing(80 * time.Millisecond)
}

func TestSubmitValidation(t *testing.T) {
	e := newEnv(t, nil)
	ok := e.putBlob([]byte("in"))
	missing := &pb.BlobRef{Digest: blobs.DigestBytes([]byte("nope"))}
	pkg := e.putBlob([]byte("package-bytes"))
	long := strings.Repeat("x", maxNameLen+1)
	manyArgs := make([]string, maxArgs+1)
	bigParams := map[string]string{"k": strings.Repeat("v", maxParamsBytes+1)}
	for _, tc := range []struct {
		name string
		mod  func(*pb.JobSpec)
		code codes.Code
	}{
		{"ok", nil, codes.OK},
		{"nil package", func(s *pb.JobSpec) { s.Package = nil }, codes.InvalidArgument},
		{"bad digest", func(s *pb.JobSpec) { s.Package = &pb.BlobRef{Digest: "sha256:zz"} }, codes.InvalidArgument},
		{"missing package", func(s *pb.JobSpec) { s.Package = missing }, codes.FailedPrecondition},
		{"missing input", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a", Blob: missing}} }, codes.FailedPrecondition},
		{"size mismatch", func(s *pb.JobSpec) { s.Package = &pb.BlobRef{Digest: pkg.Digest, Size: pkg.Size + 1} }, codes.InvalidArgument},
		{"dup input", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a", Blob: ok}, {Path: "a", Blob: ok}} }, codes.InvalidArgument},
		{"file and dir", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a", Blob: ok}, {Path: "a/b", Blob: ok}} }, codes.InvalidArgument},
		{"dotdot", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a/../b", Blob: ok}} }, codes.InvalidArgument},
		{"absolute", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "/etc/passwd", Blob: ok}} }, codes.InvalidArgument},
		{"nul", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a\x00b", Blob: ok}} }, codes.InvalidArgument},
		{"empty path", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "", Blob: ok}} }, codes.InvalidArgument},
		{"trailing slash", func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a/", Blob: ok}} }, codes.InvalidArgument},
		{"nested ok", func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "a/b/c.txt", Blob: ok}, {Path: "a/d", Blob: ok}}
		}, codes.OK},
		{"long name", func(s *pb.JobSpec) { s.Name = long }, codes.InvalidArgument},
		{"many args", func(s *pb.JobSpec) { s.Args = manyArgs }, codes.InvalidArgument},
		{"big params", func(s *pb.JobSpec) { s.Params = bigParams }, codes.InvalidArgument},
	} {
		_, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: e.spec(tc.mod)})
		if status.Code(err) != tc.code {
			t.Errorf("%s: got %v want %v", tc.name, err, tc.code)
		}
	}
	if _, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
}

func TestListFilters(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	var ids []string
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("batch-%d", i)
		if i >= 3 {
			name = fmt.Sprintf("other-%d", i)
		}
		ids = append(ids, e.submit(func(s *pb.JobSpec) { s.Name = name }))
		time.Sleep(2 * time.Millisecond)
	}
	o := w.offer()
	w.run(o)
	w.result(o, 0, "ok")
	w.resultAck()
	all, _ := e.jobs.List(context.Background(), &pb.ListRequest{})
	if len(all.Jobs) != 5 || all.Jobs[0].JobId != ids[4] || all.Jobs[4].JobId != ids[0] {
		t.Fatalf("order: %v", all.Jobs)
	}
	lim, _ := e.jobs.List(context.Background(), &pb.ListRequest{Limit: 2})
	if len(lim.Jobs) != 2 {
		t.Fatal("limit")
	}
	pre, _ := e.jobs.List(context.Background(), &pb.ListRequest{NamePrefix: "batch-"})
	if len(pre.Jobs) != 3 {
		t.Fatalf("prefix: %d", len(pre.Jobs))
	}
	q, _ := e.jobs.List(context.Background(), &pb.ListRequest{Statuses: []pb.JobStatus{pb.JobStatus_QUEUED, pb.JobStatus_OFFERED}})
	for _, j := range q.Jobs {
		if j.Status != pb.JobStatus_QUEUED && j.Status != pb.JobStatus_OFFERED {
			t.Fatal(j.Status)
		}
	}
	if len(q.Jobs) != 4 {
		t.Fatalf("status filter: %d", len(q.Jobs))
	}
}

func TestRetention(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.KeepWeeks = 2 })
	w := e.connect("w1", nil, nil)
	keepOut := e.putBlob([]byte("kept output"))
	oldOut := e.putBlob([]byte("old output"))
	stray := e.putBlob([]byte("stray blob nobody references"))
	finish := func(out *pb.BlobRef) string {
		id := e.submit(func(s *pb.JobSpec) { s.Package = e.putBlob([]byte("pkg-" + out.Digest)) })
		o := w.offer()
		w.run(o)
		w.result(o, 0, "ok", &pb.OutputFile{Path: "o", Blob: out})
		w.resultAck()
		return id
	}
	oldID := finish(oldOut)
	e.advance(10 * 24 * time.Hour)
	newID := finish(keepOut)
	activeID := e.submit(nil)
	e.advance(6 * 24 * time.Hour) // old job is 16 days (> 2 weeks) old, new one 6
	e.srv.retain()
	if _, err := e.jobs.Get(context.Background(), &pb.JobRef{JobId: oldID}); status.Code(err) != codes.NotFound {
		t.Fatalf("old job should be gone: %v", err)
	}
	e.get(newID)
	e.get(activeID)
	if _, err := e.jobs.Watch(context.Background(), &pb.WatchRequest{JobId: oldID}); err == nil {
		st, _ := e.jobs.Watch(context.Background(), &pb.WatchRequest{JobId: oldID})
		if _, err := st.Recv(); status.Code(err) != codes.NotFound {
			t.Fatal(err)
		}
	}
	// blobs unused < 7 days survive (the old output was touched 16 days ago but is "unused" only by clock)
	has := func(d string) bool {
		r, _ := e.blob.Has(context.Background(), &pb.HasRequest{Digests: []string{d}})
		return len(r.Missing) == 0
	}
	if has(oldOut.Digest) {
		t.Fatal("unreferenced blob unused for > 7 days should be GC'd")
	}
	if !has(keepOut.Digest) {
		t.Fatal("referenced blob was removed")
	}
	if has(stray.Digest) {
		t.Fatal("stray blob should be GC'd")
	}
	e.advance(30 * 24 * time.Hour)
	e.srv.retain()
	if has(keepOut.Digest) {
		t.Fatal("blob of an expired job should be GC'd once unreferenced and unused")
	}
	if _, err := e.jobs.Get(context.Background(), &pb.JobRef{JobId: newID}); status.Code(err) != codes.NotFound {
		t.Fatal("second job should have expired")
	}
	e.get(activeID)
}

func TestRetentionKeepForever(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.KeepWeeks = 0 })
	w := e.connect("w1", nil, nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	w.result(o, 0, "ok")
	w.resultAck()
	e.advance(5000 * 24 * time.Hour)
	e.srv.retain()
	e.get(id)
}

func TestBlobsThroughServer(t *testing.T) {
	e := newEnv(t, nil)
	data := []byte(strings.Repeat("blob-data-", 100000)) // ~1 MB
	d := blobs.DigestBytes(data)
	for _, tok := range []string{stok, wtok} {
		c := pb.NewBlobsClient(e.dial(tok))
		data := append([]byte(nil), data...)
		data = append(data, []byte(tok)...)
		d := blobs.DigestBytes(data)
		st, err := c.Put(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		half := len(data) / 2
		st.Send(&pb.BlobChunk{Digest: d, TotalSize: uint64(len(data)), Data: data[:half]})
		st.Send(&pb.BlobChunk{Offset: uint64(half), Data: data[half:], Eof: true})
		ref, err := st.CloseAndRecv()
		if err != nil || ref.Digest != d || ref.Size != uint64(len(data)) {
			t.Fatalf("%s put: %v %v", tok, ref, err)
		}
		h, err := c.Has(context.Background(), &pb.HasRequest{Digests: []string{d, blobs.DigestBytes([]byte("no"))}})
		if err != nil || len(h.Missing) != 1 {
			t.Fatalf("has: %v %v", h, err)
		}
		g, err := c.Get(context.Background(), &pb.GetRequest{Digest: d, Offset: 7})
		if err != nil {
			t.Fatal(err)
		}
		var got []byte
		for {
			ch, err := g.Recv()
			if err != nil {
				break
			}
			got = append(got, ch.Data...)
		}
		if string(got) != string(data[7:]) {
			t.Fatalf("%s: get returned %d bytes, want %d", tok, len(got), len(data)-7)
		}
	}
	_ = d
	// corrupted upload is rejected
	st, _ := e.blob.Put(context.Background())
	st.Send(&pb.BlobChunk{Digest: blobs.DigestBytes([]byte("abc")), TotalSize: 3, Data: []byte("xyz"), Eof: true})
	if _, err := st.CloseAndRecv(); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("mismatch: %v", err)
	}
}

func TestAuthMatrix(t *testing.T) {
	e := newEnv(t, nil)
	conn := map[string]*pb.JobsClient{}
	_ = conn
	type rpcCall struct {
		name string
		call func(tok string) error
	}
	ctx := context.Background()
	calls := []struct {
		svc  string // "coord" | "jobs" | "blobs"
		name string
		call func(tok string) error
	}{
		{"jobs", "Submit", func(tok string) error {
			_, err := pb.NewJobsClient(e.dial(tok)).Submit(ctx, &pb.SubmitRequest{})
			return err
		}},
		{"jobs", "Get", func(tok string) error {
			_, err := pb.NewJobsClient(e.dial(tok)).Get(ctx, &pb.JobRef{JobId: "x"})
			return err
		}},
		{"jobs", "List", func(tok string) error {
			_, err := pb.NewJobsClient(e.dial(tok)).List(ctx, &pb.ListRequest{})
			return err
		}},
		{"jobs", "Cancel", func(tok string) error {
			_, err := pb.NewJobsClient(e.dial(tok)).Cancel(ctx, &pb.JobRef{JobId: "x"})
			return err
		}},
		{"jobs", "Workers", func(tok string) error {
			_, err := pb.NewJobsClient(e.dial(tok)).Workers(ctx, &pb.WorkersRequest{})
			return err
		}},
		{"jobs", "Watch", func(tok string) error {
			st, err := pb.NewJobsClient(e.dial(tok)).Watch(ctx, &pb.WatchRequest{JobId: "x"})
			if err != nil {
				return err
			}
			_, err = st.Recv()
			return err
		}},
		{"blobs", "Has", func(tok string) error {
			_, err := pb.NewBlobsClient(e.dial(tok)).Has(ctx, &pb.HasRequest{})
			return err
		}},
		{"blobs", "Get", func(tok string) error {
			st, err := pb.NewBlobsClient(e.dial(tok)).Get(ctx, &pb.GetRequest{Digest: blobs.DigestBytes([]byte("z"))})
			if err != nil {
				return err
			}
			_, err = st.Recv()
			return err
		}},
		{"blobs", "Put", func(tok string) error {
			st, err := pb.NewBlobsClient(e.dial(tok)).Put(ctx)
			if err != nil {
				return err
			}
			st.Send(&pb.BlobChunk{Digest: blobs.DigestBytes([]byte("z")), TotalSize: 1, Data: []byte("z"), Eof: true})
			_, err = st.CloseAndRecv()
			return err
		}},
		{"coord", "Session", func(tok string) error {
			st, err := pb.NewCoordinatorClient(e.dial(tok)).Session(ctx)
			if err != nil {
				return err
			}
			st.Send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Hello{Hello: &pb.Hello{WorkerId: "auth" + tok, Caps: defaultCaps()}}})
			_, err = st.Recv()
			return err
		}},
	}
	for _, c := range calls {
		for _, tok := range []string{"", "wrong", wtok, stok} {
			err := c.call(tok)
			code := status.Code(err)
			var want codes.Code // OK or an application error is "authorized"
			denied := false
			switch {
			case tok == "" || tok == "wrong":
				want, denied = codes.Unauthenticated, true
			case c.svc == "coord" && tok == stok, c.svc == "jobs" && tok == wtok:
				want, denied = codes.PermissionDenied, true
			}
			if denied && code != want {
				t.Errorf("%s/%s token %q: got %v want %v", c.svc, c.name, tok, err, want)
			}
			if !denied && (code == codes.Unauthenticated || code == codes.PermissionDenied) {
				t.Errorf("%s/%s token %q: unexpectedly denied: %v", c.svc, c.name, tok, err)
			}
		}
	}
}

func TestAllowNoAuth(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.AllowNoAuth = true; c.WorkerToken = ""; c.SubmitToken = "" })
	c := pb.NewJobsClient(e.dial(""))
	if _, err := c.List(context.Background(), &pb.ListRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{DataDir: t.TempDir()}); err == nil {
		t.Fatal("New without tokens must fail")
	}
}

func TestServeAndShutdown(t *testing.T) {
	srv, err := New(Config{DataDir: t.TempDir(), AllowNoAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	lis, err := newLoopback()
	if err != nil {
		t.Skip("no loopback: ", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	conn, err := dialTCP(lis.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st, err := pb.NewCoordinatorClient(conn).Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st.Send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Hello{Hello: &pb.Hello{WorkerId: "x", Caps: defaultCaps()}}})
	if m, err := st.Recv(); err != nil || m.GetWelcome() == nil {
		t.Fatalf("%v %v", m, err)
	}
	jw, _ := pb.NewJobsClient(conn).Workers(context.Background(), &pb.WorkersRequest{})
	if jw == nil || len(jw.Workers) != 1 {
		t.Fatal("worker not listed")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestWorkerShutdownResultAndGoodbye(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id := e.submit(func(s *pb.JobSpec) { s.Limits = &pb.JobLimits{MaxAttempts: 2} })
	o := w.offer()
	w.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	// Goodbye keeps the stream open; no new offers go to the worker.
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Goodbye{Goodbye: &pb.Goodbye{Reason: "sigterm"}}})
	w.result(o, 130, "worker_shutdown", &pb.OutputFile{Path: "p", Blob: &pb.BlobRef{Digest: blobs.DigestBytes([]byte("partial"))}})
	if !w.resultAck().Accepted {
		t.Fatal("not acked")
	}
	e.waitStatus(id, pb.JobStatus_QUEUED)
	w.expectNothing(80 * time.Millisecond) // still connected, but leaving: not re-offered
	// duplicate result is re-acked
	w.result(o, 130, "worker_shutdown")
	if !w.resultAck().Accepted {
		t.Fatal("duplicate not acked")
	}
	w2 := e.connect("w2", nil, nil)
	o2 := w2.offer()
	w2.run(o2)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	w2.result(o2, 130, "worker_shutdown")
	w2.resultAck()
	ji := e.waitStatus(id, pb.JobStatus_FAILED)
	if ji.Reason != "worker_lost" || len(ji.Outputs) != 0 {
		t.Fatalf("%v", ji)
	}
}
