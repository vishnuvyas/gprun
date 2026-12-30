package server

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"gpurun/internal/blobs"
	"gpurun/internal/ckpt"
	"gpurun/internal/pb"
)

const (
	helloTimeout  = 10 * time.Second
	sessionQueue  = 256
	maxWorkerIDLn = 128
	maxSlots      = 1024
	maxGPUSlots   = 64
	// slotBusyRetry caps the cooldown after a worker refused an offer only because its slots were
	// taken (a race between the server's accounting and the worker's): such a job is retried soon.
	slotBusyRetry = 2 * time.Second
)

type worker struct {
	id, name       string
	caps           *pb.Capabilities
	avail          *pb.Resources
	sess           *session
	connectedSince time.Time
	lastSeen       time.Time
	running        map[string]*job // jobs assigned to this worker (OFFERED..UPLOADING, incl. orphaned)
	draining       bool            // the worker said Goodbye (shutting down)
	// Operator drain (migrate.go): no new offers; with drainMigrate the migratable jobs are moved away.
	drainReq     bool
	drainMigrate bool
	drainRestart bool
	drainForce   bool
	drainTimeout time.Duration
	drainSkip    map[string]string // job id -> why it cannot be migrated (left to finish)

	health   *pb.Health // latest host sample from Status (nil: none yet, or an older worker)
	healthAt time.Time  // when the server received it (the worker's clock is not trusted)
}

// noNewWork is true while the worker must not be offered jobs.
func (w *worker) noNewWork() bool { return w.draining || w.drainReq }

func (w *worker) maxJobs() int {
	if w.caps == nil || w.caps.MaxConcurrentJobs == 0 {
		return 1
	}
	return int(w.caps.MaxConcurrentJobs)
}

// session is one Coordinator.Session stream. All sends go through out (drained by one writer
// goroutine), so the receive loop never blocks on the network.
type session struct {
	id       string
	w        *worker // set by Hello; guarded by Server.mu
	out      chan *pb.ServerMessage
	done     chan struct{}
	once     sync.Once
	err      error
	flush    bool
	lastRecv atomic.Int64
	helloID  string // worker_id of the Hello, for the dashboard's per-worker event list (may be invalid)
}

func (ss *session) close(err error, flush bool) {
	ss.once.Do(func() {
		ss.err = err
		ss.flush = flush
		close(ss.done)
	})
}

// send queues a message without blocking. A full queue means the worker is not reading: the
// session is torn down (the worker will reconnect and reattach).
func (s *Server) send(ss *session, m *pb.ServerMessage) bool {
	select {
	case <-ss.done:
		return false
	default:
	}
	select {
	case ss.out <- m:
		return true
	default:
		s.log.Warn("worker send queue full; dropping session", "session", ss.id)
		ss.close(status.Error(codes.Unavailable, "send queue full"), false)
		return false
	}
}

type coordSvc struct {
	pb.UnimplementedCoordinatorServer
	s *Server
}

func (c *coordSvc) Session(stream pb.Coordinator_SessionServer) error {
	s := c.s
	var idb [8]byte
	rand.Read(idb[:])
	sess := &session{id: hex.EncodeToString(idb[:]), out: make(chan *pb.ServerMessage, sessionQueue), done: make(chan struct{})}
	sess.lastRecv.Store(s.now().UnixNano())

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return status.Error(codes.Unavailable, "server is shutting down")
	}
	s.sessions[sess] = struct{}{}
	s.mu.Unlock()

	timer := time.AfterFunc(helloTimeout, func() {
		s.mu.Lock()
		w := sess.w
		s.mu.Unlock()
		if w == nil {
			sess.close(status.Error(codes.InvalidArgument, "no Hello received"), false)
		}
	})
	defer timer.Stop()
	defer func() {
		sess.close(nil, false)
		s.mu.Lock()
		s.sessionLostLocked(sess, "stream ended")
		delete(s.sessions, sess)
		s.mu.Unlock()
	}()

	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				sess.close(nil, false)
				return
			}
			sess.lastRecv.Store(s.now().UnixNano())
			if err := s.handleMsg(sess, m); err != nil {
				s.log.Warn("protocol violation", "session", sess.id, "err", err)
				sess.close(err, false)
				return
			}
		}
	}()

	for {
		select {
		case m := <-sess.out:
			if err := stream.Send(m); err != nil {
				sess.close(err, false)
				return err
			}
		case <-sess.done:
			if sess.flush {
				for {
					select {
					case m := <-sess.out:
						if stream.Send(m) != nil {
							return sess.err
						}
					default:
						return sess.err
					}
				}
			}
			return sess.err
		}
	}
}

func violation(format string, a ...any) error {
	return status.Errorf(codes.InvalidArgument, "protocol violation: "+format, a...)
}

func (s *Server) handleMsg(sess *session, m *pb.WorkerMessage) error {
	if h := m.GetHello(); h != nil {
		return s.onHello(sess, h)
	}
	if r := m.GetResult(); r != nil {
		return s.onResult(sess, r)
	}
	if c := m.GetCheckpointCommitted(); c != nil {
		return s.onCheckpointCommitted(sess, c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w := sess.w
	if w == nil {
		return violation("first message must be Hello")
	}
	if w.sess != sess {
		return nil // superseded or lost: ignore
	}
	w.lastSeen = s.now()
	switch x := m.Msg.(type) {
	case *pb.WorkerMessage_Status:
		if h := x.Status.GetHealth(); h != nil {
			w.health, w.healthAt = proto.Clone(h).(*pb.Health), s.now()
		}
		s.hub.markWorker(w.id)
		if a := x.Status.GetAvailable(); a != nil {
			if !proto.Equal(w.avail, a) {
				w.avail = proto.Clone(a).(*pb.Resources)
				s.wake()
			}
		}
	case *pb.WorkerMessage_JobAck:
		s.onJobAckLocked(w, x.JobAck)
	case *pb.WorkerMessage_JobState:
		st := x.JobState
		j := s.ownedLocked(w, st.GetJobId(), st.GetAttempt())
		if j == nil {
			return nil
		}
		if st.Slots != nil && !proto.Equal(j.slots, st.Slots) {
			j.slots = proto.Clone(st.Slots).(*pb.SlotAssignment)
			s.persistLocked(j)
		}
		switch st.GetPhase() {
		case pb.JobPhase_PHASE_PAUSING, pb.JobPhase_PHASE_PAUSED:
			s.advanceLocked(j, pb.JobPhase_PHASE_RUNNING, "") // a paused job is a running one
			s.pauseReportLocked(j, st.GetPhase(), st.GetNote())
		case pb.JobPhase_PHASE_RUNNING:
			s.advanceLocked(j, st.GetPhase(), "")
			if j.pause.workerPhase != pb.JobPhase_PHASE_RUNNING {
				s.pauseReportLocked(j, st.GetPhase(), st.GetNote())
			}
		default:
			s.advanceLocked(j, st.GetPhase(), "")
		}
	case *pb.WorkerMessage_StopAck:
		s.onStopAckLocked(w, x.StopAck)
	case *pb.WorkerMessage_Progress:
		s.onProgressLocked(w, x.Progress)
	case *pb.WorkerMessage_Event:
		ev := x.Event
		j := s.ownedLocked(w, ev.GetJobId(), ev.GetAttempt())
		if j == nil || len(ev.Json) == 0 || len(ev.Json) > maxEventJSON || ev.Json[0] != '{' {
			return nil
		}
		s.appendEventLocked(j, ev.Attempt, ev.Json)
	case *pb.WorkerMessage_Goodbye:
		w.draining = true
		s.workerEventLocked(w.id, "goodbye: "+orDefault(x.Goodbye.GetReason(), "worker is shutting down")+" (no new jobs)")
		s.hub.markWorkers()
		s.log.Info("worker goodbye", "worker", w.name, "id", w.id, "reason", x.Goodbye.GetReason())
	case nil:
		return violation("empty message")
	default:
		return violation("unexpected message %T", x)
	}
	return nil
}

// ownedLocked returns the job if it is active, assigned to w and on that attempt.
func (s *Server) ownedLocked(w *worker, id string, attempt uint32) *job {
	j := s.jobs[id]
	if j == nil || j.workerID != w.id || j.attempt != attempt || !isActive(j.status) {
		return nil
	}
	return j
}

func phaseStatus(p pb.JobPhase) pb.JobStatus {
	switch p {
	case pb.JobPhase_PHASE_STAGING:
		return pb.JobStatus_STAGING
	case pb.JobPhase_PHASE_RUNNING:
		return pb.JobStatus_RUNNING
	case pb.JobPhase_PHASE_UPLOADING:
		return pb.JobStatus_UPLOADING
	}
	return pb.JobStatus_JOB_STATUS_UNSPECIFIED
}

// advanceLocked moves an active job forward to the status of a worker phase (never backwards).
func (s *Server) advanceLocked(j *job, p pb.JobPhase, reason string) {
	target := phaseStatus(p)
	if target == pb.JobStatus_JOB_STATUS_UNSPECIFIED || target <= j.status {
		return
	}
	if target >= pb.JobStatus_RUNNING && j.started.IsZero() {
		j.started = s.now()
	}
	if target >= pb.JobStatus_RUNNING && j.mig != nil && j.mig.State == pb.MigrationState_MIGRATION_HANDOFF {
		s.migrationResumedLocked(j) // before the state change, so both are persisted together
	}
	s.setStatusLocked(j, target, reason, nil)
}

func (s *Server) onJobAckLocked(w *worker, a *pb.JobAck) {
	j := s.ownedLocked(w, a.GetJobId(), a.GetAttempt())
	if j == nil || j.status != pb.JobStatus_OFFERED {
		s.log.Debug("ignoring stale JobAck", "worker", w.name, "job", a.GetJobId())
		return
	}
	if a.Accepted {
		s.openAttemptLocked(j)
		s.migrationAcceptedLocked(j, w)
		s.setStatusLocked(j, pb.JobStatus_STAGING, "accepted", nil)
		return
	}
	if j.cancelReq {
		s.finishCanceledLocked(j, "canceled by request")
		return
	}
	cd := s.cfg.RejectCooldown
	if a.SlotsBusy && cd > slotBusyRetry {
		cd = slotBusyRetry
	}
	wid := w.id
	reason := "rejected by " + w.name
	if a.Reason != "" {
		reason += ": " + a.Reason
	}
	s.workerEventLocked(w.id, "rejected job "+j.id+": "+orDefault(a.Reason, "no reason given"))
	s.requeueLocked(j, reason, false)
	if j.cooldown == nil {
		j.cooldown = map[string]time.Time{}
	}
	j.cooldown[wid] = s.now().Add(cd)
	time.AfterFunc(cd, s.wake)
}

func (s *Server) rejectLocked(sess *session, reason string, retry uint32) {
	s.log.Info("worker rejected", "session", sess.id, "reason", reason)
	if id := sess.helloID; id != "" && len(id) <= maxWorkerIDLn && !strings.ContainsAny(id, "\x00\n") {
		s.workerEventLocked(id, "connection rejected: "+reason)
	}
	s.send(sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Reject{Reject: &pb.Reject{Reason: reason, RetryAfterS: retry}}})
	sess.close(nil, true)
}

func (s *Server) onHello(sess *session, h *pb.Hello) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess.w != nil {
		return violation("second Hello on a session")
	}
	sess.helloID = h.WorkerId
	switch {
	case s.closing:
		s.rejectLocked(sess, "server is shutting down", 10)
		return nil
	case h.WorkerId == "" || len(h.WorkerId) > maxWorkerIDLn || strings.ContainsAny(h.WorkerId, "\x00\n"):
		s.rejectLocked(sess, "invalid worker_id", 0)
		return nil
	case len(h.Name) > maxWorkerIDLn:
		s.rejectLocked(sess, "worker name too long", 0)
		return nil
	case h.Caps == nil:
		s.rejectLocked(sess, "missing capabilities", 0)
		return nil
	case h.Caps.MaxConcurrentJobs > maxSlots:
		s.rejectLocked(sess, "max_concurrent_jobs too large", 0)
		return nil
	case h.Caps.CpuSlots > maxSlots:
		s.rejectLocked(sess, "cpu_slots too large", 0)
		return nil
	case len(h.Caps.GpuSlots) > maxGPUSlots:
		s.rejectLocked(sess, "too many gpu_slots", 0)
		return nil
	}
	now := s.now()
	w := s.workers[h.WorkerId]
	if w == nil {
		w = &worker{id: h.WorkerId, running: map[string]*job{}}
		s.workers[w.id] = w
	}
	replaced := w.sess != nil
	if old := w.sess; old != nil {
		s.log.Info("replacing live session", "worker", w.id, "old", old.id, "new", sess.id)
		s.sessionLostLocked(old, "replaced by a new session")
		old.close(status.Error(codes.Aborted, "replaced by a newer session for the same worker_id"), false)
	}
	w.name = h.Name
	if w.name == "" {
		w.name = w.id
	}
	w.caps = proto.Clone(h.Caps).(*pb.Capabilities)
	w.avail = nil
	if h.Caps.Available != nil {
		w.avail = proto.Clone(h.Caps.Available).(*pb.Resources)
	}
	w.sess = sess
	w.draining = false
	w.connectedSince, w.lastSeen = now, now
	sess.w = w

	iv := uint32((s.cfg.StatusInterval + time.Second - 1) / time.Second)
	if iv == 0 {
		iv = 1
	}
	s.send(sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Welcome{Welcome: &pb.Welcome{
		SessionId: sess.id, StatusIntervalS: iv, ServerVersion: serverVersion}}})
	cpuSlots, gpuSlots := w.slotTotals()
	connMsg := fmt.Sprintf("connected (version %s, %d cpu slots, %d gpu slots, %d job(s) reattached)", orDefault(w.caps.GetVersion(), "unknown"), cpuSlots, gpuSlots, len(h.Running))
	if replaced {
		connMsg = "reconnected, replacing its previous session: " + connMsg[len("connected "):]
	}
	s.workerEventLocked(w.id, connMsg)
	s.hub.markWorkers()
	s.log.Info("worker connected", "worker", w.name, "id", w.id, "session", sess.id,
		"running", len(h.Running), "unacked", len(h.UnackedResults), "cpu_slots", cpuSlots, "gpu_slots", gpuSlots)

	// Reattach what the worker still handles.
	listed := map[string]bool{}
	for _, rj := range h.Running {
		listed[rj.JobId] = true
		j := s.jobs[rj.JobId]
		if j == nil || j.workerID != w.id || j.attempt != rj.Attempt || !isActive(j.status) {
			s.send(sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{
				JobId: rj.JobId, Attempt: rj.Attempt, Reason: "stale attempt: no longer assigned to this worker"}}})
			continue
		}
		wasOrphan := j.orphaned
		j.orphaned = false
		delete(s.orphans, j)
		w.running[j.id] = j // slot usage is derived from this map, so it is rebuilt right here
		if rj.Slots != nil {
			j.slots = proto.Clone(rj.Slots).(*pb.SlotAssignment)
		}
		if wasOrphan {
			s.emitStateLocked(j, "worker reattached", nil)
		}
		reported := rj.Phase
		switch reported {
		case pb.JobPhase_PHASE_PAUSING, pb.JobPhase_PHASE_PAUSED:
			s.advanceLocked(j, pb.JobPhase_PHASE_RUNNING, "worker reattached")
		default:
			s.advanceLocked(j, rj.Phase, "worker reattached")
		}
		if j.status == pb.JobStatus_RUNNING {
			s.reconcilePauseLocked(j, pause2(reported))
		}
		if j.cancelReq {
			s.send(sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{
				JobId: j.id, Attempt: j.attempt, Reason: "canceled by request"}}})
		}
		s.reconcileMigrationLocked(j)
	}
	// Results the worker will (re)send for jobs it no longer runs.
	unacked := map[string]bool{}
	for _, u := range h.UnackedResults {
		i := strings.LastIndexByte(u, '/')
		if i < 0 {
			continue
		}
		id := u[:i]
		att, err := strconv.ParseUint(u[i+1:], 10, 32)
		if err != nil {
			continue
		}
		j := s.jobs[id]
		if j != nil && j.workerID == w.id && j.attempt == uint32(att) && isActive(j.status) {
			unacked[id] = true
			if j.orphaned {
				j.orphanUntil = now.Add(s.cfg.ReconnectGrace) // the result is on its way
			}
			continue
		}
		// Nothing to record for it: let the worker discard its spooled copy.
		s.send(sess, &pb.ServerMessage{Msg: &pb.ServerMessage_ResultAck{ResultAck: &pb.ResultAck{
			JobId: id, Attempt: uint32(att), Accepted: true}}})
	}
	// Jobs orphaned on this worker that it neither lists nor will report: abandoned.
	var gone []*job
	for _, j := range w.running {
		if j.orphaned && !listed[j.id] && !unacked[j.id] {
			gone = append(gone, j)
		}
	}
	for _, j := range gone {
		s.abandonLocked(j, "worker reconnected without the job")
	}
	s.wake()
	return nil
}

const serverVersion = "gpurun-server/1"

// sessionLostLocked processes the end of a worker session: OFFERED/STAGING jobs go back to the
// queue, RUNNING/UPLOADING ones are orphaned for the reconnect grace.
func (s *Server) sessionLostLocked(sess *session, why string) {
	w := sess.w
	if w == nil || w.sess != sess {
		return
	}
	w.sess = nil
	w.draining = false
	s.workerEventLocked(w.id, "disconnected: "+why)
	s.hub.markWorkers()
	s.log.Info("worker disconnected", "worker", w.name, "id", w.id, "why", why)
	jobs := make([]*job, 0, len(w.running))
	for _, j := range w.running {
		jobs = append(jobs, j)
	}
	for _, j := range jobs {
		switch j.status {
		case pb.JobStatus_OFFERED, pb.JobStatus_STAGING:
			if j.cancelReq {
				s.finishCanceledLocked(j, "canceled by request")
			} else {
				s.requeueLocked(j, "worker "+w.name+" disconnected before the job started", true)
			}
		case pb.JobStatus_RUNNING, pb.JobStatus_UPLOADING:
			s.orphanLocked(j, "worker "+w.name+" disconnected; waiting for it to reattach")
		}
	}
	s.wake()
}

func (s *Server) orphanLocked(j *job, reason string) {
	j.orphaned = true
	j.orphanUntil = s.now().Add(s.cfg.ReconnectGrace)
	s.orphans[j] = struct{}{}
	s.emitStateLocked(j, reason, nil)
}

// abandonLocked gives up on the current attempt of a job whose worker is gone.
func (s *Server) abandonLocked(j *job, why string) {
	name := j.workerName
	if w := s.workers[j.workerID]; w != nil {
		delete(w.running, j.id)
	}
	j.orphaned = false
	delete(s.orphans, j)
	j.lost++
	j.endWhy = "worker_lost"
	s.migrationSourceLostLocked(j)
	switch {
	case j.cancelReq:
		s.finishCanceledLocked(j, "worker lost after cancel request")
	case j.lost < j.maxAttempts:
		s.requeueLocked(j, fmt.Sprintf("worker %s lost (%s); retrying (attempt budget %d/%d used)", name, why, j.lost, j.maxAttempts), true)
	default:
		j.reason = "worker_lost"
		j.errMsg = fmt.Sprintf("worker %s lost (%s); %d of %d attempts used", name, why, j.lost, j.maxAttempts)
		s.setStatusLocked(j, pb.JobStatus_FAILED, "worker_lost", nil)
	}
}

func (s *Server) onResult(sess *session, r *pb.JobResult) error {
	var bad string
	var missing []string
	paths := make([]string, 0, len(r.Outputs))
	for _, o := range r.Outputs {
		if o == nil || o.Blob == nil || !blobs.ValidDigest(o.Blob.Digest) {
			bad = "output with a missing or malformed digest"
			break
		}
		paths = append(paths, o.Path)
	}
	if bad == "" {
		if err := checkPaths("outputs", paths); err != nil {
			bad = err.Error()
		}
	}
	if bad == "" {
		seen := map[string]bool{}
		for _, o := range r.Outputs {
			d := o.Blob.Digest
			if seen[d] {
				continue
			}
			seen[d] = true
			if !s.tstore.Has(d) {
				missing = append(missing, d)
			}
		}
	}

	var ckptBad string
	var ckptMissing []string
	if ref := r.GetCheckpoint(); ref != nil && r.Reason == "stopped" {
		if err := ckpt.ValidateRef(ref); err != nil {
			ckptBad = err.Error()
		} else {
			for _, d := range ckpt.AllDigests(ref) {
				if !s.tstore.Has(d) {
					ckptMissing = append(ckptMissing, d)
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
	ack := func(accepted bool, missing []string) {
		s.send(sess, &pb.ServerMessage{Msg: &pb.ServerMessage_ResultAck{ResultAck: &pb.ResultAck{
			JobId: r.JobId, Attempt: r.Attempt, Accepted: accepted, MissingDigests: missing}}})
	}
	j := s.jobs[r.JobId]
	if j == nil || j.workerID != w.id || j.attempt != r.Attempt || !isActive(j.status) {
		s.log.Info("discarding result for abandoned attempt", "worker", w.name, "job", r.JobId, "attempt", r.Attempt)
		ack(true, nil)
		return nil
	}
	if r.Reason == "stopped" || (r.Reason == "canceled" && !j.cancelReq && j.mig != nil && j.mig.State == pb.MigrationState_MIGRATION_KILLING) {
		s.onStoppedResultLocked(w, j, r, ack, ckptBad, ckptMissing)
		return nil
	}
	if r.Reason == "worker_shutdown" {
		// The worker is shutting down: not a verdict on the job. Discard partial outputs and
		// treat the attempt like a lost worker (budget consumed, requeue or FAILED worker_lost).
		ack(true, nil)
		s.abandonLocked(j, "worker shut down")
		return nil
	}
	if len(missing) > 0 {
		s.log.Info("result has outputs missing from the store", "job", j.id, "missing", len(missing))
		ack(false, missing)
		return nil
	}
	exit, reason, errMsg, outs := r.ExitCode, r.Reason, r.Error, r.Outputs
	if bad != "" {
		exit, reason, errMsg, outs = 1, "host_error", "worker sent invalid outputs: "+bad, nil
	}
	if reason == "" && exit == 0 {
		reason = "ok"
	}
	var st pb.JobStatus
	switch {
	case reason == "canceled":
		st = pb.JobStatus_CANCELED
	case exit == 0 && reason == "ok":
		st = pb.JobStatus_SUCCEEDED
	default:
		st = pb.JobStatus_FAILED
	}
	delete(w.running, j.id)
	j.exitCode, j.reason, j.errMsg, j.outputs = exit, reason, errMsg, outs
	for _, o := range outs {
		s.tstore.touch(o.Blob.Digest)
	}
	if j.started.IsZero() {
		j.started = s.now()
	}
	s.etaResultLocked(j, r)
	s.setStatusLocked(j, st, reason, func(e *stateEvent) {
		e.ExitCode = &exit
		e.EventsDropped = r.EventsDropped
	})
	if st == pb.JobStatus_SUCCEEDED {
		s.recordRunLocked(j, r, w)
		s.dropCkptsLocked(j) // nothing can resume from them any more
	}
	ack(true, nil)
	return nil
}

// pause2 maps a worker phase to the pause phase space {RUNNING, PAUSING, PAUSED}.
func pause2(p pb.JobPhase) pb.JobPhase {
	if p == pb.JobPhase_PHASE_PAUSING || p == pb.JobPhase_PHASE_PAUSED {
		return p
	}
	return pb.JobPhase_PHASE_RUNNING
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
