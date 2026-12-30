package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/ckpt"
	"gpurun/internal/ctl"
	"gpurun/internal/pb"
)

// Worker side of pause, resume and checkpoints (DIST.md section 14).

const (
	ckptUploadWait = 30 * time.Second // how long a finished job waits for its last checkpoint upload
	// defaultStopUploadWait is how long a job that was stopped for migration waits for its final
	// checkpoint to reach the server: unlike a periodic checkpoint it is the only copy of the job's
	// progress, so it gets far longer (Config.StopUploadWait).
	defaultStopUploadWait = 10 * time.Minute
)

// ckptState is a job's checkpoint bookkeeping.
type ckptState struct {
	mu        sync.Mutex
	supported bool     // the package declares checkpoint.supported (known once the package is loaded)
	reqs      []string // CheckpointRequest ids waiting for the next commit
	protect   []string // digests of checkpoints taken by this job: kept in the cache until it ends
	lastSeq   uint64
	note      string // why the last pause was abandoned (reported with the RUNNING state)
	reported  pb.JobPhase
	committed chan struct{} // signalled (non-blocking) after every commit: resets the periodic timer
	up        *ckptUploader
}

func newCkptState() *ckptState { return &ckptState{committed: make(chan struct{}, 1)} }

func (c *ckptState) addRequest(id string) {
	c.mu.Lock()
	c.reqs = append(c.reqs, id)
	c.mu.Unlock()
}

func (c *ckptState) takeRequests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.reqs
	c.reqs = nil
	return r
}

// committedSeq is the highest checkpoint seq the guest committed in this attempt.
func (c *ckptState) committedSeq() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastSeq
}

func (c *ckptState) isSupported() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.supported
}

// protected returns the digests the job's own checkpoints and its resume checkpoint need.
func (j *job) protected() []string {
	j.ck.mu.Lock()
	defer j.ck.mu.Unlock()
	return append([]string(nil), j.ck.protect...)
}

func (j *job) protect(ds ...string) {
	j.ck.mu.Lock()
	j.ck.protect = append(j.ck.protect, ds...)
	j.ck.mu.Unlock()
}

// reportPause tells the server the job's pause state, derived from the Control's current state
// (never from the event that triggered the call, so racing events cannot reorder what is reported).
func (w *worker) reportPause(j *job) {
	ph := j.ph.Load()
	switch pb.JobPhase(ph) {
	case pb.JobPhase_PHASE_RUNNING, pb.JobPhase_PHASE_PAUSING, pb.JobPhase_PHASE_PAUSED:
	default:
		return // staging or uploading: the pause state is not reported there
	}
	j.ck.mu.Lock()
	defer j.ck.mu.Unlock()
	want := pb.JobPhase_PHASE_RUNNING
	switch j.ctl.State() {
	case ctl.Pausing:
		want = pb.JobPhase_PHASE_PAUSING
	case ctl.Paused:
		want = pb.JobPhase_PHASE_PAUSED
	}
	if want == j.phase() {
		return
	}
	note := ""
	if want == pb.JobPhase_PHASE_RUNNING {
		note, j.ck.note = j.ck.note, ""
	}
	w.sendStateNote(j, want, note)
}

func (w *worker) sendStateNote(j *job, ph pb.JobPhase, note string) {
	j.ph.Store(int32(ph))
	if s := w.currentSession(); s != nil {
		fc, fg := w.slots.Free()
		s.trySend(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobState{JobState: &pb.JobState{
			JobId: j.key.id, Attempt: j.key.attempt, Phase: ph, Note: note,
			Slots: j.assignment(), FreeCpuSlots: uint32(fc), FreeGpuSlots: uint32(fg),
		}}})
	}
}

func (w *worker) jobFor(id string, attempt uint32) *job {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.jobs[jobKey{id, attempt}]
}

func (w *worker) onPause(m *pb.PauseJob) {
	j := w.jobFor(m.GetJobId(), m.GetAttempt())
	if j == nil {
		w.log.Info("pause for a job we are not running", "job", m.GetJobId(), "attempt", m.GetAttempt())
		return
	}
	w.log.Info("pausing job", "job", j.key.String(), "timeout_s", m.GetTimeoutS())
	j.ctl.Pause()
	if t := time.Duration(m.GetTimeoutS()) * time.Second; t > 0 {
		go func() {
			if j.ctl.WaitState(j.ctx, ctl.Paused, t) || j.ctl.State() != ctl.Pausing {
				return
			}
			// The guest never reached a host call: it is CPU-bound and cannot be paused. Say so and let it run.
			j.ck.mu.Lock()
			j.ck.note = fmt.Sprintf("pause abandoned: the guest made no host call within %s (a CPU-bound guest cannot be paused)", t)
			j.ck.mu.Unlock()
			j.recP.Load().Emit("pause_failed", map[string]any{"timeout_s": t.Seconds()}) // before the state report
			j.ctl.Resume()
		}()
	}
}

func (w *worker) onResume(m *pb.ResumeJob) {
	j := w.jobFor(m.GetJobId(), m.GetAttempt())
	if j == nil {
		return
	}
	w.log.Info("resuming job", "job", j.key.String())
	j.ctl.Resume()
}

func (w *worker) onCheckpointRequest(s *session, m *pb.CheckpointRequest) {
	j := w.jobFor(m.GetJobId(), m.GetAttempt())
	if j == nil {
		return
	}
	fail := func(msg string) {
		s.trySend(&pb.WorkerMessage{Msg: &pb.WorkerMessage_CheckpointCommitted{CheckpointCommitted: &pb.CheckpointCommitted{
			JobId: j.key.id, Attempt: j.key.attempt, RequestIds: []string{m.GetRequestId()}, Error: msg}}})
	}
	switch {
	case j.phase() == pb.JobPhase_PHASE_STAGING:
		fail("the job is still staging; request a checkpoint once it runs")
	case !j.ck.isSupported():
		fail("the package does not support checkpoints (manifest checkpoint.supported is not set): it can be paused but not checkpointed")
	default:
		j.ck.addRequest(m.GetRequestId())
		j.ctl.RequestCheckpoint()
	}
}

// ---------- the committer wired into a run ----------

// ckptSetup prepares the checkpoint machinery of a run whose package supports it: the committer
// (with the guest's /ckpt dir), the uploader, and the periodic requester. It returns the stop
// function to call once the guest has ended.
func (w *worker) ckptSetup(j *job, ckptDir string, maxBytes uint64, rec interface {
	Emit(string, map[string]any)
}, minInterval time.Duration) (stop func(wait time.Duration)) {
	mdir := filepath.Join(w.workDir, "ckpt", fmt.Sprintf("%s-%d", j.key.id, j.key.attempt))
	cm := &ckpt.Committer{
		Dir: ckptDir, Store: w.store, ManifestDir: mdir, JobID: j.key.id, Attempt: j.key.attempt,
		MaxBytes: maxBytes, Keep: 2,
		Emit: func(t string, f map[string]any) { rec.Emit(t, f) },
	}
	if j.resume != nil {
		cm.SetSeq(j.resume.Seq)
	}
	up := newCkptUploader(w, j)
	j.ck.up = up
	cm.OnCommit = func(m *ckpt.Manifest, mb *pb.BlobRef) {
		ref := m.Ref(mb)
		j.ck.mu.Lock()
		j.ck.lastSeq = ref.Seq
		j.ck.mu.Unlock()
		j.protect(ckpt.AllDigests(ref)...)
		up.enqueue(ref, j.ck.takeRequests())
		select {
		case j.ck.committed <- struct{}{}:
		default:
		}
	}
	j.ctl.SetCommitter(func(ctx context.Context, step uint64, meta []byte) (uint64, error) {
		// The cache GC takes the write lock with TryLock: holding the read lock keeps it from
		// evicting the blobs between Put and protect().
		w.stageMu.RLock()
		defer w.stageMu.RUnlock()
		return cm.Commit(ctx, step, meta)
	})

	every := time.Duration(j.spec.GetCheckpoint().GetEverySeconds()) * time.Second
	if every > 0 && every < minInterval {
		every = minInterval
	}
	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	if every > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTimer(every)
			defer t.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-j.ck.committed:
					if !t.Stop() {
						select {
						case <-t.C:
						default:
						}
					}
					t.Reset(every)
				case <-t.C:
					j.ctl.RequestCheckpoint() // the guest honors it at its next safe point
					t.Reset(every)
				}
			}
		}()
	}
	return func(wait time.Duration) {
		close(stopCh)
		wg.Wait()
		up.finish(wait)
		os.RemoveAll(mdir)
	}
}

// ---------- uploading ----------

// ckptUploader sends committed checkpoints to the server, one at a time, newest wins: a checkpoint
// superseded before its upload started is skipped (it stays in the local store until the job ends).
type ckptUploader struct {
	w *worker
	j *job

	mu      sync.Mutex
	cond    *sync.Cond
	pending *pendingCkpt
	busy    bool
	lastOK  *pb.CheckpointRef // the newest checkpoint whose blobs are all on the server and whose report was queued
	closed  bool
	done    chan struct{}
}

type pendingCkpt struct {
	ref  *pb.CheckpointRef
	reqs []string
}

func newCkptUploader(w *worker, j *job) *ckptUploader {
	u := &ckptUploader{w: w, j: j, done: make(chan struct{})}
	u.cond = sync.NewCond(&u.mu)
	go u.loop()
	return u
}

func (u *ckptUploader) enqueue(ref *pb.CheckpointRef, reqs []string) {
	u.mu.Lock()
	if u.pending != nil {
		reqs = append(u.pending.reqs, reqs...) // the older one is skipped; this one satisfies its requests too
	}
	u.pending = &pendingCkpt{ref: ref, reqs: reqs}
	u.cond.Signal()
	u.mu.Unlock()
}

// finish waits (up to d) for the queued and in-flight uploads, then stops the loop.
func (u *ckptUploader) finish(d time.Duration) {
	deadline := time.Now().Add(d)
	for {
		u.mu.Lock()
		idle := u.pending == nil && !u.busy
		u.mu.Unlock()
		if idle || time.Now().After(deadline) || u.w.bg.Err() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	u.mu.Lock()
	u.closed = true
	u.cond.Broadcast()
	u.mu.Unlock()
	<-u.done
}

func (u *ckptUploader) loop() {
	defer close(u.done)
	for {
		u.mu.Lock()
		for u.pending == nil && !u.closed {
			u.cond.Wait()
		}
		if u.closed && u.pending == nil || u.w.bg.Err() != nil {
			u.mu.Unlock()
			return
		}
		it := u.pending
		u.pending = nil
		u.busy = true
		u.mu.Unlock()

		u.upload(it)

		u.mu.Lock()
		u.busy = false
		u.mu.Unlock()
	}
}

func (u *ckptUploader) upload(it *pendingCkpt) {
	w, j := u.w, u.j
	start := time.Now()
	backoff := 500 * time.Millisecond
	for {
		err := blobs.UploadMissing(w.bg, w.blobsC, w.store, ckpt.AllDigests(it.ref), downloadParallel)
		if err == nil {
			break
		}
		if w.bg.Err() != nil {
			return
		}
		u.mu.Lock()
		closed := u.closed
		u.mu.Unlock()
		if closed {
			return // the job's final upload window is over
		}
		w.log.Warn("uploading checkpoint", "job", j.key.String(), "seq", it.ref.Seq, "err", err, "retry_in", backoff)
		if !sleepCtx(w.bg, jitter(backoff)) {
			return
		}
		if backoff *= 2; backoff > 15*time.Second {
			backoff = 15 * time.Second
		}
	}
	msg := &pb.WorkerMessage{Msg: &pb.WorkerMessage_CheckpointCommitted{CheckpointCommitted: &pb.CheckpointCommitted{
		JobId: j.key.id, Attempt: j.key.attempt, Checkpoint: it.ref, RequestIds: it.reqs}}}
	var dead *session
	for {
		s, err := w.waitSession(w.bg, dead)
		if err != nil {
			return
		}
		if s.send(w.bg, msg) == nil {
			u.mu.Lock()
			if u.lastOK == nil || it.ref.Seq > u.lastOK.Seq {
				u.lastOK = it.ref
			}
			u.mu.Unlock()
			w.log.Info("checkpoint uploaded", "job", j.key.String(), "seq", it.ref.Seq, "step", it.ref.Step,
				"bytes", it.ref.TotalSize, "seconds", time.Since(start).Seconds())
			return
		}
		dead = s
	}
}

// finalCheckpoint is what a stopped attempt reports: the newest checkpoint that is fully uploaded
// (nil if none) and the highest seq the guest committed (more than the first means an upload is missing).
func (j *job) finalCheckpoint() (*pb.CheckpointRef, uint64) {
	seq := j.ck.committedSeq()
	up := j.ck.up
	if up == nil {
		return nil, seq
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	return up.lastOK, seq
}

// ---------- stop for migration ----------

// onStopJob raises (or withdraws) STOP_REQUESTED for the attempt: the guest finishes its step,
// commits a checkpoint and exits 75, which the worker reports as result reason "stopped".
func (w *worker) onStopJob(s *session, m *pb.StopJob) {
	j := w.jobFor(m.GetJobId(), m.GetAttempt())
	ack := func(ok bool, why string) {
		s.trySend(&pb.WorkerMessage{Msg: &pb.WorkerMessage_StopAck{StopAck: &pb.StopAck{
			JobId: m.GetJobId(), Attempt: m.GetAttempt(), Accepted: ok, Reason: why, Withdraw: m.GetWithdraw()}}})
	}
	if j == nil {
		w.log.Info("stop for a job we are not running", "job", m.GetJobId(), "attempt", m.GetAttempt())
		ack(false, "the job is not running on this worker")
		return
	}
	if m.GetWithdraw() {
		cleared := j.ctl.ClearStop()
		w.log.Info("stop request withdrawn", "job", j.key.String(), "was_set", cleared)
		j.recP.Load().Emit("stop_withdrawn", map[string]any{"reason": m.GetReason()})
		ack(true, "")
		return
	}
	switch {
	case j.ctl.StopRequested():
		ack(true, "") // idempotent: already asked (the server re-sends after a reconnect or restart)
	case j.phase() == pb.JobPhase_PHASE_STAGING:
		ack(false, "the job is still staging")
	case j.phase() == pb.JobPhase_PHASE_UPLOADING:
		ack(false, "the guest already ended")
	case !j.ck.isSupported():
		ack(false, "the package does not support checkpoints (manifest checkpoint.supported is not set)")
	default:
		w.log.Info("stopping job for migration", "job", j.key.String(), "reason", m.GetReason())
		j.ctl.Resume() // a paused guest is blocked at a host call and would never see the flag
		j.ctl.RequestStop()
		j.recP.Load().Emit("stop_requested", map[string]any{"reason": m.GetReason()})
		ack(true, "")
	}
}

// stopForShutdown asks every checkpoint-capable running job to stop (checkpoint and exit 75) instead
// of cancelling it; it returns the jobs it asked.
func (w *worker) stopForShutdown(jobs []*job) (asked []*job) {
	for _, j := range jobs {
		if j.phase() == pb.JobPhase_PHASE_RUNNING || j.phase() == pb.JobPhase_PHASE_PAUSING || j.phase() == pb.JobPhase_PHASE_PAUSED {
			if j.ck.isSupported() {
				j.ctl.Resume()
				j.ctl.RequestStop()
				j.recP.Load().Emit("stop_requested", map[string]any{"reason": "worker_shutdown"})
				asked = append(asked, j)
			}
		}
	}
	return asked
}
