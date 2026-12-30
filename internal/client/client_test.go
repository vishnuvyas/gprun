package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/events"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
)

func TestHelloWorkerIDAndStatus(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	f.statusInterval = 1
	w := startWorker(t, f, func(c *Config) {
		c.Labels = map[string]string{"zone": "a"}
		c.MaxJobs = 3
	})
	ss := f.waitSession(t)
	h := ss.hello
	if h.WorkerId == "" || h.Name != "w1" || h.Caps == nil {
		t.Fatalf("hello: %+v", h)
	}
	if h.Caps.Gpu == nil || h.Caps.MaxConcurrentJobs != 3 || h.Caps.Labels["zone"] != "a" || h.Caps.Version != "dev" {
		t.Errorf("caps: %+v", h.Caps)
	}
	if len(h.Running) != 0 || len(h.UnackedResults) != 0 {
		t.Errorf("fresh worker has running/unacked: %+v", h)
	}
	idPath := filepath.Join(w.dir, "worker-id")
	st, err := os.Stat(idPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("worker-id file: %v %v", st, err)
	}
	for _, d := range []string{"blobs", "jobs", "logs", "spool"} {
		if _, err := os.Stat(filepath.Join(w.dir, d)); err != nil {
			t.Errorf("work dir lacks %s: %v", d, err)
		}
	}
	// Status cadence: one right away, then every status_interval_s.
	start := time.Now()
	statuses := func() int {
		return len(ss.filter(func(m *pb.WorkerMessage) bool { return m.GetStatus() != nil }))
	}
	eventually(t, 10*time.Second, "3 status messages", func() bool { return statuses() >= 3 })
	if took := time.Since(start); took < 1500*time.Millisecond {
		t.Errorf("3 statuses within %v: interval not respected", took)
	}
	st0 := ss.filter(func(m *pb.WorkerMessage) bool { return m.GetStatus() != nil })[0].GetStatus()
	if st0.Available == nil || st0.RunningJobs != 0 {
		t.Errorf("status: %+v", st0)
	}
	// Token reached the server.
	f.mu.Lock()
	auths := append([]string(nil), f.auths...)
	f.mu.Unlock()
	if len(auths) == 0 || auths[0] != "Bearer tok" {
		t.Errorf("auth metadata: %v", auths)
	}

	// Shutdown: Goodbye, device closed, Run returns nil.
	if err := w.stop(); err != nil {
		t.Fatal(err)
	}
	ss.wait(t, "goodbye", func(m *pb.WorkerMessage) bool { return m.GetGoodbye() != nil })
	if !w.fake.Closed() {
		t.Error("GPU device not closed on exit")
	}

	// A restart on the same work dir keeps the id.
	w2 := startWorker(t, f, func(c *Config) { c.WorkDir = w.dir })
	ss2 := f.waitSession(t)
	if ss2.hello.WorkerId != h.WorkerId {
		t.Errorf("worker id changed: %q -> %q", h.WorkerId, ss2.hello.WorkerId)
	}
	_ = w2
}

func TestHappyPath(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	spec := f.spec(t, []string{"basic"}, map[string]string{"x": "hello input\n"}, func(s *pb.JobSpec) {
		s.Limits = &pb.JobLimits{TimeoutSeconds: 120, HeartbeatTimeoutSeconds: 30}
		s.Requirements = &pb.Requirements{Gpu: true}
	})
	ss.offer("job1", 1, spec)
	if a := ss.waitAck(t, "job1"); !a.Accepted || a.Attempt != 1 {
		t.Fatalf("ack: %+v", a)
	}
	res := ss.waitResult(t, "job1")
	if res.ExitCode != 0 || res.Reason != "ok" || res.OutputsPartial || res.Error != "" || res.Attempt != 1 {
		t.Fatalf("result: %+v", res)
	}
	if res.ElapsedMs == 0 {
		t.Error("elapsed_ms not set")
	}
	outs := outputsByPath(res)
	if len(outs) != 3 || outs["y"] == "" || outs["sub/z"] == "" || outs["spec.json"] == "" {
		t.Fatalf("outputs: %v", outs)
	}
	if got := readServerBlob(t, f, outs["y"]); got != "HELLO INPUT\n" {
		t.Errorf("y = %q", got)
	}
	if got := readServerBlob(t, f, outs["sub/z"]); got != "zzz" {
		t.Errorf("sub/z = %q", got)
	}
	var doc struct {
		JobID   string            `json:"job_id"`
		Attempt int               `json:"attempt"`
		Args    []string          `json:"args"`
		Params  map[string]string `json:"params"`
		Inputs  []string          `json:"inputs"`
		Limits  struct {
			Timeout   int `json:"timeout_seconds"`
			Heartbeat int `json:"heartbeat_timeout_seconds"`
		} `json:"limits"`
	}
	if err := json.Unmarshal([]byte(readServerBlob(t, f, outs["spec.json"])), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.JobID != "job1" || doc.Attempt != 1 || doc.Params["k"] != "v" || len(doc.Inputs) != 1 || doc.Inputs[0] != "x" ||
		doc.Limits.Timeout != 120 || doc.Limits.Heartbeat != 30 || len(doc.Args) == 0 {
		t.Errorf("/job/spec.json: %+v", doc)
	}

	// Phases in order.
	var phases []pb.JobPhase
	for _, m := range ss.filter(func(m *pb.WorkerMessage) bool { return m.GetJobState() != nil }) {
		phases = append(phases, m.GetJobState().Phase)
	}
	want := []pb.JobPhase{pb.JobPhase_PHASE_STAGING, pb.JobPhase_PHASE_RUNNING, pb.JobPhase_PHASE_UPLOADING}
	if len(phases) != 3 || phases[0] != want[0] || phases[1] != want[1] || phases[2] != want[2] {
		t.Errorf("phases: %v", phases)
	}

	// Events: per-attempt gapless-ish increasing seq from 1, lifecycle + guest output, before the result.
	evs, parsed := ss.events("job1")
	if len(evs) < 4 {
		t.Fatalf("only %d events", len(evs))
	}
	var sawStart, sawEnd, sawHello bool
	for i, e := range evs {
		if e.Attempt != 1 || (i > 0 && e.Seq <= evs[i-1].Seq) || strings.HasSuffix(string(e.Json), "\n") {
			t.Errorf("bad event envelope %d: %+v", i, e)
		}
		switch parsed[i]["type"] {
		case "run_start":
			sawStart = true
		case "run_end":
			sawEnd = parsed[i]["reason"] == "ok"
		case "guest_output":
			if strings.Contains(string(e.Json), "guest says hello, x = hello input") {
				sawHello = true
			}
		}
	}
	if evs[0].Seq != 1 || !sawStart || !sawEnd || !sawHello {
		t.Errorf("events: first seq %d start=%v end=%v hello=%v", evs[0].Seq, sawStart, sawEnd, sawHello)
	}
	all := ss.snapshot()
	lastEvent, resultAt := -1, -1
	for i, m := range all {
		if m.GetEvent() != nil {
			lastEvent = i
		}
		if m.GetResult() != nil {
			resultAt = i
		}
	}
	if lastEvent > resultAt {
		t.Errorf("events arrived after the result: %s", fmtMsgs(all))
	}

	// Acked: spool and job dir are cleaned.
	eventually(t, 10*time.Second, "spool cleanup", func() bool {
		return len(dirEntries(filepath.Join(w.dir, "spool"))) == 0 && len(dirEntries(filepath.Join(w.dir, "jobs"))) == 0
	})
	// The run log exists locally.
	files, _ := events.List(filepath.Join(w.dir, "logs"))
	if len(files) != 1 || !strings.Contains(files[0].Path, "job1-1") {
		t.Errorf("run logs: %+v", files)
	}
}

func TestRejects(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) {
		c.NewDevice = func() (gpu.Device, error) { return nil, errors.New("no adapter") } // -> CPU-only
		c.Labels = map[string]string{"zone": "a"}
	})
	ss := f.waitSession(t)
	if ss.hello.Caps.Gpu != nil {
		t.Errorf("CPU-only worker announced a GPU: %+v", ss.hello.Caps.Gpu)
	}
	good := func() *pb.JobSpec { return f.spec(t, []string{"exit", "0"}, nil, nil) }
	cases := []struct {
		name string
		id   string
		att  uint32
		mut  func(*pb.JobSpec)
		want string
	}{
		{"needs gpu", "r1", 1, func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Gpu: true} }, "GPU"},
		{"dotdot input", "r2", 1, func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "../evil", Blob: s.Package}}
		}, "input path"},
		{"absolute input", "r3", 1, func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "/etc/passwd", Blob: s.Package}}
		}, "input path"},
		{"nul input", "r4", 1, func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "a\x00b", Blob: s.Package}}
		}, "input path"},
		{"bad digest", "r5", 1, func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "a", Blob: &pb.BlobRef{Digest: "sha256:zz"}}}
		}, "digest"},
		{"bad package digest", "r6", 1, func(s *pb.JobSpec) { s.Package = &pb.BlobRef{Digest: "nope"} }, "package"},
		{"no package", "r7", 1, func(s *pb.JobSpec) { s.Package = nil }, "package"},
		{"duplicate inputs", "r8", 1, func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "a", Blob: s.Package}, {Path: "a", Blob: s.Package}}
		}, "duplicate"},
		{"file and dir", "r9", 1, func(s *pb.JobSpec) {
			s.Inputs = []*pb.InputFile{{Path: "a", Blob: s.Package}, {Path: "a/b", Blob: s.Package}}
		}, "both a file and a directory"},
		{"label", "r10", 1, func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Labels: map[string]string{"zone": "b"}} }, "label"},
		{"pinned elsewhere", "r11", 1, func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Worker: "other"} }, "pinned"},
		{"bad job id", "../x", 1, nil, "job id"},
		{"attempt 0", "r12", 0, nil, "attempt"},
	}
	for _, c := range cases {
		spec := good()
		if c.mut != nil {
			c.mut(spec)
		}
		ss.offer(c.id, c.att, spec)
		a := ss.waitAck(t, c.id)
		if a.Accepted || !strings.Contains(a.Reason, c.want) {
			t.Errorf("%s: ack %+v, want rejection containing %q", c.name, a, c.want)
		}
	}
	// A nil spec.
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{JobId: "r13", Attempt: 1}}})
	if a := ss.waitAck(t, "r13"); a.Accepted {
		t.Errorf("nil spec accepted: %+v", a)
	}
	// ... and the worker still works afterwards (pinned to it by name).
	spec := good()
	spec.Requirements = &pb.Requirements{Worker: "w1", Labels: map[string]string{"zone": "a"}}
	ss.offer("ok1", 1, spec)
	if a := ss.waitAck(t, "ok1"); !a.Accepted {
		t.Fatalf("valid job rejected: %+v", a)
	}
	// (A job without a GPU slot cannot run a guest that imports the gpu module: it fails with a
	// message that says what to do.)
	if r := ss.waitResult(t, "ok1"); r.Reason != "host_error" || !strings.Contains(r.Error, "GPU slot") {
		t.Errorf("result: %+v", r)
	}
}

func TestNoSlotReject(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("busy", 1, f.spec(t, []string{"sleep", "800"}, nil, nil))
	ss.waitPhase(t, "busy", pb.JobPhase_PHASE_RUNNING)
	ss.offer("second", 1, f.spec(t, []string{"exit", "0"}, nil, nil))
	if a := ss.waitAck(t, "second"); a.Accepted || !strings.Contains(a.Reason, "slot") {
		t.Errorf("second ack: %+v", a)
	}
	// A repeated offer of the running job is idempotent.
	ss.offer("busy", 1, f.spec(t, []string{"sleep", "800"}, nil, nil))
	eventually(t, 5*time.Second, "second ack for busy", func() bool {
		n := 0
		for _, a := range ss.acks() {
			if a.JobId == "busy" && a.Accepted {
				n++
			}
		}
		return n == 2
	})
	if r := ss.waitResult(t, "busy"); r.Reason != "ok" {
		t.Errorf("result: %+v", r)
	}
	if n := f.resultsFor("busy"); n != 1 {
		t.Errorf("busy ran %d times", n)
	}
}

func TestMissingBlobFailsJob(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	spec := f.spec(t, []string{"exit", "0"}, nil, nil)
	spec.Inputs = []*pb.InputFile{{Path: "x", Blob: &pb.BlobRef{Digest: blobs.DigestBytes([]byte("not on the server")), Size: 17}}}
	ss.offer("nob", 1, spec)
	if a := ss.waitAck(t, "nob"); !a.Accepted {
		t.Fatalf("ack: %+v", a)
	}
	res := ss.waitResult(t, "nob")
	if res.Reason != "host_error" || res.ExitCode == 0 || !res.OutputsPartial || res.Error == "" {
		t.Errorf("result: %+v", res)
	}
	// An unusable package is a host_error too.
	spec = f.spec(t, nil, nil, nil)
	d, n, _ := f.store.Put(strings.NewReader("this is not a tar archive"))
	spec.Package = &pb.BlobRef{Digest: d, Size: uint64(n)}
	ss.offer("badpkg", 1, spec)
	res = ss.waitResult(t, "badpkg")
	if res.Reason != "host_error" || !strings.Contains(res.Error, "package") {
		t.Errorf("badpkg result: %+v", res)
	}
}

func TestReasons(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	cases := []struct {
		id    string
		args  []string
		lim   *pb.JobLimits
		want  string
		code  int32
		parts bool
	}{
		{"guestexit", []string{"exit", "3"}, nil, "guest_exit", 3, true},
		{"timeout", []string{"sleep", "30000"}, &pb.JobLimits{TimeoutSeconds: 1}, "timeout", 124, true},
		{"hbtimeout", []string{"silent"}, &pb.JobLimits{HeartbeatTimeoutSeconds: 1}, "heartbeat_timeout", 125, true},
	}
	for _, c := range cases {
		ss.offer(c.id, 1, f.spec(t, c.args, nil, func(s *pb.JobSpec) { s.Limits = c.lim }))
		res := ss.waitResult(t, c.id)
		if res.Reason != c.want || res.ExitCode != c.code || res.OutputsPartial != c.parts || res.Error == "" && c.want != "guest_exit" {
			t.Errorf("%s: %+v", c.id, res)
		}
	}
}

func TestCancelMidRun(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("c1", 1, f.spec(t, []string{"sleep", "60000"}, nil, nil))
	ss.waitPhase(t, "c1", pb.JobPhase_PHASE_RUNNING)
	ss.wait(t, "guest output", func(m *pb.WorkerMessage) bool {
		return m.GetEvent() != nil && strings.Contains(string(m.GetEvent().Json), "sleeping")
	})
	start := time.Now()
	ss.cancelJob("c1", 1)
	res := ss.waitResult(t, "c1")
	if res.Reason != "canceled" || !res.OutputsPartial || res.ExitCode == 0 {
		t.Errorf("result: %+v", res)
	}
	if outputsByPath(res)["partial"] == "" || outputsByPath(res)["done"] != "" {
		t.Errorf("outputs: %+v", res.Outputs)
	}
	if time.Since(start) > 15*time.Second {
		t.Errorf("cancel took %v", time.Since(start))
	}
	// Cancel of an unknown job is ignored.
	ss.cancelJob("ghost", 9)
	ss.offer("after", 1, f.spec(t, []string{"exit", "0"}, nil, nil))
	if r := ss.waitResult(t, "after"); r.Reason != "ok" {
		t.Errorf("after: %+v", r)
	}
}

func TestOutputLimit(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("big", 1, f.spec(t, []string{"bigout", "200000"}, nil, func(s *pb.JobSpec) {
		s.Limits = &pb.JobLimits{MaxOutputBytes: 1000}
	}))
	res := ss.waitResult(t, "big")
	if res.Reason != "output_limit" || !res.OutputsPartial || res.Error == "" || res.ExitCode == 0 {
		t.Errorf("result: %+v", res)
	}
}

func TestSessionDropMidRun(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("d1", 1, f.spec(t, []string{"sleep", "1500"}, nil, nil))
	ss.waitPhase(t, "d1", pb.JobPhase_PHASE_RUNNING)
	ss.kill()

	ss2 := f.waitSession(t)
	if len(ss2.hello.Running) != 1 || ss2.hello.Running[0].JobId != "d1" || ss2.hello.Running[0].Attempt != 1 ||
		ss2.hello.Running[0].Phase != pb.JobPhase_PHASE_RUNNING {
		t.Fatalf("reconnect hello.running: %+v", ss2.hello.Running)
	}
	if ss2.hello.WorkerId != ss.hello.WorkerId {
		t.Error("worker id differs across sessions")
	}
	res := ss2.waitResult(t, "d1")
	if res.Reason != "ok" || outputsByPath(res)["done"] == "" {
		t.Errorf("result: %+v", res)
	}
	// Events keep flowing on the new session (at least the run_end).
	eventually(t, 5*time.Second, "events on session 2", func() bool {
		_, p := ss2.events("d1")
		for _, e := range p {
			if e["type"] == "run_end" {
				return true
			}
		}
		return false
	})
	eventually(t, 10*time.Second, "spool cleanup", func() bool { return len(dirEntries(filepath.Join(w.dir, "spool"))) == 0 })
}

func TestResultResendAfterServerRestart(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	f.noAck = true
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("e1", 1, f.spec(t, []string{"basic"}, map[string]string{"x": "abc"}, nil))
	ss.waitResult(t, "e1")
	if n := len(dirEntries(filepath.Join(w.dir, "spool"))); n != 1 {
		t.Fatalf("spool has %d entries while unacked", n)
	}
	f.mu.Lock()
	f.noAck = false
	f.mu.Unlock()
	f.restart()
	ss2 := f.waitSession(t)
	if len(ss2.hello.UnackedResults) != 1 || ss2.hello.UnackedResults[0] != "e1/1" {
		t.Fatalf("hello.unacked_results: %v", ss2.hello.UnackedResults)
	}
	res := ss2.waitResult(t, "e1")
	if res.Reason != "ok" {
		t.Errorf("resent result: %+v", res)
	}
	eventually(t, 10*time.Second, "spool cleanup", func() bool { return len(dirEntries(filepath.Join(w.dir, "spool"))) == 0 })
}

func TestSpoolSurvivesWorkerRestart(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	f.noAck = true
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("p1", 1, f.spec(t, []string{"basic"}, map[string]string{"x": "persist"}, nil))
	res := ss.waitResult(t, "p1")
	if err := w.stop(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.noAck = false
	f.mu.Unlock()
	startWorker(t, f, func(c *Config) { c.WorkDir = w.dir })
	ss2 := f.waitSession(t)
	if len(ss2.hello.UnackedResults) != 1 || ss2.hello.UnackedResults[0] != "p1/1" {
		t.Fatalf("hello.unacked_results: %v", ss2.hello.UnackedResults)
	}
	res2 := ss2.waitResult(t, "p1")
	if res2.Reason != res.Reason || len(res2.Outputs) != len(res.Outputs) {
		t.Errorf("results differ: %+v vs %+v", res, res2)
	}
	eventually(t, 10*time.Second, "spool cleanup", func() bool { return len(dirEntries(filepath.Join(w.dir, "spool"))) == 0 })
}

func TestResultAckMissingDigests(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	f.missingOnce = true
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("m1", 1, f.spec(t, []string{"basic"}, map[string]string{"x": "again"}, nil))
	eventually(t, 20*time.Second, "result sent twice", func() bool { return f.resultsFor("m1") >= 2 })
	f.mu.Lock()
	last := f.received[len(f.received)-1]
	f.mu.Unlock()
	for p, d := range outputsByPath(last) {
		if !f.store.Has(d) {
			t.Errorf("output %s not re-uploaded", p)
		}
	}
	if len(last.Outputs) != 3 {
		t.Errorf("resent result: %+v", last)
	}
	eventually(t, 10*time.Second, "spool cleanup", func() bool { return len(dirEntries(filepath.Join(w.dir, "spool"))) == 0 })
}

func TestDrain(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("dr1", 1, f.spec(t, []string{"sleep", "700"}, nil, nil))
	ss.waitPhase(t, "dr1", pb.JobPhase_PHASE_RUNNING)
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Drain{Drain: &pb.Drain{Reason: "maintenance"}}})
	// Offers are refused while draining.
	ss.offer("dr2", 1, f.spec(t, []string{"exit", "0"}, nil, nil))
	if a := ss.waitAck(t, "dr2"); a.Accepted || !strings.Contains(a.Reason, "drain") {
		t.Errorf("offer while draining: %+v", a)
	}
	// The running job finishes, then Run returns on its own.
	select {
	case err := <-w.done:
		if err != nil {
			t.Fatal(err)
		}
		w.done <- nil
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after drain")
	}
	if r := ss.waitResult(t, "dr1"); r.Reason != "ok" {
		t.Errorf("dr1: %+v", r)
	}
	ss.wait(t, "goodbye", func(m *pb.WorkerMessage) bool { return m.GetGoodbye() != nil })
}

func TestShutdownCancelsJobs(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("s1", 1, f.spec(t, []string{"sleep", "60000"}, nil, nil))
	ss.waitPhase(t, "s1", pb.JobPhase_PHASE_RUNNING)
	start := time.Now()
	if err := w.stop(); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 20*time.Second {
		t.Errorf("shutdown took %v", time.Since(start))
	}
	ss.wait(t, "goodbye", func(m *pb.WorkerMessage) bool { return m.GetGoodbye() != nil })
	res := ss.waitResult(t, "s1")
	if res.Reason != "worker_shutdown" || !res.OutputsPartial {
		t.Errorf("result: %+v", res)
	}
	if n := len(dirEntries(filepath.Join(w.dir, "spool"))); n != 0 {
		t.Errorf("spool not flushed after ack: %d", n)
	}
}

func TestShutdownFinishJobs(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := startWorker(t, f, func(c *Config) { c.FinishJobs = true })
	ss := f.waitSession(t)
	ss.offer("fj", 1, f.spec(t, []string{"sleep", "1200"}, nil, nil))
	ss.waitPhase(t, "fj", pb.JobPhase_PHASE_RUNNING)
	w.cancel()
	select {
	case <-w.done:
		t.Fatal("Run returned while a job was still running")
	case <-time.After(400 * time.Millisecond):
	}
	if n := f.helloCount(); n != 1 {
		t.Errorf("worker reconnected during shutdown: %d hellos", n)
	}
	res := ss.waitResult(t, "fj")
	if res.Reason != "ok" || outputsByPath(res)["done"] == "" {
		t.Errorf("result: %+v", res)
	}
	select {
	case err := <-w.done:
		if err != nil {
			t.Fatal(err)
		}
		w.done <- nil
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestEventBackpressure(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := startWorker(t, f, func(c *Config) { c.EventQueueSize = 50 })
	ss := f.waitSession(t)
	ss.stall() // the server stops reading the stream
	const lines = 6000
	ss.offer("bp", 1, f.spec(t, []string{"chatty", "6000"}, nil, nil))
	// The job must finish (the local run log records run_end) although nothing is being sent.
	eventually(t, 60*time.Second, "run_end in the local log", func() bool {
		files, _ := events.List(filepath.Join(w.dir, "logs"))
		for _, fl := range files {
			found := false
			events.Read(fl.Path, func(l []byte) bool {
				if strings.Contains(string(l), `"type":"run_end"`) {
					found = true
				}
				return !found
			})
			if found {
				return true
			}
		}
		return false
	})
	ss.unstall()
	res := ss.waitResult(t, "bp")
	if res.Reason != "ok" || res.EventsDropped == 0 {
		t.Fatalf("result: %+v", res)
	}
	evs, parsed := ss.events("bp")
	if len(evs) >= lines {
		t.Errorf("no events were dropped: %d delivered", len(evs))
	}
	// Lifecycle events survive the pressure.
	var haveEnd bool
	for _, p := range parsed {
		if p["type"] == "run_end" {
			haveEnd = true
		}
	}
	if !haveEnd {
		t.Error("run_end was dropped")
	}
	if uint64(len(evs))+res.EventsDropped < lines {
		t.Errorf("accounting: %d delivered + %d dropped < %d lines", len(evs), res.EventsDropped, lines)
	}
}

func TestConcurrency(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.MaxJobs = 2 }) // --max-jobs alias: two cpu slots (and the one gpu slot)
	ss := f.waitSession(t)
	if c := ss.hello.Caps; c.CpuSlots != 2 || len(c.GpuSlots) != 1 {
		t.Fatalf("caps: %+v", c)
	}
	// Both cpu-only jobs run at the same time.
	ss.offer("a", 1, f.slotSpec(t, false, 0, "sleep", "60000"))
	ss.offer("b", 1, f.slotSpec(t, false, 0, "sleep", "60000"))
	ss.waitPhase(t, "a", pb.JobPhase_PHASE_RUNNING)
	ss.waitPhase(t, "b", pb.JobPhase_PHASE_RUNNING)
	if len(ss.filter(func(m *pb.WorkerMessage) bool { return m.GetResult() != nil })) != 0 {
		t.Error("a job finished before both were running")
	}
	ss.offer("c", 1, f.slotSpec(t, false, 0, "exit", "0"))
	if a := ss.waitAck(t, "c"); a.Accepted || !a.SlotsBusy {
		t.Errorf("third job accepted with 2 cpu slots: %+v", a)
	}
	for _, id := range []string{"a", "b"} {
		ss.cancelJob(id, 1)
	}
	for _, id := range []string{"a", "b"} {
		if r := ss.waitResult(t, id); r.Reason != "canceled" {
			t.Errorf("%s: %+v", id, r)
		}
	}
	// the cancelled jobs gave their slots back
	ss.offer("c2", 1, f.slotSpec(t, false, 0, "exit", "0"))
	if a := ss.waitAck(t, "c2"); !a.Accepted {
		t.Errorf("job after the slots were released: %+v", a)
	}
}

func TestMalformedServerMessages(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.send(&pb.ServerMessage{})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{}}})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{JobId: "x", Attempt: 1, Spec: &pb.JobSpec{
		Inputs: []*pb.InputFile{nil, {Path: "a"}},
	}}}})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{}}})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_ResultAck{ResultAck: &pb.ResultAck{JobId: "nobody", Attempt: 3}}})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Ping{Ping: &pb.Ping{}}})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Welcome{}})
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Drain{}}) // drains: still must not crash
	ss.waitAck(t, "x")
	if n := f.helloCount(); n != 1 {
		t.Errorf("worker reconnected after garbage (%d hellos)", n)
	}
}

func TestRejectThenWelcome(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	f.rejectN = 2
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	if n := f.helloCount(); n != 3 {
		t.Errorf("expected 2 rejected hellos before the session, got %d total", n)
	}
	_ = ss
}

func TestCPUOnlyWithNoGPUFlag(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	called := false
	startWorker(t, f, func(c *Config) {
		c.NoGPU = true
		c.NewDevice = func() (gpu.Device, error) { called = true; return gpu.NewFake(), nil }
	})
	ss := f.waitSession(t)
	if called || ss.hello.Caps.Gpu != nil {
		t.Errorf("NoGPU worker created a device (%v) or announced a GPU", called)
	}
	ss.offer("g", 1, f.spec(t, nil, nil, func(s *pb.JobSpec) { s.Requirements = &pb.Requirements{Gpu: true} }))
	if a := ss.waitAck(t, "g"); a.Accepted {
		t.Errorf("gpu job accepted: %+v", a)
	}
}

func TestEventQueue(t *testing.T) {
	t.Parallel()
	q := newEventQueue(3)
	mk := func(typ string) []byte { return []byte(`{"ts":"x","type":"` + typ + `","seq":1}` + "\n") }
	q.push(mk("run_start"))
	q.push(mk("guest_output"))
	q.push(mk("guest_output"))
	q.push(mk("guest_output")) // full: dropped
	if q.droppedCount() != 1 {
		t.Fatalf("dropped %d", q.droppedCount())
	}
	q.push(mk("run_end")) // lifecycle displaces the newest bulk event
	if q.droppedCount() != 2 {
		t.Fatalf("dropped %d", q.droppedCount())
	}
	q.close()
	var types []string
	for {
		ev, ok := q.next(context.Background())
		if !ok {
			break
		}
		types = append(types, eventType(ev.json))
		if strings.HasSuffix(string(ev.json), "\n") {
			t.Error("trailing newline kept")
		}
	}
	if strings.Join(types, ",") != "run_start,guest_output,run_end" {
		t.Errorf("queue content: %v", types)
	}
}
