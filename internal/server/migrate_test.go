package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/pb"
)

// Server-side tests of migration (DIST.md section 15) against fake workers: the protocol and the
// state machine, with an injected clock for the timers.

func (f *fw) stopMsg() *pb.StopJob {
	f.t.Helper()
	m := f.recv()
	if m.GetStopJob() == nil {
		f.t.Fatalf("worker %s: expected StopJob, got %v", f.id, m)
	}
	return m.GetStopJob()
}

func (f *fw) stopAck(o *pb.JobOffer, ok bool, why string, withdraw bool) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_StopAck{StopAck: &pb.StopAck{
		JobId: o.JobId, Attempt: o.Attempt, Accepted: ok, Reason: why, Withdraw: withdraw}}})
}

// stopped reports the end of an attempt that honored STOP_REQUESTED.
func (f *fw) stopped(o *pb.JobOffer, ref *pb.CheckpointRef, committedSeq uint64) {
	f.phase(o, pb.JobPhase_PHASE_UPLOADING)
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{
		JobId: o.JobId, Attempt: o.Attempt, ExitCode: 75, Reason: "stopped", OutputsPartial: true, Checkpoint: ref, CheckpointSeq: committedSeq}}})
}

func (e *env) migrateRPC(id string, mod func(*pb.MigrateRequest)) (*pb.MigrateResponse, error) {
	req := &pb.MigrateRequest{JobId: id}
	if mod != nil {
		mod(req)
	}
	return e.jobs.Migrate(context.Background(), req)
}

func (e *env) mustMigrate(id string, mod func(*pb.MigrateRequest)) *pb.MigrateResponse {
	e.t.Helper()
	r, err := e.migrateRPC(id, mod)
	if err != nil {
		e.t.Fatalf("migrate %s: %v", id, err)
	}
	return r
}

func (e *env) evTypes(id string) []string {
	e.t.Helper()
	var out []string
	for _, ev := range e.watch(id, 0, false) {
		var m struct{ Type string }
		json.Unmarshal(ev.Json, &m)
		out = append(out, m.Type)
	}
	return out
}

// evFind returns the fields of the last event of the given type.
func (e *env) evFind(id, typ string) map[string]any {
	e.t.Helper()
	var found map[string]any
	for _, ev := range e.watch(id, 0, false) {
		var m map[string]any
		if json.Unmarshal(ev.Json, &m) == nil && m["type"] == typ {
			found = m
		}
	}
	return found
}

func countOf(ss []string, s string) int {
	n := 0
	for _, x := range ss {
		if x == s {
			n++
		}
	}
	return n
}

func (e *env) attemptNames(id string) []string {
	var out []string
	for _, a := range e.get(id).AttemptHistory {
		out = append(out, a.WorkerName+":"+a.EndReason)
	}
	return out
}

func longTimers(c *Config) { c.StatusInterval, c.ReconnectGrace = 24*time.Hour, 24*time.Hour }

// The whole flow: the source is asked to stop, nothing is offered until the source attempt has
// ended, the job comes back with its original place (submit time, priority), excluding the source and
// pinned to the target, resuming from the checkpoint; the budget is untouched.
func TestMigrateFlowKeepsPlaceAndPriority(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	a, oa := e.running(w1, func(s *pb.JobSpec) { ckptSpec(s); s.Priority = 3 })
	created := e.get(a).Created.AsTime()
	w2 := e.connect("w2", nil, nil)
	x, ox := e.running(w2, nil)
	b := e.submit(func(s *pb.JobSpec) { s.Priority = 3 })
	c := e.submit(func(s *pb.JobSpec) { s.Priority = 9 })
	d := e.submit(func(s *pb.JobSpec) { s.Priority = 0 })
	sameIDs(t, "queue before", e.queueOrder(), []string{c, b, d})

	r := e.mustMigrate(a, func(q *pb.MigrateRequest) { q.TargetWorker = "name-w2" })
	if r.Migration.State != pb.MigrationState_MIGRATION_STOPPING || r.Migration.TargetWorker != "w2" || r.Migration.SourceWorkerName != "name-w1" {
		t.Fatalf("%v", r.Migration)
	}
	if st := w1.stopMsg(); st.JobId != a || st.Attempt != oa.Attempt || st.Withdraw || st.Reason != "user" {
		t.Fatalf("StopJob %v", st)
	}
	if ji := e.get(a); ji.Status != pb.JobStatus_RUNNING || ji.Migration.State != pb.MigrationState_MIGRATION_STOPPING {
		t.Fatalf("while stopping: %v %v", ji.Status, ji.Migration)
	}
	if _, err := e.migrateRPC(a, nil); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "already being migrated") {
		t.Errorf("second migrate: %v", err)
	}
	w1.stopAck(oa, true, "", false)
	eventually(t, 5*time.Second, "migrate_stopping", func() bool { return countOf(e.evTypes(a), "migrate_stopping") == 1 })

	// free the destination: nothing may be offered while the source attempt is still alive
	w2.result(ox, 0, "ok")
	w2.resultAck()
	e.waitStatus(x, pb.JobStatus_SUCCEEDED)
	// (b, c and d are queued: one of them gets w2; the migrating job is not offered anywhere yet)
	o2 := w2.offer()
	if o2.JobId == a {
		t.Fatal("the job was offered while its source attempt had not ended: double execution")
	}
	w1.expectNothing(100 * time.Millisecond)
	if e.get(a).Status != pb.JobStatus_RUNNING {
		t.Fatal("still RUNNING (stopping) on the source")
	}
	w2.result(o2, 0, "ok")
	w2.resultAck()

	// the guest checkpoints and stops
	ref := e.mkCkpt(oa, 1, map[string]string{"state": "s1"})
	w1.committed(oa, ref)
	w1.stopped(oa, ref, 1)
	if ack := w1.resultAck(); !ack.Accepted || ack.JobId != a {
		t.Fatalf("%v", ack)
	}
	ji := e.get(a)
	if ji.Migration.State != pb.MigrationState_MIGRATION_HANDOFF && ji.Status == pb.JobStatus_QUEUED {
		t.Fatalf("%v", ji.Migration)
	}
	if ji.Priority != 3 || !ji.Created.AsTime().Equal(created) {
		t.Errorf("place changed: priority %d created %v (was %v)", ji.Priority, ji.Created.AsTime(), created)
	}
	if ji.RetriesUsed != 0 || ji.Reason != "" {
		t.Errorf("retries %d reason %q: a migration is not a failure", ji.RetriesUsed, ji.Reason)
	}
	// the next attempt is the pinned one: w2, a new attempt number, from the checkpoint
	var oa2 *pb.JobOffer
	for oa2 == nil {
		o := w2.offer()
		if o.JobId == a {
			oa2 = o
		} else {
			w2.run(o)
			w2.result(o, 0, "ok")
			w2.resultAck()
		}
	}
	if oa2.Attempt <= oa.Attempt || oa2.ResumeFrom.GetSeq() != 1 || oa2.ResumeFrom.GetCheckpointId() != "ck1" {
		t.Fatalf("offer: attempt %d (was %d) resume %v", oa2.Attempt, oa.Attempt, oa2.ResumeFrom)
	}
	w2.ack(oa2, true, "")
	eventually(t, 5*time.Second, "migrated event", func() bool { return countOf(e.evTypes(a), "migrated") == 1 })
	if ev := e.evFind(a, "migrated"); ev["from"] != "name-w1" || ev["to"] != "name-w2" {
		t.Errorf("migrated event %v", ev)
	}
	w2.phase(oa2, pb.JobPhase_PHASE_STAGING)
	w2.phase(oa2, pb.JobPhase_PHASE_RUNNING)
	e.waitStatus(a, pb.JobStatus_RUNNING)
	ji = e.get(a)
	if ji.Migration != nil || ji.WorkerName != "name-w2" || ji.Attempts != 2 {
		t.Fatalf("after resume: migration %v worker %s attempts %d", ji.Migration, ji.WorkerName, ji.Attempts)
	}
	if got := e.attemptNames(a); strings.Join(got, ",") != "name-w1:migrated,name-w2:" {
		t.Errorf("attempt history %v", got)
	}
	if h := ji.AttemptHistory; h[0].ResumedFromSeq != 0 || h[1].ResumedFromSeq != 1 || h[1].ResumedFromStep != 100 {
		t.Errorf("resume info in the history: %v", h)
	}
	types := e.evTypes(a)
	for _, want := range []string{"migrate_requested", "migrate_stopping", "checkpoint_committed", "migrate_stopped", "migrated", "resumed_on"} {
		if countOf(types, want) != 1 {
			t.Errorf("%s events: %d (%v)", want, countOf(types, want), types)
		}
	}
	if ev := e.evFind(a, "resumed_on"); ev["worker"] != "name-w2" || ev["checkpoint_seq"] != float64(1) {
		t.Errorf("resumed_on %v", ev)
	}
	checkGapless(t, e.watch(a, 0, false), 0)
	_ = d
}

// The migrating job keeps its place in the queue while it waits for its target.
func TestMigrateWaitingJobKeepsQueuePosition(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	a, oa := e.running(w1, func(s *pb.JobSpec) { ckptSpec(s); s.Priority = 3 })
	w2 := e.connect("w2", nil, nil)
	e.running(w2, nil) // keeps the target busy
	b := e.submit(func(s *pb.JobSpec) { s.Priority = 3 })
	c := e.submit(func(s *pb.JobSpec) { s.Priority = 9 })
	d := e.submit(func(s *pb.JobSpec) { s.Priority = 0 })

	e.mustMigrate(a, func(q *pb.MigrateRequest) { q.TargetWorker = "w2" })
	w1.stopMsg()
	w1.stopAck(oa, true, "", false)
	ref := e.mkCkpt(oa, 1, map[string]string{"state": "s1"})
	w1.stopped(oa, ref, 1)
	w1.resultAck()
	// w1 is free now but the job is excluded from it: the queue's best job (c) takes it, a waits at the front of the rest
	oc := w1.offer()
	if oc.JobId != c {
		t.Fatalf("w1 was offered %s, want %s", oc.JobId, c)
	}
	sameIDs(t, "queue", e.queueOrder(), []string{a, b, d})
	ji := e.get(a)
	if !strings.Contains(ji.QueueReason, "migrating from name-w1") || !strings.Contains(ji.QueueReason, "resumes checkpoint #1") || !strings.Contains(ji.QueueReason, "target worker name-w2") {
		t.Errorf("queue reason %q", ji.QueueReason)
	}
	w1.expectNothing(50 * time.Millisecond)
}

func TestMigrateWithoutTargetExcludesTheSource(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	a, oa := e.running(w1, ckptSpec)
	// no other worker: refused up front, with the reason per worker
	_, err := e.migrateRPC(a, nil)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no other worker can take it") {
		t.Fatalf("migrate with nowhere to go: %v", err)
	}
	if e.get(a).Migration != nil {
		t.Fatal("a refused migration leaves nothing behind")
	}
	w2 := e.connect("w2", nil, nil)
	e.mustMigrate(a, nil)
	w1.stopMsg()
	w1.stopAck(oa, true, "", false)
	w2.expectNothing(100 * time.Millisecond) // the source attempt is still running
	ref := e.mkCkpt(oa, 2, map[string]string{"state": "s"})
	w1.stopped(oa, ref, 2)
	w1.resultAck()
	o2 := w2.offer()
	if o2.JobId != a || o2.ResumeFrom.GetSeq() != 2 {
		t.Fatalf("%v", o2)
	}
	w1.expectNothing(100 * time.Millisecond)
	// with --allow-source the source may take it back: free w2 first? it is the only candidate here
	w2.ack(o2, true, "")
}

func TestMigrateRefusals(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	e.connect("w2", nil, nil)
	expect := func(what, id string, substr ...string) {
		t.Helper()
		_, err := e.migrateRPC(id, nil)
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s: %v", what, err)
		}
		for _, s := range substr {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: error lacks %q: %v", what, s, err)
			}
		}
	}
	if _, err := e.migrateRPC("nope", nil); status.Code(err) != codes.NotFound {
		t.Errorf("unknown job: %v", err)
	}
	staging := e.submit(ckptSpec)
	o := w1.offer()
	w1.ack(o, true, "")
	w1.phase(o, pb.JobPhase_PHASE_STAGING)
	e.waitStatus(staging, pb.JobStatus_STAGING)
	expect("staging", staging, "STAGING", "has not started")
	w1.phase(o, pb.JobPhase_PHASE_RUNNING)
	e.waitStatus(staging, pb.JobStatus_RUNNING)
	w1.phase(o, pb.JobPhase_PHASE_UPLOADING)
	e.waitStatus(staging, pb.JobStatus_UPLOADING)
	expect("uploading", staging, "UPLOADING")
	w1.result(o, 0, "ok")
	w1.resultAck()
	e.waitStatus(staging, pb.JobStatus_SUCCEEDED)
	expect("finished", staging, "already finished")
	// fill both workers so a third job waits in the queue
	e.submit(nil)
	e.submit(nil)
	queued := e.submit(nil)
	expect("queued", queued, "queued", "nothing to migrate")
	// a worker that is away: the worker-loss path is the way
	e2 := newEnv(t, longTimers)
	wa := e2.connect("wa", nil, nil)
	id, _ := e2.running(wa, ckptSpec)
	e2.connect("wb", nil, nil)
	wa.drop()
	eventually(t, 5*time.Second, "lost", func() bool { return !e2.workerConnected("wa") })
	if _, err := e2.migrateRPC(id, nil); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("worker away: %v", err)
	}
}

func TestMigrateUnsupportedPackage(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, func(s *pb.JobSpec) { s.Checkpoint = &pb.CheckpointSpec{Supported: false} })
	w2 := e.connect("w2", nil, nil)
	_, err := e.migrateRPC(id, func(r *pb.MigrateRequest) { r.TargetWorker = "w2" })
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "cannot be migrated") ||
		!strings.Contains(err.Error(), "checkpoint support") || !strings.Contains(err.Error(), "--restart") {
		t.Fatalf("%v", err)
	}
	w1.expectNothing(50 * time.Millisecond)
	if e.get(id).Migration != nil || e.get(id).Status != pb.JobStatus_RUNNING {
		t.Fatal("nothing may change")
	}
	// --restart: the attempt is cancelled and the job re-runs from scratch elsewhere; no budget used
	r := e.mustMigrate(id, func(r *pb.MigrateRequest) { r.TargetWorker = "w2"; r.Restart = true })
	if r.Migration.State != pb.MigrationState_MIGRATION_KILLING {
		t.Fatalf("%v", r.Migration)
	}
	if c := w1.cancelMsg(); c.JobId != id || !strings.Contains(c.Reason, "migration") {
		t.Fatalf("%v", c)
	}
	w1.result(o, 130, "canceled")
	w1.resultAck()
	o2 := w2.offer()
	if o2.JobId != id || o2.ResumeFrom != nil || o2.Attempt <= o.Attempt {
		t.Fatalf("restart offer: %v", o2)
	}
	ji := e.get(id)
	if ji.RetriesUsed != 0 || ji.Status == pb.JobStatus_CANCELED || ji.Status == pb.JobStatus_FAILED {
		t.Fatalf("restart state: %v retries %d", ji.Status, ji.RetriesUsed)
	}
	if e.attemptNames(id)[0] != "name-w1:migrated" {
		t.Errorf("history %v", e.attemptNames(id))
	}
}

// A guest that never stops: the default is to abort and let the job run on; a stop that arrives late is
// still honored (the job resumes from its final checkpoint, nothing is lost).
func TestMigrateAbortsWhenGuestDoesNotStop(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	e.connect("w2", nil, nil)
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.TargetWorker = "w2"; r.MigrateTimeoutS = 60 })
	w1.stopMsg()
	w1.stopAck(o, true, "", false)
	e.advance(30 * time.Second)
	time.Sleep(1300 * time.Millisecond) // a tick
	if e.get(id).Migration == nil {
		t.Fatal("aborted before the timeout")
	}
	e.advance(40 * time.Second)
	if st := w1.stopMsg(); !st.Withdraw || st.JobId != id {
		t.Fatalf("expected a withdraw, got %v", st)
	}
	eventually(t, 5*time.Second, "abort", func() bool { return e.get(id).Migration == nil })
	if e.get(id).Status != pb.JobStatus_RUNNING || e.get(id).WorkerName != "name-w1" {
		t.Fatalf("the job must keep running on the source: %v on %s", e.get(id).Status, e.get(id).WorkerName)
	}
	ev := e.evFind(id, "migrate_failed")
	if ev == nil || !strings.Contains(ev["reason"].(string), "guest did not stop in time") || !strings.Contains(ev["reason"].(string), "keeps running on name-w1") {
		t.Fatalf("migrate_failed event %v", ev)
	}
	// the guest stops anyway, late: not a failure, resumed from its final checkpoint
	ref := e.mkCkpt(o, 1, map[string]string{"s": "1"})
	w1.stopped(o, ref, 1)
	w1.resultAck()
	eventually(t, 5*time.Second, "re-queued", func() bool { return e.get(id).Status != pb.JobStatus_RUNNING })
	ji := e.get(id)
	if ji.Reason != "" || ji.RetriesUsed != 0 || len(ji.Checkpoints) != 1 {
		t.Fatalf("late stop: reason %q retries %d ckpts %d", ji.Reason, ji.RetriesUsed, len(ji.Checkpoints))
	}
}

func TestMigrateForceKillsAndResumesFromLatestCheckpoint(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	w1.committed(o, e.mkCkpt(o, 1, map[string]string{"s": "1"}))
	eventually(t, 5*time.Second, "checkpoint", func() bool { return len(e.get(id).Checkpoints) == 1 })
	w2 := e.connect("w2", nil, nil)
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.Force = true; r.MigrateTimeoutS = 10 })
	w1.stopMsg()
	e.advance(11 * time.Second)
	if c := w1.cancelMsg(); c.JobId != id || !strings.Contains(c.Reason, "--force") {
		t.Fatalf("%v", c)
	}
	if e.get(id).Migration.State != pb.MigrationState_MIGRATION_KILLING {
		t.Fatalf("%v", e.get(id).Migration)
	}
	// still not double-run: nothing is offered until the worker says the attempt ended
	w2.expectNothing(100 * time.Millisecond)
	w1.result(o, 130, "canceled")
	w1.resultAck()
	o2 := w2.offer()
	if o2.JobId != id || o2.ResumeFrom.GetSeq() != 1 {
		t.Fatalf("%v", o2)
	}
	ji := e.get(id)
	if ji.RetriesUsed != 0 || ji.Status == pb.JobStatus_CANCELED {
		t.Fatalf("a forced migration is not a cancel or a failure: %v retries %d", ji.Status, ji.RetriesUsed)
	}
	if ev := e.evFind(id, "migrate_force_kill"); ev == nil || !strings.Contains(ev["detail"].(string), "checkpoint #1") {
		t.Errorf("force_kill event %v", ev)
	}
}

func TestMigrateForceWithoutCheckpoint(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	w2 := e.connect("w2", nil, nil)
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.Force = true; r.MigrateTimeoutS = 10 })
	w1.stopMsg()
	e.advance(11 * time.Second)
	if st := w1.stopMsg(); !st.Withdraw {
		t.Fatalf("expected the stop to be withdrawn (nothing to resume from): %v", st)
	}
	eventually(t, 5*time.Second, "abort", func() bool { return e.get(id).Migration == nil })
	ev := e.evFind(id, "migrate_failed")
	if ev == nil || !strings.Contains(ev["reason"].(string), "no checkpoint to resume from") || !strings.Contains(ev["reason"].(string), "--restart") {
		t.Fatalf("%v", ev)
	}
	// with --restart the same situation starts from scratch
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.Force = true; r.Restart = true; r.MigrateTimeoutS = 10 })
	w1.stopMsg()
	e.advance(11 * time.Second)
	w1.cancelMsg()
	w1.result(o, 130, "canceled")
	w1.resultAck()
	o2 := w2.offer()
	if o2.JobId != id || o2.ResumeFrom != nil {
		t.Fatalf("restart from scratch: %v", o2)
	}
}

func TestMigrateRefusedByTheWorker(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, nil) // spec has no checkpoint info: the worker is the authority
	e.connect("w2", nil, nil)
	e.mustMigrate(id, nil)
	w1.stopMsg()
	w1.stopAck(o, false, "the package does not support checkpoints", false)
	eventually(t, 5*time.Second, "abort", func() bool { return e.get(id).Migration == nil })
	ev := e.evFind(id, "migrate_failed")
	if ev == nil || !strings.Contains(ev["reason"].(string), "the package does not support checkpoints") {
		t.Fatalf("%v", ev)
	}
	if e.get(id).Status != pb.JobStatus_RUNNING {
		t.Fatal("the job keeps running")
	}
}

func TestMigratePausedJobIsResumedThenStopped(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	e.connect("w2", nil, nil)
	e.pauseRPC(id, 0)
	w1.pauseMsg()
	w1.pausePhase(o, pb.JobPhase_PHASE_PAUSED, "")
	e.waitStatus(id, pb.JobStatus_PAUSED)
	e.mustMigrate(id, nil)
	w1.resumeMsg() // the guest must run to reach its safe point
	w1.stopMsg()
	ji := e.get(id)
	if ji.Status == pb.JobStatus_PAUSED || ji.Status == pb.JobStatus_PAUSING {
		t.Fatalf("a migrating job is not paused any more: %v", ji.Status)
	}
}

func TestMigrateCancelWhileStopping(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	e.connect("w2", nil, nil)
	e.mustMigrate(id, nil)
	w1.stopMsg()
	e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: id})
	w1.cancelMsg()
	ref := e.mkCkpt(o, 1, map[string]string{"s": "1"})
	w1.stopped(o, ref, 1) // the guest had already stopped
	w1.resultAck()
	ji := e.waitStatus(id, pb.JobStatus_CANCELED)
	if ji.Migration != nil {
		t.Fatalf("%v", ji.Migration)
	}
}

func TestMigrateJobEndsBeforeStopping(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	e.connect("w2", nil, nil)
	e.mustMigrate(id, nil)
	w1.stopMsg()
	w1.result(o, 0, "ok") // the guest simply finished
	w1.resultAck()
	ji := e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	if ji.Migration != nil {
		t.Fatal("migration must be cleared")
	}
	if ev := e.evFind(id, "migrate_canceled"); ev == nil || !strings.Contains(ev["reason"].(string), "SUCCEEDED") {
		t.Fatalf("%v", ev)
	}
}

// The source worker dies mid-migration: the worker-loss path takes over (resume from the newest
// checkpoint, budget consumed), the pin is still honored.
func TestMigrateSourceLostMidMigration(t *testing.T) {
	e := newEnv(t, nil) // short grace
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	w1.committed(o, e.mkCkpt(o, 1, map[string]string{"s": "1"}))
	eventually(t, 5*time.Second, "checkpoint", func() bool { return len(e.get(id).Checkpoints) == 1 })
	w2 := e.connect("w2", nil, nil)
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.TargetWorker = "w2" })
	w1.stopMsg()
	w1.drop()
	eventually(t, 5*time.Second, "lost", func() bool { return !e.workerConnected("w1") })
	e.advance(10 * time.Second) // past the reconnect grace
	o2 := w2.offer()
	if o2.JobId != id || o2.ResumeFrom.GetSeq() != 1 {
		t.Fatalf("%v", o2)
	}
	ji := e.get(id)
	if ji.RetriesUsed != 1 {
		t.Errorf("the worker-loss path consumes the budget: retries %d", ji.RetriesUsed)
	}
	if countOf(e.evTypes(id), "migrate_source_lost") != 1 {
		t.Errorf("events %v", e.evTypes(id))
	}
	if got := e.attemptNames(id); got[0] != "name-w1:worker_lost" {
		t.Errorf("history %v", got)
	}
}

// The final checkpoint did not reach the server: the job resumes from the newest one it has and says so.
func TestMigrateFinalCheckpointNotUploaded(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	w1.committed(o, e.mkCkpt(o, 1, map[string]string{"s": "1"}))
	eventually(t, 5*time.Second, "checkpoint", func() bool { return len(e.get(id).Checkpoints) == 1 })
	w2 := e.connect("w2", nil, nil)
	e.mustMigrate(id, nil)
	w1.stopMsg()
	w1.stopped(o, nil, 2) // committed #2 locally; the upload failed
	w1.resultAck()
	o2 := w2.offer()
	if o2.ResumeFrom.GetSeq() != 1 {
		t.Fatalf("resume %v", o2.ResumeFrom)
	}
	ev := e.evFind(id, "migrate_warning")
	if ev == nil || !strings.Contains(ev["detail"].(string), "upload did not finish") {
		t.Fatalf("%v", ev)
	}
	if e.get(id).RetriesUsed != 0 {
		t.Error("budget")
	}
	// a checkpoint whose blobs the server lacks is ignored the same way
	w2.run(o2)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.AllowSource = true })
	w2.stopMsg()
	bad := &pb.CheckpointRef{CheckpointId: "ghost", JobId: id, Attempt: o2.Attempt, Seq: 5, Step: 500,
		Files:     []*pb.OutputFile{{Path: "s", Blob: &pb.BlobRef{Digest: "sha256:" + strings.Repeat("ab", 32), Size: 3}}},
		TotalSize: 3, Manifest: &pb.BlobRef{Digest: "sha256:" + strings.Repeat("cd", 32), Size: 3}}
	w2.stopped(o2, bad, 5)
	w2.resultAck()
	if ji := e.get(id); ji.Checkpoints[len(ji.Checkpoints)-1].Seq != 1 {
		t.Fatalf("a checkpoint with missing blobs must not be adopted: %v", ji.Checkpoints)
	}
}

// A worker that shuts down on its own sends "stopped": the job is re-queued with the checkpoint,
// no migration was requested, no budget used.
func TestWorkerInitiatedStopRequeuesWithCheckpoint(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, func(s *pb.JobSpec) { ckptSpec(s); s.Limits = &pb.JobLimits{MaxAttempts: 1} })
	w2 := e.connect("w2", nil, nil)
	ref := e.mkCkpt(o, 3, map[string]string{"s": "1"})
	w1.committed(o, ref)
	w1.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Goodbye{Goodbye: &pb.Goodbye{Reason: "shutdown"}}})
	w1.stopped(o, ref, 3)
	w1.resultAck()
	o2 := w2.offer()
	if o2.JobId != id || o2.ResumeFrom.GetSeq() != 3 {
		t.Fatalf("%v", o2)
	}
	ji := e.get(id)
	if ji.RetriesUsed != 0 || ji.Status == pb.JobStatus_FAILED {
		t.Fatalf("with max_attempts=1 a stop must not fail the job: %v retries %d", ji.Status, ji.RetriesUsed)
	}
	if ev := e.evFind(id, "migrate_stopped"); ev == nil || ev["checkpoint_seq"] != float64(3) {
		t.Errorf("%v", ev)
	}
}

// The retry budget is for lost workers only: with max_attempts=1 a job can be migrated again and
// again, and the next worker loss then fails it.
func TestMigrationsDoNotConsumeTheRetryBudget(t *testing.T) {
	e := newEnv(t, nil)
	w1 := e.connect("w1", nil, nil)
	w2 := e.connect("w2", nil, nil)
	id := e.submit(func(s *pb.JobSpec) { ckptSpec(s); s.Limits = &pb.JobLimits{MaxAttempts: 1} })
	o := w1.offer()
	w1.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	cur, curW, other := o, w1, w2
	for i := 1; i <= 3; i++ {
		e.mustMigrate(id, func(r *pb.MigrateRequest) { r.TargetWorker = other.id })
		curW.stopMsg()
		ref := e.mkCkpt(cur, uint64(i), map[string]string{"s": string(rune('a' + i))})
		curW.stopped(cur, ref, uint64(i))
		curW.resultAck()
		next := other.offer()
		if next.ResumeFrom.GetSeq() != uint64(i) {
			t.Fatalf("round %d: %v", i, next.ResumeFrom)
		}
		other.run(next)
		e.waitStatus(id, pb.JobStatus_RUNNING)
		cur, curW, other = next, other, curW
	}
	if ji := e.get(id); ji.RetriesUsed != 0 || ji.Attempts != 4 {
		t.Fatalf("retries %d attempts %d", ji.RetriesUsed, ji.Attempts)
	}
	curW.drop()
	eventually(t, 5*time.Second, "lost", func() bool { return !e.workerConnected(curW.id) })
	e.advance(10 * time.Second)
	ji := e.waitStatus(id, pb.JobStatus_FAILED)
	if ji.Reason != "worker_lost" || ji.RetriesUsed != 1 {
		t.Fatalf("%q retries %d", ji.Reason, ji.RetriesUsed)
	}
}

// A destination that stays busy: after the wait timeout the pin and the exclusion are dropped.
func TestMigratePinDroppedAfterWaitTimeout(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, o := e.running(w1, ckptSpec)
	w2 := e.connect("w2", nil, nil)
	e.running(w2, nil) // busy for good
	e.mustMigrate(id, func(r *pb.MigrateRequest) { r.TargetWorker = "w2"; r.WaitTimeoutS = 60 })
	w1.stopMsg()
	w1.stopped(o, e.mkCkpt(o, 1, map[string]string{"s": "1"}), 1)
	w1.resultAck()
	w1.expectNothing(1200 * time.Millisecond) // excluded and pinned: it waits
	if ji := e.get(id); ji.Status != pb.JobStatus_QUEUED || ji.Migration.PinDeadline == nil {
		t.Fatalf("%v %v", ji.Status, ji.Migration)
	}
	e.advance(61 * time.Second)
	o2 := w1.offer() // the restriction is gone: the idle source takes it back
	if o2.JobId != id || o2.ResumeFrom.GetSeq() != 1 {
		t.Fatalf("%v", o2)
	}
	if countOf(e.evTypes(id), "migrate_pin_dropped") != 1 {
		t.Errorf("events %v", e.evTypes(id))
	}
}

// The heterogeneous-worker check: the destination must be able to run the job like in normal scheduling.
func TestMigrateChecksTheDestination(t *testing.T) {
	e := newEnv(t, longTimers)
	g1c := gpuCaps()
	g1c.Labels = map[string]string{"zone": "a"}
	g1 := e.connect("g1", g1c, nil)
	id, o := e.running(g1, func(s *pb.JobSpec) {
		ckptSpec(s)
		s.Requirements = &pb.Requirements{Gpu: true, MinGpuBufferBytes: 512 << 20, Labels: map[string]string{"zone": "a"}}
	})
	cpu := e.connect("cpu", defaultCaps(), nil)
	_ = cpu
	small := gpuCaps()
	small.Gpu.MaxBufferSize = 1 << 20
	small.Labels = map[string]string{"zone": "a"}
	e.connect("gsmall", small, nil)
	nolabel := gpuCaps()
	e.connect("gnolabel", nolabel, nil)

	for _, tc := range []struct{ to, want string }{
		{"cpu", "needs a GPU slot"},
		{"gsmall", "buffer size"},
		{"gnolabel", "label zone=a"},
		{"ghost", "no worker named"},
	} {
		_, err := e.migrateRPC(id, func(r *pb.MigrateRequest) { r.TargetWorker = tc.to })
		if status.Code(err) == codes.OK || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("--to %s: %v (want %q)", tc.to, err, tc.want)
		}
	}
	// without --to: every candidate is listed with its reason
	_, err := e.migrateRPC(id, nil)
	if err == nil || !strings.Contains(err.Error(), "cpu: the job needs a GPU slot") || !strings.Contains(err.Error(), "gsmall") {
		t.Fatalf("%v", err)
	}
	// a worker that fits is accepted
	good := gpuCaps()
	good.Labels = map[string]string{"zone": "a"}
	gw := e.connect("ggood", good, nil)
	e.mustMigrate(id, nil)
	g1.stopMsg()
	g1.stopped(o, e.mkCkpt(o, 1, map[string]string{"s": "1"}), 1)
	g1.resultAck()
	if got := gw.offer(); got.JobId != id {
		t.Fatalf("%v", got)
	}
}

func TestMigrateOfSpecPinnedJobIsRefused(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id, _ := e.running(w1, func(s *pb.JobSpec) { ckptSpec(s); s.Requirements = &pb.Requirements{Worker: "name-w1"} })
	e.connect("w2", nil, nil)
	for _, to := range []string{"", "w2"} {
		_, err := e.migrateRPC(id, func(r *pb.MigrateRequest) { r.TargetWorker = to })
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "pinned to worker") {
			t.Errorf("--to %q: %v", to, err)
		}
	}
}

// Persistence: STOPPING and HANDOFF survive a server restart, on both stores.
func TestMigrateStateSurvivesServerRestart(t *testing.T) {
	for _, st := range []string{StoreSQLite, StoreFiles} {
		t.Run(st, func(t *testing.T) {
			e := newEnv(t, func(c *Config) { longTimers(c); c.Store = st })
			w1 := e.connect("w1", nil, nil)
			id, o := e.running(w1, ckptSpec)
			created := e.get(id).Created.AsTime()
			ref := e.mkCkpt(o, 1, map[string]string{"s": "1"})
			w1.committed(o, ref)
			eventually(t, 5*time.Second, "checkpoint", func() bool { return len(e.get(id).Checkpoints) == 1 })
			w2 := e.connect("w2", nil, nil)
			e.mustMigrate(id, func(r *pb.MigrateRequest) { r.TargetWorker = "w2" })
			w1.stopMsg()

			e.restart() // mid-migration: STOPPING
			ji := e.get(id)
			if ji.Status != pb.JobStatus_RUNNING || ji.Migration.GetState() != pb.MigrationState_MIGRATION_STOPPING || ji.Migration.TargetWorker != "w2" {
				t.Fatalf("after restart: %v %v", ji.Status, ji.Migration)
			}
			// the worker reattaches (it still runs the job): the server re-sends the stop
			w1 = e.connect("w1", nil, func(h *pb.Hello) {
				h.Running = []*pb.RunningJob{{JobId: id, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_RUNNING}}
			})
			if s := w1.stopMsg(); s.JobId != id || s.Withdraw {
				t.Fatalf("%v", s)
			}
			w1.stopAck(o, true, "", false)
			w1.stopped(o, ref, 1)
			w1.resultAck()
			ji = e.waitStatus(id, pb.JobStatus_QUEUED)
			if ji.Migration.GetState() != pb.MigrationState_MIGRATION_HANDOFF {
				t.Fatalf("%v", ji.Migration)
			}

			e.restart() // mid-migration: HANDOFF (queued, pinned, excluded)
			ji = e.get(id)
			if ji.Status != pb.JobStatus_QUEUED || ji.Migration.GetState() != pb.MigrationState_MIGRATION_HANDOFF || ji.Migration.TargetWorker != "w2" ||
				len(ji.Migration.ExcludeWorkerIds) != 1 || ji.Migration.CheckpointSeq != 1 || !ji.Created.AsTime().Equal(created) {
				t.Fatalf("handoff after restart: %v %v", ji.Status, ji.Migration)
			}
			if len(ji.AttemptHistory) != 1 || ji.AttemptHistory[0].EndReason != "migrated" {
				t.Fatalf("history after restart: %v", ji.AttemptHistory)
			}
			e.connect("w1", nil, nil).expectNothing(150 * time.Millisecond) // excluded
			w2 = e.connect("w2", nil, nil)
			o2 := w2.offer()
			if o2.JobId != id || o2.ResumeFrom.GetSeq() != 1 || o2.Attempt <= o.Attempt {
				t.Fatalf("%v", o2)
			}
			w2.run(o2)
			e.waitStatus(id, pb.JobStatus_RUNNING)
			if got := e.attemptNames(id); strings.Join(got, ",") != "name-w1:migrated,name-w2:" {
				t.Errorf("history %v", got)
			}
			if e.get(id).Migration != nil {
				t.Error("migration should be cleared after the resume")
			}
		})
	}
}

// Drain: nothing new is offered; with --migrate every migratable running job is moved, the others are listed.
func TestDrainWorkerMigratesJobs(t *testing.T) {
	e := newEnv(t, longTimers)
	caps3 := defaultCaps()
	caps3.MaxConcurrentJobs = 3
	w1 := e.connect("w1", caps3, nil)
	j1, o1 := e.running(w1, ckptSpec)
	j2, o2 := e.running(w1, ckptSpec)
	j3, _ := e.running(w1, func(s *pb.JobSpec) { s.Checkpoint = &pb.CheckpointSpec{Supported: false} })

	r, err := e.jobs.DrainWorker(context.Background(), &pb.DrainWorkerRequest{Worker: "name-w1", Migrate: true})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Draining || len(r.MigratingJobIds) != 2 || len(r.Skipped) != 1 || r.Skipped[0].JobId != j3 || !strings.Contains(r.Skipped[0].Reason, "checkpoint support") || len(r.RunningJobIds) != 3 {
		t.Fatalf("%v", r)
	}
	for i := 0; i < 2; i++ {
		if st := w1.stopMsg(); st.Reason != "drain" || (st.JobId != j1 && st.JobId != j2) {
			t.Fatalf("%v", st)
		}
	}
	ws, _ := e.jobs.Workers(context.Background(), &pb.WorkersRequest{})
	if !ws.Workers[0].Draining || !ws.Workers[0].DrainMigrate || len(ws.Workers[0].MigratingJobIds) != 2 {
		t.Fatalf("%v", ws.Workers[0])
	}
	// the drained worker is offered nothing new, also after a reconnect
	later := e.submit(nil)
	w1.expectNothing(100 * time.Millisecond)
	// stopped jobs go to the queue (no other worker yet), then to a worker that connects
	w1.stopped(o1, e.mkCkpt(o1, 1, map[string]string{"s": "1"}), 1)
	w1.stopped(o2, e.mkCkpt(o2, 1, map[string]string{"s": "2"}), 1)
	w1.resultAck()
	w1.resultAck()
	eventually(t, 5*time.Second, "both queued", func() bool {
		return e.get(j1).Status == pb.JobStatus_QUEUED && e.get(j2).Status == pb.JobStatus_QUEUED
	})
	ids := map[string]bool{}
	w2 := e.connect("w2", func() *pb.Capabilities { c := defaultCaps(); c.MaxConcurrentJobs = 3; return c }(), nil)
	for i := 0; i < 3; i++ {
		o := w2.offer()
		ids[o.JobId] = true
		if o.JobId != later && o.ResumeFrom == nil {
			t.Errorf("migrated job %s offered without its checkpoint", o.JobId)
		}
	}
	if !ids[j1] || !ids[j2] || !ids[later] {
		t.Fatalf("offers %v", ids)
	}
	// the straggler is still on w1 (left to finish)
	if e.get(j3).WorkerName != "name-w1" || e.get(j3).Status != pb.JobStatus_RUNNING {
		t.Fatal("the non-migratable job is left alone")
	}
	// undrain
	r2, err := e.jobs.DrainWorker(context.Background(), &pb.DrainWorkerRequest{Worker: "w1", Undrain: true})
	if err != nil || r2.Draining {
		t.Fatalf("%v %v", r2, err)
	}
	ws, _ = e.jobs.Workers(context.Background(), &pb.WorkersRequest{})
	for _, w := range ws.Workers {
		if w.Draining {
			t.Errorf("%s still draining", w.Name)
		}
	}
	if _, err := e.jobs.DrainWorker(context.Background(), &pb.DrainWorkerRequest{Worker: "nobody"}); status.Code(err) != codes.NotFound {
		t.Errorf("%v", err)
	}
}

// A job that was still staging when the drain started is migrated as soon as it runs.
func TestDrainPicksUpJobsThatStartLater(t *testing.T) {
	e := newEnv(t, longTimers)
	w1 := e.connect("w1", nil, nil)
	id := e.submit(ckptSpec)
	o := w1.offer()
	w1.ack(o, true, "")
	w1.phase(o, pb.JobPhase_PHASE_STAGING)
	e.waitStatus(id, pb.JobStatus_STAGING)
	r, _ := e.jobs.DrainWorker(context.Background(), &pb.DrainWorkerRequest{Worker: "w1", Migrate: true})
	if len(r.MigratingJobIds) != 0 || len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0].Reason, "migrated once it runs") {
		t.Fatalf("%v", r)
	}
	w1.phase(o, pb.JobPhase_PHASE_RUNNING)
	time.Sleep(1200 * time.Millisecond) // the server's tick re-applies the drain
	if st := w1.stopMsg(); st.JobId != id || st.Reason != "drain" {
		t.Fatalf("%v", st)
	}
}

func TestWhyNot(t *testing.T) {
	s := &Server{}
	mk := func(caps *pb.Capabilities) *worker { return &worker{id: "x", name: "x", caps: caps} }
	mkJob := func(r *pb.Requirements) *job { return &job{spec: &pb.JobSpec{Requirements: r}} }
	two := defaultCaps()
	two.CpuSlots = 2
	for _, tc := range []struct {
		name string
		j    *job
		w    *worker
		want string
	}{
		{"ok", mkJob(nil), mk(defaultCaps()), ""},
		{"gpu", mkJob(&pb.Requirements{Gpu: true}), mk(defaultCaps()), "GPU slot"},
		{"cpu slots", mkJob(&pb.Requirements{CpuSlots: 4}), mk(two), "4 cpu slots and this worker has 2"},
		{"gpu memory", mkJob(&pb.Requirements{Gpu: true, MinGpuBufferBytes: 2 << 30}), mk(gpuCaps()), "buffer size"},
		{"label", mkJob(&pb.Requirements{Labels: map[string]string{"a": "b"}}), mk(defaultCaps()), "label a=b"},
		{"abi", mkJob(&pb.Requirements{MinAbiVersion: 9}), mk(defaultCaps()), "ABI 9"},
	} {
		got := s.whyNot(tc.j, tc.w)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q want %q", tc.name, got, tc.want)
		}
	}
}
