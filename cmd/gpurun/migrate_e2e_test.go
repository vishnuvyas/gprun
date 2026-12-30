package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
	"gpurun/internal/server"
)

// End-to-end tests of migration (DIST.md section 15): a real server, real workers (fake GPU) and
// the ckptdemo wasm guest, driven through the CLI.

type evRec struct {
	Attempt uint32
	M       map[string]any
}

func (r evRec) typ() string { s, _ := r.M["type"].(string); return s }

// events replays all of a job's persisted events.
func (e *e2eEnv) events(t *testing.T, id string) []evRec {
	t.Helper()
	var out []evRec
	err := e.client(t).Watch(context.Background(), id, 0, false, func(ev *pb.JobEvent) error {
		var m map[string]any
		if json.Unmarshal(ev.Json, &m) == nil {
			out = append(out, evRec{ev.Attempt, m})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func ofType(evs []evRec, typ string) []evRec {
	var out []evRec
	for _, e := range evs {
		if e.typ() == typ {
			out = append(out, e)
		}
	}
	return out
}

// stepOwners maps every "step N" line the guest printed to the attempts that printed it.
func stepOwners(evs []evRec) map[int][]uint32 {
	out := map[int][]uint32{}
	for _, e := range ofType(evs, "guest_output") {
		line, _ := e.M["line"].(string)
		if rest, ok := strings.CutPrefix(line, "step "); ok {
			if n, err := strconv.Atoi(rest); err == nil {
				out[n] = append(out[n], e.Attempt)
			}
		}
	}
	return out
}

// requireEveryStepOnce is the "no double execution, no lost work" check: the guest printed each of
// steps 1..n exactly once across all attempts.
func requireEveryStepOnce(t *testing.T, evs []evRec, n int) {
	t.Helper()
	owners := stepOwners(evs)
	for i := 1; i <= n; i++ {
		if len(owners[i]) != 1 {
			t.Fatalf("step %d was executed %d times (attempts %v); want exactly once", i, len(owners[i]), owners[i])
		}
	}
	if len(owners) != n {
		t.Fatalf("the guest printed %d distinct steps, want %d", len(owners), n)
	}
}

func (e *e2eEnv) info(t *testing.T, id string) *pb.JobInfo {
	t.Helper()
	i, err := e.client(t).Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// startWorkerSlots runs an extra in-process worker with the given CPU slots (fake GPU).
func (e *e2eEnv) startWorkerSlots(t *testing.T, name string, slots int, mod func(*client.Config)) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cfg := client.Config{
		ServerAddr: e.addr, Token: e2eWorkerToken, Insecure: true, Name: name, WorkDir: filepath.Join(e.dir, "worker-"+name),
		CPUSlots: slots, Version: "e2e", ShutdownGrace: 20 * time.Second,
		NewDevice: func() (gpu.Device, error) { return gpu.NewFake(), nil },
	}
	if mod != nil {
		mod(&cfg)
	}
	go func() { defer close(done); client.Run(ctx, cfg) }()
	var once sync.Once
	stopFn := func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stopFn)
	waitUntil(t, 30*time.Second, "worker "+name+" to register", func() bool {
		ws, err := e.client(t).Workers(context.Background())
		if err != nil {
			return false
		}
		for _, w := range ws {
			if w.Name == name && w.Connected {
				return true
			}
		}
		return false
	})
	return stopFn
}

func ckptDemoArgs(steps int, every int, delay string, extra ...string) []string {
	return append([]string{"-steps", strconv.Itoa(steps), "-every", strconv.Itoa(every), "-n", "1024", "-delay", delay}, extra...)
}

// baselineDigest runs ckptdemo uninterrupted (same -steps and -n) and returns its digest.
func (e *e2eEnv) baselineDigest(t *testing.T, tar string, steps int) string {
	t.Helper()
	return e.baseline(t, tar, steps)
}

func attemptNames(info *pb.JobInfo) []string {
	var out []string
	for _, a := range info.GetAttemptHistory() {
		out = append(out, fmt.Sprintf("#%d:%s:%s:from%d", a.Attempt, a.WorkerName, a.EndReason, a.ResumedFromSeq))
	}
	return out
}

// ---------------------------------------------------------------------------------------------

// A running job moves from w1 to w2: the guest resumes at the step it stopped on, the checkpoint
// seq continues, no step runs twice, the retry budget is untouched and the final output is
// bit-identical to an uninterrupted run.
func TestE2EMigrateRunningJobBitIdentical(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, false)
	env.startWorker(t, "w1")
	want := env.baselineDigest(t, tar, 160)

	id := env.submitJob(t, tar, nil, ckptDemoArgs(160, 40, "25ms")...)
	w := env.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "progress", func() bool { return w.step.Load() >= 15 })
	env.startWorker(t, "w2")

	code, so, se := env.cli(t, "jobs", "migrate", id, "--to", "w2")
	if code != 0 {
		t.Fatalf("migrate: %d\n%s\n%s", code, so, se)
	}
	for _, want := range []string{"asked to stop", "STOP_REQUESTED raised", "stopped at checkpoint", "resumed on w2 from checkpoint"} {
		if !strings.Contains(so, want) {
			t.Errorf("migrate output lacks %q:\n%s", want, so)
		}
	}
	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)

	info := env.info(t, id)
	hist := info.GetAttemptHistory()
	if len(hist) != 2 || hist[0].WorkerName != "w1" || hist[1].WorkerName != "w2" || hist[0].EndReason != "migrated" {
		t.Fatalf("attempt history: %v", attemptNames(info))
	}
	if hist[0].ResumedFromSeq != 0 || hist[1].ResumedFromSeq == 0 || hist[1].ResumedFromStep == 0 {
		t.Fatalf("the second attempt must resume from a checkpoint with step > 0: %v", attemptNames(info))
	}
	if info.GetRetriesUsed() != 0 {
		t.Errorf("retries_used = %d: a migration must not consume the retry budget", info.GetRetriesUsed())
	}
	if info.GetMigration() != nil {
		t.Errorf("migration should be cleared once resumed: %v", info.GetMigration())
	}
	evs := env.events(t, id)
	requireEveryStepOnce(t, evs, 160)
	owners := stepOwners(evs)
	if owners[1][0] != hist[0].Attempt || owners[160][0] != hist[1].Attempt {
		t.Errorf("attempt fencing: step 1 by attempt %v, step 160 by attempt %v", owners[1], owners[160])
	}
	// the resumed attempt starts exactly after the step the first one stopped on
	if got := hist[1].ResumedFromStep; len(owners[int(got)]) != 1 || owners[int(got)][0] != hist[0].Attempt || owners[int(got)+1][0] != hist[1].Attempt {
		t.Errorf("resume step %d: owners of it %v and of the next %v", got, owners[int(got)], owners[int(got)+1])
	}
	// seqs continue across the attempts
	var seqs []int
	for _, e := range ofType(evs, "checkpoint_committed") {
		seqs = append(seqs, int(e.M["seq"].(float64)))
	}
	if len(seqs) < 3 || !sort.IntsAreSorted(seqs) || seqs[0] != 1 || seqs[len(seqs)-1] != len(seqs) {
		t.Errorf("checkpoint seqs should run 1..n across the attempts, got %v", seqs)
	}
	for _, typ := range []string{"migrate_requested", "migrate_stopping", "migrate_stopped", "migrated", "resumed_on"} {
		if len(ofType(evs, typ)) != 1 {
			t.Errorf("want one %s event, got %d", typ, len(ofType(evs, typ)))
		}
	}
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("migrated run is not bit-identical to the uninterrupted one:\n got %s\nwant %s", got, want)
	}
	// jobs get shows the migration history
	code, so, _ = env.cli(t, "jobs", "get", id)
	if code != 0 || !strings.Contains(so, "attempt history:") || !strings.Contains(so, "ended: migrated") || !strings.Contains(so, "from checkpoint #") || !strings.Contains(so, "retry budget used 0 of 3") {
		t.Errorf("jobs get:\n%s", so)
	}
}

// A job whose package has no checkpoint support is refused with a clear message; --restart cancels
// the attempt and re-runs it from scratch on the target.
func TestE2EMigrateUnsupportedPackage(t *testing.T) {
	tar := guestPackage(t) // no checkpoint support; "sleep" runs until cancelled
	env := startE2E(t, false)
	env.startWorker(t, "w1")
	id := env.submitJob(t, tar, nil, "sleep")
	env.waitStatus(t, id, pb.JobStatus_RUNNING, 30*time.Second)
	env.startWorker(t, "w2")

	code, _, se := env.cli(t, "jobs", "migrate", id, "--to", "w2")
	if code == 0 || !strings.Contains(se, "cannot be migrated") || !strings.Contains(se, "checkpoint support") || !strings.Contains(se, "--restart") {
		t.Fatalf("migrate of an unsupported job: %d %q", code, se)
	}
	if st := env.status(t, id); st != pb.JobStatus_RUNNING {
		t.Fatalf("status %v after a refused migration", st)
	}
	code, so, se := env.cli(t, "jobs", "migrate", id, "--to", "w2", "--restart")
	if code != 0 || !strings.Contains(so, "restarted from scratch on w2") {
		t.Fatalf("migrate --restart: %d\n%s\n%s", code, so, se)
	}
	info := env.info(t, id)
	if info.GetStatus() != pb.JobStatus_RUNNING || info.GetWorkerName() != "w2" || info.GetRetriesUsed() != 0 || info.GetAttempts() != 2 {
		t.Fatalf("after --restart: status %v worker %s retries %d attempts %d", info.GetStatus(), info.GetWorkerName(), info.GetRetriesUsed(), info.GetAttempts())
	}
	if h := info.GetAttemptHistory(); len(h) != 2 || h[0].EndReason != "migrated" || h[1].ResumedFromSeq != 0 {
		t.Fatalf("history %v", attemptNames(info))
	}
	env.cli(t, "jobs", "cancel", id)
	env.waitStatus(t, id, pb.JobStatus_CANCELED, 30*time.Second)
}

// A guest that never looks at STOP_REQUESTED: the default is to abort and let the job keep running
// on the source; --force kills it after the timeout and resumes from the latest existing checkpoint
// (bit-identical result); with no checkpoint --force aborts unless --restart is also given.
func TestE2EMigrateGuestIgnoresStop(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, false)
	env.startWorker(t, "w1")
	env.startWorker(t, "w2")
	want := env.baselineDigest(t, tar, 200)

	// 1. abort (default); w2 is held busy by a pinned blocker so the job lands on w1
	blocker := env.submitJob(t, guestPackage(t), []string{"--worker", "w2"}, "sleep")
	env.waitStatus(t, blocker, pb.JobStatus_RUNNING, 30*time.Second)
	id := env.submitJob(t, tar, nil, ckptDemoArgs(200, 20, "25ms", "-ignore-stop")...)
	env.waitStatus(t, id, pb.JobStatus_RUNNING, 30*time.Second)
	if env.info(t, id).GetWorkerName() != "w1" {
		t.Skip("the job did not land on w1")
	}
	w := env.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "a checkpoint", func() bool { return len(w.seqsCopy()) >= 1 })
	env.cli(t, "jobs", "cancel", blocker)
	env.waitStatus(t, blocker, pb.JobStatus_CANCELED, 30*time.Second)

	code, so, se := env.cli(t, "jobs", "migrate", id, "--to", "w2", "--migrate-timeout", "2s")
	if code == 0 || !strings.Contains(so+se, "guest did not stop in time") || !strings.Contains(so+se, "keeps running on w1") {
		t.Fatalf("aborting migrate: %d\n%s\n%s", code, so, se)
	}
	if info := env.info(t, id); info.GetStatus() != pb.JobStatus_RUNNING || info.GetWorkerName() != "w1" || info.GetMigration() != nil || info.GetAttempts() != 1 {
		t.Fatalf("after an aborted migration: %v on %s migration=%v attempts=%d", info.GetStatus(), info.GetWorkerName(), info.GetMigration(), info.GetAttempts())
	}

	// 2. --force kills it and resumes elsewhere from the latest checkpoint
	code, so, se = env.cli(t, "jobs", "migrate", id, "--to", "w2", "--migrate-timeout", "2s", "--force")
	if code != 0 || !strings.Contains(so, "guest did not stop in time: the attempt is cancelled") || !strings.Contains(so, "resumed on w2 from checkpoint") {
		t.Fatalf("--force migrate: %d\n%s\n%s", code, so, se)
	}
	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)
	info := env.info(t, id)
	if h := info.GetAttemptHistory(); len(h) != 2 || h[0].WorkerName != "w1" || h[1].WorkerName != "w2" || h[1].ResumedFromSeq == 0 || info.GetRetriesUsed() != 0 {
		t.Fatalf("history %v retries %d", attemptNames(info), info.GetRetriesUsed())
	}
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("forced migration is not bit-identical:\n got %s\nwant %s", got, want)
	}
	evs := env.events(t, id)
	if len(ofType(evs, "migrate_failed")) != 1 || len(ofType(evs, "migrate_force_kill")) != 1 {
		t.Errorf("events: failed=%d force_kill=%d", len(ofType(evs, "migrate_failed")), len(ofType(evs, "migrate_force_kill")))
	}
	for _, e := range ofType(evs, "migrate_failed") {
		if r, _ := e.M["reason"].(string); !strings.Contains(r, "guest did not stop in time") {
			t.Errorf("migrate_failed reason %q", r)
		}
	}

	// 3. no checkpoint at all: --force aborts; --force --restart starts from scratch (same digest, deterministic)
	blocker = env.submitJob(t, guestPackage(t), []string{"--worker", "w2"}, "sleep")
	env.waitStatus(t, blocker, pb.JobStatus_RUNNING, 30*time.Second)
	id2 := env.submitJob(t, tar, nil, ckptDemoArgs(200, 0, "25ms", "-ignore-stop")...)
	env.waitStatus(t, id2, pb.JobStatus_RUNNING, 30*time.Second)
	if env.info(t, id2).GetWorkerName() != "w1" {
		t.Skip("the job did not land on w1")
	}
	env.cli(t, "jobs", "cancel", blocker)
	code, so, se = env.cli(t, "jobs", "migrate", id2, "--to", "w2", "--migrate-timeout", "1s", "--force")
	if code == 0 || !strings.Contains(so+se, "no checkpoint to resume from") {
		t.Fatalf("--force without a checkpoint: %d\n%s\n%s", code, so, se)
	}
	if env.info(t, id2).GetStatus() != pb.JobStatus_RUNNING {
		t.Fatal("the job must keep running")
	}
	code, so, se = env.cli(t, "jobs", "migrate", id2, "--to", "w2", "--migrate-timeout", "1s", "--force", "--restart")
	if code != 0 || !strings.Contains(so, "restarted from scratch on w2") {
		t.Fatalf("--force --restart: %d\n%s\n%s", code, so, se)
	}
	env.waitStatus(t, id2, pb.JobStatus_SUCCEEDED, 90*time.Second)
	if got := env.digestOf(t, id2); got != want {
		t.Fatalf("restart from scratch: digest %s want %s", got, want)
	}
}

func (w *stepWatcher) seqsCopy() []int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int64(nil), w.seqs...)
}

// The destination is busy: the migrated job waits (QUEUED, MIGRATING, with a reason naming the
// target) and runs there as soon as a slot frees. With --wait-timeout the pin and the exclusion of
// the source are dropped after the wait.
func TestE2EMigrateTargetBusyWaitsThenRuns(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, false)
	env.startWorker(t, "w1")
	want := env.baselineDigest(t, tar, 120)
	id := env.submitJob(t, tar, nil, ckptDemoArgs(120, 20, "30ms")...)
	w := env.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "progress", func() bool { return w.step.Load() >= 10 })
	env.startWorker(t, "w2")
	blocker := env.submitJob(t, guestPackage(t), nil, "sleep") // takes w2's only slot (w1 is busy)
	env.waitStatus(t, blocker, pb.JobStatus_RUNNING, 30*time.Second)

	code, so, se := env.cli(t, "jobs", "migrate", id, "--to", "w2", "--no-wait")
	if code != 0 {
		t.Fatalf("migrate: %d %s %s", code, so, se)
	}
	waitUntil(t, 30*time.Second, "the migrated job to wait in the queue", func() bool {
		i := env.info(t, id)
		return i.GetStatus() == pb.JobStatus_QUEUED && i.GetMigration().GetState() == pb.MigrationState_MIGRATION_HANDOFF
	})
	info := env.info(t, id)
	if !strings.Contains(info.GetQueueReason(), "migrating from w1") || !strings.Contains(info.GetQueueReason(), "target worker w2") {
		t.Errorf("queue reason %q", info.GetQueueReason())
	}
	code, so, _ = env.cli(t, "jobs", "list")
	if code != 0 || !strings.Contains(so, "(MIGRATING)") {
		t.Errorf("jobs list should show MIGRATING:\n%s", so)
	}
	// w1 is idle and free, yet the job does not go back (excluded, pinned to w2)
	time.Sleep(700 * time.Millisecond)
	if env.status(t, id) != pb.JobStatus_QUEUED {
		t.Fatal("the job must wait for its target")
	}
	env.cli(t, "jobs", "cancel", blocker)
	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)
	if h := env.info(t, id).GetAttemptHistory(); len(h) != 2 || h[1].WorkerName != "w2" {
		t.Fatalf("history %v", attemptNames(env.info(t, id)))
	}
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("digest %s want %s", got, want)
	}
}

func TestE2EMigrateWaitTimeoutDropsThePin(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, false)
	env.startWorker(t, "w1")
	want := env.baselineDigest(t, tar, 100)
	id := env.submitJob(t, tar, nil, ckptDemoArgs(100, 20, "30ms")...)
	w := env.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "progress", func() bool { return w.step.Load() >= 8 })
	env.startWorker(t, "w2")
	blocker := env.submitJob(t, guestPackage(t), nil, "sleep")
	env.waitStatus(t, blocker, pb.JobStatus_RUNNING, 30*time.Second)
	if code, so, se := env.cli(t, "jobs", "migrate", id, "--to", "w2", "--wait-timeout", "2s", "--no-wait"); code != 0 {
		t.Fatalf("migrate: %d %s %s", code, so, se)
	}
	// w2 stays busy; after 2 s the pin and the exclusion go and the job resumes on w1 (the only free worker)
	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)
	evs := env.events(t, id)
	if len(ofType(evs, "migrate_pin_dropped")) != 1 {
		t.Fatalf("want a migrate_pin_dropped event: %v", len(evs))
	}
	if h := env.info(t, id).GetAttemptHistory(); len(h) != 2 || h[1].WorkerName != "w1" || h[1].ResumedFromSeq == 0 {
		t.Fatalf("history %v", attemptNames(env.info(t, id)))
	}
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("digest %s want %s", got, want)
	}
}

// drain --migrate on a worker with three running jobs plus one that cannot be migrated.
func TestE2EDrainMigrateThreeJobs(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, false)
	env.startWorkerSlots(t, "w1", 4, nil)
	want := env.baselineDigest(t, tar, 100)
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, env.submitJob(t, tar, nil, ckptDemoArgs(100, 25, "40ms")...))
	}
	sleeper := env.submitJob(t, guestPackage(t), nil, "sleep")
	for _, id := range append(append([]string{}, ids...), sleeper) {
		env.waitStatus(t, id, pb.JobStatus_RUNNING, 60*time.Second)
	}
	w := env.watchSteps(t, ids[2])
	waitUntil(t, 60*time.Second, "progress", func() bool { return w.step.Load() >= 5 })
	env.startWorkerSlots(t, "w2", 4, nil)

	code, so, se := env.cli(t, "workers", "drain", "w1", "--migrate", "--timeout", "6s")
	// the sleeper cannot be migrated: it is listed and left running, so the worker is not empty
	if code != 1 || !strings.Contains(so, "3 job(s) are being migrated") || !strings.Contains(so, sleeper) || !strings.Contains(so, "checkpoint support") {
		t.Fatalf("drain: %d\n%s\n%s", code, so, se)
	}
	if !strings.Contains(se, "still has 1 job(s)") || !strings.Contains(se, sleeper) {
		t.Errorf("stderr should name the straggler: %s", se)
	}
	if code, so, _ = env.cli(t, "workers"); code != 0 || !strings.Contains(so, "connected (draining)") {
		t.Errorf("workers should show draining:\n%s", so)
	}
	for _, id := range ids {
		env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)
		info := env.info(t, id)
		if h := info.GetAttemptHistory(); len(h) != 2 || h[0].WorkerName != "w1" || h[1].WorkerName != "w2" || info.GetRetriesUsed() != 0 {
			t.Fatalf("job %s history %v", id, attemptNames(info))
		}
		requireEveryStepOnce(t, env.events(t, id), 100)
		if got := env.digestOf(t, id); got != want {
			t.Fatalf("job %s digest %s want %s", id, got, want)
		}
	}
	// nothing new is offered to the drained worker; undrain makes it usable again
	later := env.submitJob(t, tar, nil, ckptDemoArgs(10, 0, "1ms")...)
	env.waitStatus(t, later, pb.JobStatus_SUCCEEDED, 60*time.Second)
	if env.info(t, later).GetWorkerName() != "w2" {
		t.Errorf("a drained worker was offered a job")
	}
	if code, _, se := env.cli(t, "workers", "undrain", "w1"); code != 0 {
		t.Fatalf("undrain: %s", se)
	}
	// the straggler can be restarted elsewhere with --restart
	code, so, se = env.cli(t, "workers", "drain", "w1", "--migrate", "--restart", "--timeout", "30s")
	if code != 0 || !strings.Contains(so, "w1 is empty") {
		t.Fatalf("drain --restart: %d\n%s\n%s", code, so, se)
	}
	if env.info(t, sleeper).GetWorkerName() != "w2" {
		t.Errorf("the straggler should have restarted on w2")
	}
	env.cli(t, "jobs", "cancel", sleeper)
}

// A worker that is shut down (SIGTERM / ctx cancel without --finish-jobs) asks its checkpoint-capable
// jobs to stop; the server resumes them elsewhere from the final checkpoint, without consuming the
// retry budget. A job that cannot checkpoint is cancelled as before (and counts as a lost attempt).
func TestE2EWorkerShutdownMigrates(t *testing.T) {
	tar := ckptDemoPackage(t)
	env := startE2E(t, false)
	stop1 := env.startWorkerSlots(t, "w1", 2, nil)
	want := env.baselineDigest(t, tar, 140)
	id := env.submitJob(t, tar, nil, ckptDemoArgs(140, 0, "25ms")...)
	plain := env.submitJob(t, guestPackage(t), nil, "sleep")
	env.waitStatus(t, id, pb.JobStatus_RUNNING, 30*time.Second)
	env.waitStatus(t, plain, pb.JobStatus_RUNNING, 30*time.Second)
	w := env.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "progress", func() bool { return w.step.Load() >= 15 })
	env.startWorkerSlots(t, "w2", 2, nil)

	stop1() // graceful shutdown of w1

	env.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 90*time.Second)
	info := env.info(t, id)
	if h := info.GetAttemptHistory(); len(h) != 2 || h[0].EndReason != "migrated" || h[1].WorkerName != "w2" || h[1].ResumedFromSeq == 0 {
		t.Fatalf("history %v", attemptNames(info))
	}
	if info.GetRetriesUsed() != 0 {
		t.Errorf("retries_used %d", info.GetRetriesUsed())
	}
	requireEveryStepOnce(t, env.events(t, id), 140)
	if got := env.digestOf(t, id); got != want {
		t.Fatalf("digest %s want %s", got, want)
	}
	// the non-checkpointable job took the old path: a lost attempt, re-run on w2
	waitUntil(t, 30*time.Second, "the plain job to restart on w2", func() bool {
		i := env.info(t, plain)
		return i.GetStatus() == pb.JobStatus_RUNNING && i.GetWorkerName() == "w2"
	})
	if env.info(t, plain).GetRetriesUsed() != 1 {
		t.Errorf("a cancelled non-checkpointable job consumes the budget: %d", env.info(t, plain).GetRetriesUsed())
	}
	env.cli(t, "jobs", "cancel", plain)
}

// The server is restarted in the middle of a migration. The persisted migration state, the
// worker's reconnect and its spooled result complete the migration exactly once, with either store.
func TestE2EMigrateServerRestartMidMigration(t *testing.T) {
	for _, st := range []string{server.StoreSQLite, server.StoreFiles} {
		t.Run(st, func(t *testing.T) { testMigrateServerRestart(t, st) })
	}
}

type restartableEnv struct {
	*e2eEnv
	t      *testing.T
	store  string
	data   string
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (r *restartableEnv) start() {
	r.t.Helper()
	srv, err := server.New(server.Config{DataDir: r.data, Store: r.store, WorkerToken: e2eWorkerToken, SubmitToken: e2eSubmitToken})
	if err != nil {
		r.t.Fatal(err)
	}
	var lis net.Listener
	for i := 0; ; i++ {
		if lis, err = net.Listen("tcp", r.addr); err == nil {
			break
		}
		if i > 100 {
			r.t.Fatalf("cannot re-listen on %s: %v", r.addr, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.srv = cancel, srv
	r.wg.Add(1)
	go func() { defer r.wg.Done(); srv.Serve(ctx, lis) }()
}

func (r *restartableEnv) stop() {
	r.cancel()
	r.wg.Wait()
	r.srv.Close()
}

func testMigrateServerRestart(t *testing.T, store string) {
	tar := ckptDemoPackage(t)
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("no loopback")
	}
	addr := l.Addr().String()
	l.Close()
	r := &restartableEnv{e2eEnv: &e2eEnv{addr: addr, dir: dir, tokFile: writeFile(t, dir, "submit.token", e2eSubmitToken+"\n")}, t: t, store: store, data: filepath.Join(dir, "data")}
	r.start()
	t.Cleanup(func() { r.stop() })
	fast := func(c *client.Config) { c.ReconnectMin, c.ReconnectMax = 50, 300 }
	r.startWorkerSlots(t, "w1", 1, fast)
	want := r.baselineDigest(t, tar, 60)

	id := r.submitJob(t, tar, nil, ckptDemoArgs(60, 0, "120ms")...)
	w := r.watchSteps(t, id)
	waitUntil(t, 60*time.Second, "progress", func() bool { return w.step.Load() >= 5 })
	r.startWorkerSlots(t, "w2", 1, fast)
	if code, so, se := r.cli(t, "jobs", "migrate", id, "--to", "w2", "--no-wait"); code != 0 {
		t.Fatalf("migrate: %d %s %s", code, so, se)
	}
	r.stop() // mid-migration: STOPPING is in the store; the guest is about to stop with nobody listening
	time.Sleep(1500 * time.Millisecond)
	r.start()

	r.waitStatus(t, id, pb.JobStatus_SUCCEEDED, 120*time.Second)
	info := r.info(t, id)
	if h := info.GetAttemptHistory(); len(h) != 2 || h[0].WorkerName != "w1" || h[0].EndReason != "migrated" || h[1].WorkerName != "w2" || h[1].ResumedFromSeq == 0 {
		t.Fatalf("history %v", attemptNames(info))
	}
	if info.GetRetriesUsed() != 0 || info.GetAttempts() != 2 {
		t.Errorf("retries %d attempts %d", info.GetRetriesUsed(), info.GetAttempts())
	}
	requireEveryStepOnce(t, r.events(t, id), 60) // no double execution, nothing lost
	if got := r.digestOf(t, id); got != want {
		t.Fatalf("digest %s want %s", got, want)
	}
}
