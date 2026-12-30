package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
)

// startWorker runs an extra in-process worker (fake GPU) against env's server. stop() shuts it down
// gracefully, which the server treats as a lost attempt (worker_shutdown).
func (e *e2eEnv) startWorker(t *testing.T, name string) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cfg := client.Config{
		ServerAddr: e.addr, Token: e2eWorkerToken, Insecure: true, Name: name, WorkDir: filepath.Join(e.dir, "worker-"+name),
		MaxJobs: 1, Version: "e2e", ShutdownGrace: 20 * time.Second,
		NewDevice: func() (gpu.Device, error) { return gpu.NewFake(), nil },
	}
	go func() { defer close(done); client.Run(ctx, cfg) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		ws, err := e.client(t).Workers(context.Background())
		if err == nil {
			for _, w := range ws {
				if w.Name == name && w.Connected {
					var once sync.Once
					stopFn := func() { once.Do(func() { cancel(); <-done }) }
					t.Cleanup(stopFn)
					return stopFn
				}
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("worker %s never registered", name)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// submitJob submits through the CLI (no --wait) and returns the job id.
func (e *e2eEnv) submitJob(t *testing.T, tar string, flags []string, guestArgs ...string) string {
	t.Helper()
	args := append(append([]string{tar}, flags...), "--")
	args = append(args, guestArgs...)
	code, so, se := e.cli(t, "submit", args...)
	if code != 0 {
		t.Fatalf("submit: %d\n%s\n%s", code, so, se)
	}
	return strings.TrimSpace(so)
}

// stepWatcher follows a job's events and keeps the highest "step N" line the guest printed.
type stepWatcher struct {
	step    atomic.Int64
	resumed atomic.Int64 // step a "resumed from checkpoint" line announced, -1 if none
	mu      sync.Mutex
	evTypes map[string]int
	lines   []string
	seqs    []int64 // seq of every checkpoint_committed server event
}

func (e *e2eEnv) watchSteps(t *testing.T, id string) *stepWatcher {
	t.Helper()
	w := &stepWatcher{evTypes: map[string]int{}}
	w.resumed.Store(-1)
	cl := e.client(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go cl.Watch(ctx, id, 0, true, func(ev *pb.JobEvent) error {
		var m map[string]any
		if json.Unmarshal(ev.Json, &m) != nil {
			return nil
		}
		typ, _ := m["type"].(string)
		w.mu.Lock()
		w.evTypes[typ]++
		if typ == "checkpoint_committed" {
			if sq, ok := m["seq"].(float64); ok {
				w.seqs = append(w.seqs, int64(sq))
			}
		}
		w.mu.Unlock()
		if typ == "guest_output" {
			line, _ := m["line"].(string)
			w.mu.Lock()
			w.lines = append(w.lines, line)
			w.mu.Unlock()
			if rest, ok := strings.CutPrefix(line, "step "); ok {
				if n, err := strconv.ParseInt(rest, 10, 64); err == nil {
					w.step.Store(n)
				}
			}
			if strings.HasPrefix(line, "resumed from checkpoint") {
				f := strings.Fields(line)
				if n, err := strconv.ParseInt(f[len(f)-1], 10, 64); err == nil {
					w.resumed.Store(n)
				}
			}
		}
		return nil
	})
	return w
}

func (w *stepWatcher) count(typ string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.evTypes[typ]
}

func waitUntil(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (e *e2eEnv) status(t *testing.T, id string) pb.JobStatus {
	t.Helper()
	info, err := e.client(t).Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return info.Status
}

func (e *e2eEnv) waitStatus(t *testing.T, id string, want pb.JobStatus, d time.Duration) {
	t.Helper()
	waitUntil(t, d, "job "+id+" to be "+want.String(), func() bool { return e.status(t, id) == want })
}

// digestOf downloads a finished job's outputs and returns digest.txt.
func (e *e2eEnv) digestOf(t *testing.T, id string) string {
	t.Helper()
	dir := t.TempDir()
	if code, so, se := e.cli(t, "jobs", "fetch", id, "--out", dir); code != 0 {
		t.Fatalf("fetch %s: %d %s %s", id, code, so, se)
	}
	b, err := os.ReadFile(filepath.Join(dir, "digest.txt"))
	if err != nil {
		t.Fatalf("job %s has no digest.txt: %v", id, err)
	}
	return strings.TrimSpace(string(b))
}

// baseline runs ckptdemo uninterrupted on the env's worker and returns its digest.
func (e *e2eEnv) baseline(t *testing.T, tar string, steps int) string {
	t.Helper()
	id := e.submitJob(t, tar, nil, "-steps", strconv.Itoa(steps), "-every", "0", "-n", "1024")
	e.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 60*time.Second)
	return e.digestOf(t, id)
}

// (a) pause mid-run: no progress while paused, resume continues, the result is unaffected.
func TestE2EPauseResume(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, true)
	want := env.baseline(t, tar, 120)

	id := env.submitJob(t, tar, nil, "-steps", "120", "-every", "0", "-n", "1024", "-delay", "40ms")
	w := env.watchSteps(t, id)
	waitUntil(t, 30*time.Second, "progress", func() bool { return w.step.Load() >= 10 })

	code, so, se := env.cli(t, "jobs", "pause", id)
	if code != 0 || !strings.Contains(so, "PAUS") {
		t.Fatalf("pause: %d %s %s", code, so, se)
	}
	env.waitStatus(t, id, pb.JobStatus_PAUSED, 20*time.Second)
	time.Sleep(400 * time.Millisecond) // let in-flight output events arrive
	s1 := w.step.Load()
	time.Sleep(1200 * time.Millisecond)
	if s2 := w.step.Load(); s2 != s1 {
		t.Fatalf("the guest made progress while PAUSED: step %d -> %d", s1, s2)
	}
	if code, so, _ = env.cli(t, "jobs", "list"); code != 0 || !strings.Contains(so, "PAUSED") {
		t.Errorf("jobs list should show PAUSED:\n%s", so)
	}
	if code, so, _ = env.cli(t, "jobs", "get", id); code != 0 || !strings.Contains(so, "PAUSED") {
		t.Errorf("jobs get should show PAUSED:\n%s", so)
	}
	if code, so, _ = env.cli(t, "workers"); code != 0 || !strings.Contains(so, "1 (1 paused)") {
		t.Errorf("workers should show the paused job:\n%s", so)
	}

	if code, so, se = env.cli(t, "jobs", "resume", id); code != 0 {
		t.Fatalf("resume: %d %s %s", code, so, se)
	}
	waitUntil(t, 20*time.Second, "progress after resume", func() bool { return w.step.Load() > s1+5 })
	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 60*time.Second)
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("pausing changed the result: %s vs %s", got, want)
	}
	for _, typ := range []string{"pause_requested", "paused", "resumed"} {
		waitUntil(t, 10*time.Second, typ+" event", func() bool { return w.count(typ) == 1 })
	}
}

// (b) an explicit checkpoint request is committed, uploaded and listed; --checkpoint-every makes them automatic.
func TestE2ECheckpointRequestAndPeriodic(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, true)

	id := env.submitJob(t, tar, nil, "-steps", "400", "-every", "0", "-n", "1024", "-delay", "25ms")
	w := env.watchSteps(t, id)
	waitUntil(t, 30*time.Second, "progress", func() bool { return w.step.Load() >= 10 })
	code, so, se := env.cli(t, "jobs", "checkpoint", id, "--wait", "30s")
	if code != 0 || !strings.Contains(so, "checkpoint 1 committed") {
		t.Fatalf("checkpoint: %d\n%s\n%s", code, so, se)
	}
	code, so, _ = env.cli(t, "jobs", "checkpoints", id)
	if code != 0 || !strings.Contains(so, "SEQ") || !strings.Contains(so, "ck1-") {
		t.Fatalf("checkpoints:\n%s", so)
	}
	var list struct {
		Checkpoints []struct {
			Seq, Step, TotalSize string
			Files                []struct{ Path string }
			Meta                 string
		}
	}
	code, so, _ = env.cli(t, "jobs", "checkpoints", id, "--json")
	if code != 0 || json.Unmarshal([]byte(so), &list) != nil || len(list.Checkpoints) != 1 || len(list.Checkpoints[0].Files) != 2 {
		t.Fatalf("checkpoints --json: %d\n%s", code, so)
	}
	if st, _ := strconv.Atoi(list.Checkpoints[0].Step); st < 10 {
		t.Errorf("checkpoint step %q", list.Checkpoints[0].Step)
	}
	if code, so, _ = env.cli(t, "jobs", "list"); !strings.Contains(so, "#1 step") {
		t.Errorf("jobs list shows no checkpoint column:\n%s", so)
	}
	if code, so, _ = env.cli(t, "jobs", "get", id); !strings.Contains(so, "checkpoints:") {
		t.Errorf("jobs get shows no checkpoints:\n%s", so)
	}
	waitUntil(t, 10*time.Second, "checkpoint_committed event", func() bool { return w.count("checkpoint_committed") == 1 && w.count("checkpoint_commit") >= 1 })
	env.cli(t, "jobs", "cancel", id)
	env.waitStatus(t, id, pb.JobStatus_CANCELED, 30*time.Second)

	// automatic: one every second, honored at the guest's next safe point
	id2 := env.submitJob(t, tar, []string{"--checkpoint-every", "1s"}, "-steps", "400", "-every", "0", "-n", "1024", "-delay", "25ms")
	waitUntil(t, 40*time.Second, "automatic checkpoints", func() bool {
		cks, err := env.client(t).Checkpoints(context.Background(), id2)
		return err == nil && len(cks) >= 2
	})
	cks, _ := env.client(t).Checkpoints(context.Background(), id2)
	if cks[len(cks)-1].Seq <= cks[0].Seq {
		t.Errorf("seqs %d..%d", cks[0].Seq, cks[len(cks)-1].Seq)
	}
	env.cli(t, "jobs", "cancel", id2)
	env.waitStatus(t, id2, pb.JobStatus_CANCELED, 30*time.Second)

	// --checkpoint-every needs a package that supports it
	plain := guestPackage(t)
	if code, _, se := env.cli(t, "submit", plain, "--checkpoint-every", "1m"); code == 0 || !strings.Contains(se, "checkpoint support") {
		t.Errorf("--checkpoint-every on a plain package: %d %q", code, se)
	}
}

// (c) the worker goes away mid-run; a second worker takes the next attempt, resumes from the
// checkpoint and the final output is bit-identical to an uninterrupted run.
func TestE2EWorkerLostResumesFromCheckpoint(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, true) // w-e2e
	want := env.baseline(t, tar, 200)

	stop1 := env.startWorker(t, "w1")
	// pin the interesting run to w1 so the other worker does not take it
	id := env.submitJob(t, tar, []string{"--worker", "w1"}, "-steps", "200", "-every", "20", "-n", "1024", "-delay", "30ms")
	w := env.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "two checkpoints", func() bool {
		cks, err := env.client(t).Checkpoints(context.Background(), id)
		return err == nil && len(cks) == 2
	})
	cks, _ := env.client(t).Checkpoints(context.Background(), id)
	lastSeq := cks[len(cks)-1].Seq
	stop1() // the worker goes away: its attempt is lost

	// The job is requeued, still pinned to w1; a worker named w1 comes back with a new process (new work dir).
	waitUntil(t, 30*time.Second, "requeue", func() bool { return env.status(t, id) == pb.JobStatus_QUEUED })
	env.startWorkerAs(t, "w1", "second")
	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)

	info, err := env.client(t).Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if info.Attempts < 2 {
		t.Errorf("attempts %d", info.Attempts)
	}
	if got := w.resumed.Load(); got <= 0 {
		t.Fatalf("the second attempt did not resume from a checkpoint (resumed step %d)\n%v", got, w.lines)
	}
	if got := w.resumed.Load(); got < int64(cks[len(cks)-1].Step) {
		t.Errorf("resumed from step %d, older than the latest checkpoint (step %d)", got, cks[len(cks)-1].Step)
	}
	waitUntil(t, 10*time.Second, "resume_from event", func() bool { return w.count("resume_from") == 1 })
	// The sequence continues across attempts (the committer starts after the resumed checkpoint's seq).
	waitUntil(t, 10*time.Second, "a checkpoint of the second attempt", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.seqs) > 0 && w.seqs[len(w.seqs)-1] > int64(lastSeq)
	})
	// Success drops the job's checkpoints: nothing can resume from them any more.
	waitUntil(t, 10*time.Second, "checkpoints dropped after success", func() bool {
		c, _ := env.client(t).Checkpoints(context.Background(), id)
		return len(c) == 0
	})
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("resumed run is not bit-identical to the uninterrupted one:\n got %s\nwant %s", got, want)
	}
}

// startWorkerAs starts a worker that reuses the identity (name) of an earlier one but runs from a different work dir.
func (e *e2eEnv) startWorkerAs(t *testing.T, name, dirSuffix string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cfg := client.Config{
		ServerAddr: e.addr, Token: e2eWorkerToken, Insecure: true, Name: name, WorkDir: filepath.Join(e.dir, "worker-"+name+"-"+dirSuffix),
		MaxJobs: 1, Version: "e2e", ShutdownGrace: 20 * time.Second,
		NewDevice: func() (gpu.Device, error) { return gpu.NewFake(), nil },
	}
	go func() { defer close(done); client.Run(ctx, cfg) }()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

// (d) a guest without checkpoint support can still be paused, but a checkpoint request is a clear error.
func TestE2EUnsupportedGuestPausesButCannotCheckpoint(t *testing.T) {
	tar := guestPackage(t) // testguest: heartbeats, no checkpoint capability
	env := startE2E(t, true)
	id := env.submitJob(t, tar, nil, "sleep")
	env.waitStatus(t, id, pb.JobStatus_RUNNING, 30*time.Second)

	code, so, se := env.cli(t, "jobs", "checkpoint", id)
	if code == 0 || !strings.Contains(se, "checkpoint support") || !strings.Contains(se, "can still be paused") {
		t.Fatalf("checkpoint on an unsupported guest: %d\n%s\n%s", code, so, se)
	}
	if code, so, se = env.cli(t, "jobs", "pause", id); code != 0 {
		t.Fatalf("pause: %d %s %s", code, so, se)
	}
	env.waitStatus(t, id, pb.JobStatus_PAUSED, 20*time.Second)
	if code, so, se = env.cli(t, "jobs", "resume", id); code != 0 {
		t.Fatalf("resume: %d %s %s", code, so, se)
	}
	env.waitStatus(t, id, pb.JobStatus_RUNNING, 20*time.Second)
	if code, _, _ := env.cli(t, "jobs", "checkpoints", id); code != 0 {
		t.Errorf("listing checkpoints of an unsupported job should work (empty)")
	}
	env.cli(t, "jobs", "cancel", id)
	env.waitStatus(t, id, pb.JobStatus_CANCELED, 30*time.Second)
}
