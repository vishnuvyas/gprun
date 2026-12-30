package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"gpurun/internal/ckpt"
	"gpurun/internal/pb"
)

// Pause, resume and checkpoints (DIST.md section 14). The job's lifecycle status stays RUNNING while
// it is paused; PAUSING/PAUSED are the *effective* status shown in JobInfo and job_state events, derived from
// what the user asked for (pauseWanted) and what the worker reported (workerPhase). That keeps the
// scheduler, slot accounting and attempt logic untouched: a paused job is simply a running one.

const defaultKeepCheckpoints = 2

// pauseState is the pause bookkeeping of one job (guarded by Server.mu).
type pauseState struct {
	wanted      bool        // the user wants the job paused
	timeoutS    uint32      // pause timeout relayed to the worker
	workerPhase pb.JobPhase // last pause-related phase the worker reported (RUNNING/PAUSING/PAUSED)
	ckptErrs    map[string]string
	ckptCh      chan struct{} // closed and replaced whenever a checkpoint or a checkpoint error arrives
}

// effStatus is the status shown to users: RUNNING becomes PAUSING/PAUSED while a pause is wanted.
func effStatus(j *job) pb.JobStatus {
	if j.status != pb.JobStatus_RUNNING || !j.pause.wanted {
		return j.status
	}
	if j.pause.workerPhase == pb.JobPhase_PHASE_PAUSED {
		return pb.JobStatus_PAUSED
	}
	return pb.JobStatus_PAUSING
}

func (p *pauseState) reset() {
	p.wanted, p.timeoutS, p.workerPhase = false, 0, pb.JobPhase_PHASE_RUNNING
}

func (s *Server) keepFor(j *job) int {
	if k := int(j.spec.GetCheckpoint().GetKeep()); k > 0 {
		return k
	}
	return defaultKeepCheckpoints
}

func (j *job) latestCkpt() *pb.CheckpointRef {
	if n := len(j.ckpts); n > 0 {
		return j.ckpts[n-1]
	}
	return nil
}

func (j *job) lastCkptSeq() uint64 {
	if r := j.latestCkpt(); r != nil {
		return r.Seq
	}
	return 0
}

func (j *job) ckptNotifyLocked() {
	if j.pause.ckptCh != nil {
		close(j.pause.ckptCh)
	}
	j.pause.ckptCh = make(chan struct{})
}

func newRequestID() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// sendToWorkerLocked sends m to the job's worker if it is connected and the job is not orphaned.
func (s *Server) sendToWorkerLocked(j *job, m *pb.ServerMessage) bool {
	w := s.workers[j.workerID]
	if w == nil || w.sess == nil || j.orphaned {
		return false
	}
	return s.send(w.sess, m)
}

func (s *Server) sendPauseLocked(j *job) {
	s.sendToWorkerLocked(j, &pb.ServerMessage{Msg: &pb.ServerMessage_PauseJob{PauseJob: &pb.PauseJob{
		JobId: j.id, Attempt: j.attempt, TimeoutS: j.pause.timeoutS}}})
}

func (s *Server) sendResumeLocked(j *job) {
	s.sendToWorkerLocked(j, &pb.ServerMessage{Msg: &pb.ServerMessage_ResumeJob{ResumeJob: &pb.ResumeJob{
		JobId: j.id, Attempt: j.attempt}}})
}

func (s *Server) lookupLocked(id string) (*job, error) {
	j := s.jobs[id]
	if j == nil {
		return nil, status.Errorf(codes.NotFound, "job %q not found", id)
	}
	return j, nil
}

func (s *Server) pause(req *pb.PauseRequest) (*pb.PauseResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.lookupLocked(req.GetJobId())
	if err != nil {
		return nil, err
	}
	if j.status != pb.JobStatus_RUNNING {
		return nil, status.Errorf(codes.FailedPrecondition, "job %s is %s: only a RUNNING job can be paused", j.id, effStatus(j))
	}
	if !j.pause.wanted {
		j.pause.wanted, j.pause.timeoutS = true, req.GetTimeoutS()
		s.emitStateLocked(j, "pause requested", nil)
		s.persistLocked(j)
		s.sendPauseLocked(j) // if the worker is away, the Hello reattach delivers it
		s.log.Info("pause requested", "job", j.id)
	}
	return &pb.PauseResponse{Status: effStatus(j)}, nil
}

func (s *Server) resume(req *pb.JobRef) (*pb.PauseResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.lookupLocked(req.GetJobId())
	if err != nil {
		return nil, err
	}
	if isTerminal(j.status) {
		return nil, status.Errorf(codes.FailedPrecondition, "job %s is %s", j.id, j.status)
	}
	if j.pause.wanted {
		j.pause.wanted = false
		s.emitStateLocked(j, "resumed", nil)
		s.persistLocked(j)
		s.sendResumeLocked(j)
		s.log.Info("resume requested", "job", j.id)
	}
	return &pb.PauseResponse{Status: effStatus(j)}, nil
}

// pauseReportLocked records the pause phase the worker reports (a JobState or a Hello reattach).
func (s *Server) pauseReportLocked(j *job, ph pb.JobPhase, note string) {
	if j.status != pb.JobStatus_RUNNING {
		return
	}
	before := effStatus(j)
	j.pause.workerPhase = ph
	if ph == pb.JobPhase_PHASE_RUNNING && j.pause.wanted {
		// The worker gave up on the pause (a CPU-bound guest never reached a host call).
		j.pause.wanted = false
		reason := "pause abandoned by the worker"
		if note != "" {
			reason = note
		}
		s.emitStateLocked(j, reason, nil)
		s.persistLocked(j)
		return
	}
	if after := effStatus(j); after != before {
		reason := "pausing"
		if after == pb.JobStatus_PAUSED {
			reason = "paused"
		}
		s.emitStateLocked(j, reason, nil)
		s.persistLocked(j)
	}
}

// reconcilePauseLocked makes a worker that reattached (or reports a stale phase) match what the
// user asked for.
func (s *Server) reconcilePauseLocked(j *job, workerPhase pb.JobPhase) {
	if j.status != pb.JobStatus_RUNNING {
		return
	}
	j.pause.workerPhase = workerPhase
	paused := workerPhase == pb.JobPhase_PHASE_PAUSING || workerPhase == pb.JobPhase_PHASE_PAUSED
	switch {
	case j.pause.wanted && !paused:
		s.sendPauseLocked(j)
	case !j.pause.wanted && paused:
		s.sendResumeLocked(j)
	}
}

func (s *Server) checkpointJob(ctx context.Context, req *pb.CheckpointJobRequest) (*pb.CheckpointJobResponse, error) {
	s.mu.Lock()
	j, err := s.lookupLocked(req.GetJobId())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	switch {
	case j.status != pb.JobStatus_RUNNING:
		st := effStatus(j)
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "job %s is %s: only a RUNNING job can be checkpointed", j.id, st)
	case j.pause.wanted:
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition,
			"job %s is %s: a paused guest is frozen at an arbitrary host call and cannot take a consistent checkpoint; resume it first", j.id, effStatus(j))
	case j.spec.GetCheckpoint() != nil && !j.spec.Checkpoint.Supported:
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition,
			"job %s cannot be checkpointed: its package does not declare checkpoint support (manifest checkpoint.supported); it can still be paused", j.id)
	}
	id := newRequestID()
	base := j.lastCkptSeq()
	if !s.sendToWorkerLocked(j, &pb.ServerMessage{Msg: &pb.ServerMessage_CheckpointRequest{CheckpointRequest: &pb.CheckpointRequest{
		JobId: j.id, Attempt: j.attempt, RequestId: id}}}) {
		s.mu.Unlock()
		return nil, status.Errorf(codes.Unavailable, "job %s: its worker is not connected right now", j.id)
	}
	s.emitStateLocked(j, "checkpoint requested", nil)
	resp := &pb.CheckpointJobResponse{Requested: true, Message: "checkpoint requested; the guest takes it at its next safe point"}
	if req.GetWaitTimeoutS() == 0 {
		s.mu.Unlock()
		return resp, nil
	}
	if j.pause.ckptCh == nil {
		j.pause.ckptCh = make(chan struct{})
	}
	s.mu.Unlock()

	timer := time.NewTimer(time.Duration(req.GetWaitTimeoutS()) * time.Second)
	defer timer.Stop()
	for {
		s.mu.Lock()
		ch := j.pause.ckptCh
		if msg, ok := j.pause.ckptErrs[id]; ok {
			s.mu.Unlock()
			return nil, status.Errorf(codes.FailedPrecondition, "job %s: %s", j.id, msg)
		}
		if r := j.latestCkpt(); r != nil && r.Seq > base {
			resp.Checkpoint = proto.Clone(r).(*pb.CheckpointRef)
			resp.Message = fmt.Sprintf("checkpoint %d committed (step %d, %d bytes)", r.Seq, r.Step, r.TotalSize)
			s.mu.Unlock()
			return resp, nil
		}
		term := isTerminal(j.status)
		s.mu.Unlock()
		if term {
			resp.Message = "the job ended before the guest took a checkpoint"
			return resp, nil
		}
		select {
		case <-ch:
		case <-timer.C:
			resp.Message = fmt.Sprintf("requested, but no checkpoint was committed within %ds (the guest takes it at its next safe point; check `gpurun jobs checkpoints`)", req.GetWaitTimeoutS())
			return resp, nil
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-s.closingCh:
			return nil, status.Error(codes.Unavailable, "server is shutting down")
		}
	}
}

func (s *Server) listCheckpoints(req *pb.JobRef) (*pb.CheckpointsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.lookupLocked(req.GetJobId())
	if err != nil {
		return nil, err
	}
	resp := &pb.CheckpointsResponse{}
	for _, r := range j.ckpts {
		resp.Checkpoints = append(resp.Checkpoints, proto.Clone(r).(*pb.CheckpointRef))
	}
	return resp, nil
}

// onCheckpointCommitted handles a worker's report of an uploaded checkpoint (or of a request it
// could not satisfy).
func (s *Server) onCheckpointCommitted(sess *session, c *pb.CheckpointCommitted) error {
	ref := c.GetCheckpoint()
	var bad string
	var missing []string
	if c.GetError() == "" {
		if err := ckpt.ValidateRef(ref); err != nil {
			bad = err.Error()
		} else {
			for _, d := range ckpt.AllDigests(ref) {
				if !s.tstore.Has(d) {
					missing = append(missing, d)
				}
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w := sess.w
	if w == nil {
		return violation("first message must be Hello")
	}
	if w.sess != sess {
		return nil
	}
	w.lastSeen = s.now()
	j := s.ownedLocked(w, c.GetJobId(), c.GetAttempt())
	if j == nil {
		return nil // an abandoned attempt's checkpoint is of no use
	}
	if c.GetError() != "" {
		if j.pause.ckptErrs == nil {
			j.pause.ckptErrs = map[string]string{}
		}
		for _, id := range c.RequestIds {
			j.pause.ckptErrs[id] = c.Error
		}
		j.ckptNotifyLocked()
		return nil
	}
	if bad != "" || len(missing) > 0 {
		s.log.Warn("ignoring a checkpoint report", "job", j.id, "invalid", bad, "missing_blobs", len(missing))
		return nil
	}
	s.adoptCkptLocked(j, ref)
	return nil
}

// adoptCkptLocked records a validated, fully uploaded checkpoint in the job (false: already known).
func (s *Server) adoptCkptLocked(j *job, ref *pb.CheckpointRef) bool {
	for _, have := range j.ckpts {
		if have.CheckpointId == ref.CheckpointId {
			return false // a resend
		}
	}
	ref = proto.Clone(ref).(*pb.CheckpointRef)
	ref.JobId = j.id
	j.ckpts = append(j.ckpts, ref)
	sort.SliceStable(j.ckpts, func(a, b int) bool { return j.ckpts[a].Seq < j.ckpts[b].Seq })
	var dropped []*pb.CheckpointRef
	if keep := s.keepFor(j); len(j.ckpts) > keep {
		dropped = append(dropped, j.ckpts[:len(j.ckpts)-keep]...)
		j.ckpts = append([]*pb.CheckpointRef(nil), j.ckpts[len(j.ckpts)-keep:]...)
	}
	for _, d := range ckpt.AllDigests(ref) {
		s.tstore.touch(d)
	}
	js := fmt.Sprintf(`{"type":"checkpoint_committed","checkpoint_id":%q,"seq":%d,"step":%d,"bytes":%d,"files":%d,"attempt":%d,"time":%q}`,
		ref.CheckpointId, ref.Seq, ref.Step, ref.TotalSize, len(ref.Files), ref.Attempt, s.now().UTC().Format(time.RFC3339Nano))
	s.appendEventLocked(j, j.attempt, []byte(js))
	s.releaseCkptBlobsLocked(dropped)
	s.persistLocked(j)
	j.ckptNotifyLocked()
	s.log.Info("checkpoint committed", "job", j.id, "seq", ref.Seq, "step", ref.Step, "bytes", ref.TotalSize, "kept", len(j.ckpts))
	return true
}

// releaseCkptBlobsLocked removes the blobs of dropped checkpoints that nothing else references.
func (s *Server) releaseCkptBlobsLocked(dropped []*pb.CheckpointRef) {
	if len(dropped) == 0 {
		return
	}
	ref := s.referencedLocked()
	for _, r := range dropped {
		for _, d := range ckpt.AllDigests(r) {
			if ref[d] {
				continue
			}
			ref[d] = true // once
			s.bmu.Lock()
			delete(s.blobUse, d)
			s.blobDirty[d] = struct{}{}
			s.bmu.Unlock()
			if err := s.store.Remove(d); err != nil {
				s.log.Debug("removing an old checkpoint blob", "digest", d, "err", err)
			}
		}
	}
}

// dropCkptsLocked discards all of a job's checkpoints (after it succeeded: nothing can resume from them).
func (s *Server) dropCkptsLocked(j *job) {
	if len(j.ckpts) == 0 {
		return
	}
	dropped := j.ckpts
	j.ckpts = nil
	s.releaseCkptBlobsLocked(dropped)
	s.persistLocked(j)
}

// referencedLocked is every blob digest some job still needs.
func (s *Server) referencedLocked() map[string]bool {
	ref := map[string]bool{}
	for _, j := range s.jobs {
		ref[j.spec.GetPackage().GetDigest()] = true
		for _, in := range j.spec.Inputs {
			ref[in.Blob.GetDigest()] = true
		}
		for _, o := range j.outputs {
			ref[o.Blob.GetDigest()] = true
		}
		for _, c := range j.ckpts {
			for _, d := range ckpt.AllDigests(c) {
				ref[d] = true
			}
		}
	}
	return ref
}
