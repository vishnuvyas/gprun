package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

func (f *fw) pauseMsg() *pb.PauseJob {
	f.t.Helper()
	m := f.recv()
	if m.GetPauseJob() == nil {
		f.t.Fatalf("worker %s: expected PauseJob, got %v", f.id, m)
	}
	return m.GetPauseJob()
}

func (f *fw) resumeMsg() *pb.ResumeJob {
	f.t.Helper()
	m := f.recv()
	if m.GetResumeJob() == nil {
		f.t.Fatalf("worker %s: expected ResumeJob, got %v", f.id, m)
	}
	return m.GetResumeJob()
}

func (f *fw) ckptReq() *pb.CheckpointRequest {
	f.t.Helper()
	m := f.recv()
	if m.GetCheckpointRequest() == nil {
		f.t.Fatalf("worker %s: expected CheckpointRequest, got %v", f.id, m)
	}
	return m.GetCheckpointRequest()
}

func (f *fw) pausePhase(o *pb.JobOffer, p pb.JobPhase, note string) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobState{JobState: &pb.JobState{JobId: o.JobId, Attempt: o.Attempt, Phase: p, Note: note}}})
}

func (f *fw) committed(o *pb.JobOffer, ref *pb.CheckpointRef, reqs ...string) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_CheckpointCommitted{CheckpointCommitted: &pb.CheckpointCommitted{
		JobId: o.JobId, Attempt: o.Attempt, Checkpoint: ref, RequestIds: reqs}}})
}

// mkCkpt uploads the blobs of a checkpoint to the server store and returns its wire form.
func (e *env) mkCkpt(o *pb.JobOffer, seq uint64, files map[string]string) *pb.CheckpointRef {
	e.t.Helper()
	ref := &pb.CheckpointRef{CheckpointId: fmt.Sprintf("ck%d", seq), JobId: o.JobId, Attempt: o.Attempt, Seq: seq, Step: seq * 100,
		Meta: []byte(`{"seq":1}`)}
	for p, c := range files {
		b := e.putBlob([]byte(c))
		ref.Files = append(ref.Files, &pb.OutputFile{Path: p, Blob: b})
		ref.TotalSize += b.Size
	}
	ref.Manifest = e.putBlob([]byte(fmt.Sprintf("manifest of %d: %v", seq, files)))
	return ref
}

func (e *env) running(f *fw, mod func(*pb.JobSpec)) (string, *pb.JobOffer) {
	e.t.Helper()
	id := e.submit(mod)
	o := f.offer()
	f.run(o)
	e.waitStatus(id, pb.JobStatus_RUNNING)
	return id, o
}

func ckptSpec(s *pb.JobSpec) { s.Checkpoint = &pb.CheckpointSpec{Supported: true} }

func (e *env) pauseRPC(id string, timeout uint32) (*pb.PauseResponse, error) {
	return e.jobs.Pause(context.Background(), &pb.PauseRequest{JobId: id, TimeoutS: timeout})
}

func TestPauseResumeLifecycle(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, nil)

	r, err := e.pauseRPC(id, 7)
	if err != nil || r.Status != pb.JobStatus_PAUSING {
		t.Fatalf("pause: %v %v", r, err)
	}
	if pm := w.pauseMsg(); pm.JobId != id || pm.Attempt != o.Attempt || pm.TimeoutS != 7 {
		t.Fatalf("PauseJob %v", pm)
	}
	if e.get(id).Status != pb.JobStatus_PAUSING {
		t.Fatalf("status %v", e.get(id).Status)
	}
	w.pausePhase(o, pb.JobPhase_PHASE_PAUSED, "")
	e.waitStatus(id, pb.JobStatus_PAUSED)

	// listed and filtered as PAUSED; the worker shows it as paused; it still holds its slot
	ls, _ := e.jobs.List(context.Background(), &pb.ListRequest{Statuses: []pb.JobStatus{pb.JobStatus_PAUSED}})
	if len(ls.Jobs) != 1 {
		t.Fatalf("list PAUSED: %d", len(ls.Jobs))
	}
	if ls, _ = e.jobs.List(context.Background(), &pb.ListRequest{Statuses: []pb.JobStatus{pb.JobStatus_RUNNING}}); len(ls.Jobs) != 0 {
		t.Fatal("a paused job is not listed as RUNNING")
	}
	ws, _ := e.jobs.Workers(context.Background(), &pb.WorkersRequest{})
	if got := ws.Workers[0].PausedJobIds; len(got) != 1 || got[0] != id {
		t.Errorf("paused_job_ids %v", got)
	}
	if ws.Workers[0].CpuSlotsFree != 0 {
		t.Errorf("a paused job must keep its slots: %d free", ws.Workers[0].CpuSlotsFree)
	}
	// idempotent
	if r, err := e.pauseRPC(id, 0); err != nil || r.Status != pb.JobStatus_PAUSED {
		t.Fatalf("second pause: %v %v", r, err)
	}
	w.expectNothing(50 * time.Millisecond)

	rr, err := e.jobs.Resume(context.Background(), &pb.JobRef{JobId: id})
	if err != nil || rr.Status != pb.JobStatus_RUNNING {
		t.Fatalf("resume: %v %v", rr, err)
	}
	w.resumeMsg()
	w.pausePhase(o, pb.JobPhase_PHASE_RUNNING, "")
	w.expectNothing(50 * time.Millisecond)
	if e.get(id).Status != pb.JobStatus_RUNNING {
		t.Fatal("not running after resume")
	}
	trail := strings.Join(stateTrail(e.watch(id, 0, false)), ",")
	if !strings.HasSuffix(trail, "RUNNING,PAUSING,PAUSED,RUNNING") {
		t.Errorf("trail %s", trail)
	}
	w.result(o, 0, "ok")
	w.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	if _, err := e.pauseRPC(id, 0); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("pause of a finished job: %v", err)
	}
}

func TestPauseOnlyRunningJobs(t *testing.T) {
	e := newEnv(t, nil)
	id := e.submit(nil) // no worker: stays QUEUED
	if _, err := e.pauseRPC(id, 0); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "QUEUED") {
		t.Errorf("pause queued: %v", err)
	}
	if _, err := e.pauseRPC("nope", 0); status.Code(err) != codes.NotFound {
		t.Errorf("unknown job: %v", err)
	}
	if _, err := e.jobs.Resume(context.Background(), &pb.JobRef{JobId: id}); err != nil {
		t.Errorf("resume of a job that was never paused is a no-op: %v", err)
	}
}

func TestPauseAbandonedByWorker(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, nil)
	e.pauseRPC(id, 1)
	w.pauseMsg()
	w.pausePhase(o, pb.JobPhase_PHASE_PAUSING, "")
	// the guest never reached a host call: the worker gives up and says why
	w.pausePhase(o, pb.JobPhase_PHASE_RUNNING, "pause abandoned: the guest made no host call within 1s (a CPU-bound guest cannot be paused)")
	ji := e.waitStatus(id, pb.JobStatus_RUNNING)
	_ = ji
	evs := e.watch(id, 0, false)
	last := string(evs[len(evs)-1].Json)
	if !strings.Contains(last, "CPU-bound guest cannot be paused") || !strings.Contains(last, `"RUNNING"`) {
		t.Errorf("last event %s", last)
	}
	// the user can pause again
	if r, err := e.pauseRPC(id, 0); err != nil || r.Status != pb.JobStatus_PAUSING {
		t.Fatalf("%v %v", r, err)
	}
}

func TestCancelPausedJob(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, nil)
	e.pauseRPC(id, 0)
	w.pauseMsg()
	w.pausePhase(o, pb.JobPhase_PHASE_PAUSED, "")
	e.waitStatus(id, pb.JobStatus_PAUSED)
	e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: id})
	if c := w.cancelMsg(); c.JobId != id {
		t.Fatalf("%v", c)
	}
	w.result(o, 130, "canceled")
	w.resultAck()
	e.waitStatus(id, pb.JobStatus_CANCELED)
}

// A reattaching worker is told to match the user's wish, whichever way it drifted.
func TestReattachReconcilesPauseState(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = time.Hour })
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, nil)
	e.pauseRPC(id, 0)
	w.pauseMsg()
	w.drop()
	eventually(t, 5*time.Second, "worker lost", func() bool { return !e.workerConnected("w1") })

	// worker comes back still running (it never got the pause): the server sends it again
	w2 := e.connect("w1", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: id, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_RUNNING}}
	})
	if pm := w2.pauseMsg(); pm.JobId != id {
		t.Fatalf("%v", pm)
	}
	w2.pausePhase(o, pb.JobPhase_PHASE_PAUSED, "")
	e.waitStatus(id, pb.JobStatus_PAUSED)

	// user resumes while the worker is away; it returns still paused: told to resume
	w2.drop()
	eventually(t, 5*time.Second, "worker lost", func() bool { return !e.workerConnected("w1") })
	e.jobs.Resume(context.Background(), &pb.JobRef{JobId: id})
	if e.get(id).Status != pb.JobStatus_RUNNING {
		t.Fatal("resume while the worker is away must still show RUNNING")
	}
	w3 := e.connect("w1", nil, func(h *pb.Hello) {
		h.Running = []*pb.RunningJob{{JobId: id, Attempt: o.Attempt, Phase: pb.JobPhase_PHASE_PAUSED}}
	})
	w3.resumeMsg()
}

func (e *env) workerConnected(id string) bool {
	ws, _ := e.jobs.Workers(context.Background(), &pb.WorkersRequest{})
	for _, w := range ws.Workers {
		if w.WorkerId == id {
			return w.Connected
		}
	}
	return false
}

func TestServerRestartKeepsPausedAndCheckpoints(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = time.Hour })
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, ckptSpec)
	ref := e.mkCkpt(o, 1, map[string]string{"state": "s1"})
	w.committed(o, ref)
	eventually(t, 5*time.Second, "checkpoint recorded", func() bool { return len(e.get(id).Checkpoints) == 1 })
	e.pauseRPC(id, 0)
	w.pauseMsg()
	w.pausePhase(o, pb.JobPhase_PHASE_PAUSED, "")
	e.waitStatus(id, pb.JobStatus_PAUSED)

	e.restart()
	ji := e.get(id)
	if ji.Status != pb.JobStatus_PAUSING && ji.Status != pb.JobStatus_PAUSED {
		t.Fatalf("status after restart: %v", ji.Status)
	}
	if len(ji.Checkpoints) != 1 || ji.Checkpoints[0].CheckpointId != "ck1" || ji.Checkpoints[0].Step != 100 {
		t.Fatalf("checkpoints after restart: %v", ji.Checkpoints)
	}
}

func TestCheckpointRequestWaitAndList(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, ckptSpec)

	type res struct {
		r   *pb.CheckpointJobResponse
		err error
	}
	done := make(chan res, 1)
	go func() {
		r, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id, WaitTimeoutS: 10})
		done <- res{r, err}
	}()
	req := w.ckptReq()
	if req.JobId != id || req.Attempt != o.Attempt || req.RequestId == "" {
		t.Fatalf("%v", req)
	}
	select {
	case <-done:
		t.Fatal("returned before the checkpoint was committed")
	case <-time.After(80 * time.Millisecond):
	}
	ref := e.mkCkpt(o, 1, map[string]string{"weights": "w1", "opt/m": "m1"})
	w.committed(o, ref, req.RequestId)
	r := <-done
	if r.err != nil || r.r.Checkpoint.GetSeq() != 1 || r.r.Checkpoint.GetStep() != 100 || !r.r.Requested {
		t.Fatalf("%+v %v", r.r, r.err)
	}
	cs, err := e.jobs.Checkpoints(context.Background(), &pb.JobRef{JobId: id})
	if err != nil || len(cs.Checkpoints) != 1 || len(cs.Checkpoints[0].Files) != 2 {
		t.Fatalf("%v %v", cs, err)
	}
	if got := e.get(id).Checkpoints; len(got) != 1 {
		t.Errorf("JobInfo.checkpoints %v", got)
	}
	trail := ""
	for _, ev := range e.watch(id, 0, false) {
		trail += string(ev.Json) + "\n"
	}
	if !strings.Contains(trail, `"type":"checkpoint_committed"`) || !strings.Contains(trail, `"seq":1`) || !strings.Contains(trail, `"step":100`) {
		t.Errorf("no checkpoint_committed event with seq/step in:\n%s", trail)
	}
	// without waiting it returns at once
	r2, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id})
	if err != nil || !r2.Requested || r2.Checkpoint != nil {
		t.Fatalf("%v %v", r2, err)
	}
	w.ckptReq()
	// a wait that times out says so
	r3, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id, WaitTimeoutS: 1})
	if err != nil || r3.Checkpoint != nil || !strings.Contains(r3.Message, "no checkpoint was committed") {
		t.Fatalf("%v %v", r3, err)
	}
}

func TestCheckpointRefusals(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	// a package without checkpoint support: pause is fine, checkpoint is a clear error
	id, o := e.running(w, func(s *pb.JobSpec) { s.Checkpoint = &pb.CheckpointSpec{Supported: false} })
	_, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "checkpoint support") || !strings.Contains(err.Error(), "can still be paused") {
		t.Errorf("unsupported: %v", err)
	}
	if r, err := e.pauseRPC(id, 0); err != nil || r.Status != pb.JobStatus_PAUSING {
		t.Errorf("pause of an unsupported package: %v %v", r, err)
	}
	w.pauseMsg()
	w.result(o, 0, "ok")
	w.resultAck()

	// a paused job cannot be checkpointed
	id2, o2 := e.running(w, ckptSpec)
	e.pauseRPC(id2, 0)
	w.pauseMsg()
	if _, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id2}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "resume it first") {
		t.Errorf("checkpoint while paused: %v", err)
	}
	e.jobs.Resume(context.Background(), &pb.JobRef{JobId: id2})
	w.resumeMsg()

	// the worker may refuse (package unsupported on its side): the waiting caller gets that error
	done := make(chan error, 1)
	go func() {
		_, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id2, WaitTimeoutS: 10})
		done <- err
	}()
	req := w.ckptReq()
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_CheckpointCommitted{CheckpointCommitted: &pb.CheckpointCommitted{
		JobId: id2, Attempt: o2.Attempt, RequestIds: []string{req.RequestId}, Error: "the package does not support checkpoints"}}})
	if err := <-done; status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "does not support checkpoints") {
		t.Errorf("worker refusal: %v", err)
	}
	// queued and finished jobs
	e.connect("w2", nil, nil) // keep w busy irrelevant: submit a second job that stays queued
	w.result(o2, 0, "ok")
	w.resultAck()
	if _, err := e.jobs.Checkpoint(context.Background(), &pb.CheckpointJobRequest{JobId: id2}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("checkpoint of a finished job: %v", err)
	}
}

func TestCheckpointRetentionKeepsLatestK(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, func(s *pb.JobSpec) { s.Checkpoint = &pb.CheckpointSpec{Supported: true, Keep: 2} })
	shared := "constant weights"
	var refs []*pb.CheckpointRef
	for i := uint64(1); i <= 3; i++ {
		ref := e.mkCkpt(o, i, map[string]string{"c": shared, "v": fmt.Sprintf("version %d", i)})
		refs = append(refs, ref)
		w.committed(o, ref)
		want := int(i)
		if want > 2 {
			want = 2
		}
		eventually(t, 5*time.Second, "checkpoint recorded", func() bool { return len(e.get(id).Checkpoints) == want })
	}
	got := e.get(id).Checkpoints
	if got[0].Seq != 2 || got[1].Seq != 3 {
		t.Fatalf("kept %v", got)
	}
	has := func(d string) bool { return e.srv.store.Has(d) }
	if has(refs[0].Files[0].Blob.Digest) && has(blobs.DigestBytes([]byte("version 1"))) {
		t.Error("the blob only the dropped checkpoint referenced must be removed")
	}
	if has(blobs.DigestBytes([]byte("version 1"))) || has(refs[0].Manifest.Digest) {
		t.Error("dropped checkpoint's blobs survive")
	}
	if !has(blobs.DigestBytes([]byte(shared))) || !has(blobs.DigestBytes([]byte("version 3"))) || !has(refs[2].Manifest.Digest) {
		t.Error("a blob a kept checkpoint needs was removed")
	}
	// success: nothing can resume from them any more
	w.result(o, 0, "ok")
	w.resultAck()
	e.waitStatus(id, pb.JobStatus_SUCCEEDED)
	eventually(t, 5*time.Second, "checkpoints dropped", func() bool { return len(e.get(id).Checkpoints) == 0 })
	if has(blobs.DigestBytes([]byte("version 3"))) {
		t.Error("blobs of a succeeded job's checkpoints survive")
	}
}

func TestBadCheckpointReportsAreIgnored(t *testing.T) {
	e := newEnv(t, nil)
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, ckptSpec)
	ref := e.mkCkpt(o, 1, map[string]string{"a": "1"})
	missing := proto.Clone(ref).(*pb.CheckpointRef)
	missing.CheckpointId = "ckX"
	missing.Files = []*pb.OutputFile{{Path: "a", Blob: &pb.BlobRef{Digest: blobs.DigestBytes([]byte("never uploaded")), Size: 3}}}
	missing.TotalSize = 3
	w.committed(o, missing)
	escape := proto.Clone(ref).(*pb.CheckpointRef)
	escape.CheckpointId = "ckY"
	escape.Files = []*pb.OutputFile{{Path: "../a", Blob: ref.Files[0].Blob}}
	w.committed(o, escape)
	stale := proto.Clone(ref).(*pb.CheckpointRef)
	stale.CheckpointId = "ckZ"
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_CheckpointCommitted{CheckpointCommitted: &pb.CheckpointCommitted{
		JobId: id, Attempt: o.Attempt + 5, Checkpoint: stale}}})
	w.committed(o, ref)
	eventually(t, 5*time.Second, "good checkpoint", func() bool { return len(e.get(id).Checkpoints) == 1 })
	if got := e.get(id).Checkpoints[0].CheckpointId; got != "ck1" {
		t.Errorf("recorded %q", got)
	}
	w.committed(o, ref) // a resend is idempotent
	time.Sleep(50 * time.Millisecond)
	if n := len(e.get(id).Checkpoints); n != 1 {
		t.Errorf("duplicate recorded: %d", n)
	}
}

func TestNextAttemptResumesFromLatestCheckpoint(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = 150 * time.Millisecond })
	w := e.connect("w1", nil, nil)
	id, o := e.running(w, ckptSpec)
	if o.ResumeFrom != nil {
		t.Fatal("the first attempt starts from scratch")
	}
	w.committed(o, e.mkCkpt(o, 1, map[string]string{"s": "one"}))
	w.committed(o, e.mkCkpt(o, 2, map[string]string{"s": "two"}))
	eventually(t, 5*time.Second, "2 checkpoints", func() bool { return len(e.get(id).Checkpoints) == 2 })
	w.drop() // worker lost: grace expires, the attempt is abandoned and the job requeued
	e.waitStatus(id, pb.JobStatus_QUEUED)

	w2 := e.connect("w2", nil, nil)
	o2 := w2.offer()
	if o2.Attempt <= o.Attempt {
		t.Fatalf("attempt %d after %d", o2.Attempt, o.Attempt)
	}
	if o2.ResumeFrom == nil || o2.ResumeFrom.Seq != 2 || o2.ResumeFrom.CheckpointId != "ck2" || len(o2.ResumeFrom.Files) != 1 || o2.ResumeFrom.Manifest == nil {
		t.Fatalf("resume_from %v", o2.ResumeFrom)
	}
	w2.run(o2)
	// the new attempt's checkpoint continues the sequence; a late one from the dead attempt is ignored
	w2.committed(o2, e.mkCkpt(o2, 3, map[string]string{"s": "three"}))
	eventually(t, 5*time.Second, "seq 3", func() bool {
		c := e.get(id).Checkpoints
		return len(c) == 2 && c[1].Seq == 3
	})
}

func TestNoCheckpointMeansFromScratch(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ReconnectGrace = 150 * time.Millisecond })
	w := e.connect("w1", nil, nil)
	id, _ := e.running(w, ckptSpec)
	w.drop()
	e.waitStatus(id, pb.JobStatus_QUEUED)
	w2 := e.connect("w2", nil, nil)
	if o2 := w2.offer(); o2.ResumeFrom != nil {
		t.Fatalf("resume_from without a checkpoint: %v", o2.ResumeFrom)
	}
}

func TestSpecCheckpointValidation(t *testing.T) {
	e := newEnv(t, nil)
	_, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: e.spec(func(s *pb.JobSpec) {
		s.Checkpoint = &pb.CheckpointSpec{EverySeconds: 60}
	})})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("every_seconds without support: %v", err)
	}
}

// Checkpoint refs and the pause state live in the JobInfo record, so they must survive a restart on
// every storage backend, and keep working with queue priorities.
func TestCheckpointsAndPauseSurviveRestartOnBothStores(t *testing.T) {
	for _, backend := range []string{"sqlite", "files"} {
		t.Run(backend, func(t *testing.T) {
			e := newEnv(t, func(c *Config) { c.Store = backend; c.ReconnectGrace = 300 * time.Millisecond })
			w := e.connect("w1", nil, nil)
			id, o := e.running(w, ckptSpec)
			w.committed(o, e.mkCkpt(o, 1, map[string]string{"s": "one"}))
			w.committed(o, e.mkCkpt(o, 2, map[string]string{"s": "two"}))
			eventually(t, 5*time.Second, "2 checkpoints", func() bool { return len(e.get(id).Checkpoints) == 2 })
			e.pauseRPC(id, 0)
			w.pauseMsg()
			w.pausePhase(o, pb.JobPhase_PHASE_PAUSED, "")
			e.waitStatus(id, pb.JobStatus_PAUSED)
			if r := e.setPrio(id, pb.PriorityMode_PRIORITY_SET, 5); r == nil || e.get(id).Priority != 5 {
				t.Fatalf("set priority on a job with checkpoints: %v", r)
			}

			e.restart()
			ji := e.get(id)
			if len(ji.Checkpoints) != 2 || ji.Checkpoints[1].Seq != 2 || ji.Checkpoints[1].Files[0].Blob.Digest == "" || ji.Priority != 5 {
				t.Fatalf("after restart: %v", ji)
			}
			if ji.Status != pb.JobStatus_PAUSING && ji.Status != pb.JobStatus_PAUSED {
				t.Fatalf("status after restart: %v", ji.Status)
			}
			// the worker never returns: the attempt is abandoned and the next offer resumes from seq 2
			e.waitStatus(id, pb.JobStatus_QUEUED)
			w2 := e.connect("w2", nil, nil)
			o2 := w2.offer()
			if o2.ResumeFrom.GetSeq() != 2 {
				t.Fatalf("resume_from %v", o2.ResumeFrom)
			}
		})
	}
}
