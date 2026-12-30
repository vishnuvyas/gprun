package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
)

// Migration (DIST.md section 16). A migration moves a running job to another worker through a
// checkpoint: STOP_REQUESTED on the source, the guest checkpoints and exits 75, the worker uploads the
// checkpoint and reports result reason "stopped", and the server re-queues the job as a new attempt
// that resumes from it. The job's lifecycle status stays RUNNING (while stopping) and then QUEUED
// (hand-off); the migration itself lives in JobInfo.migration, so it is persisted with the job
// record by either store and survives a server restart.
//
//	RUNNING --Migrate--> [STOPPING] --stopped result--> QUEUED [HANDOFF] --offer accepted--> STAGING
//	                         |  \--timeout (no --force)--> aborted: keeps running on the source
//	                         |  \--timeout (--force)------> [KILLING] --canceled result--> QUEUED [HANDOFF]
//	                         \--source worker lost--> worker-loss path (budget consumed), still HANDOFF
//	QUEUED [HANDOFF] --RUNNING on the destination--> migration done (resumed_on)
//
// The source attempt has ended (the worker sent its result, the server acked it) before the new
// attempt can be offered, because the job only re-enters the queue from that result; attempt numbers
// fence off everything the old attempt might still send.

const (
	defaultMigrateTimeout = 5 * time.Minute
	defaultMigrateWait    = 10 * time.Minute
	maxAttemptRecords     = 100
)

type migrateOpts struct {
	target      string // worker name or id
	force       bool
	restart     bool
	allowSource bool
	timeout     time.Duration
	wait        time.Duration
	reason      string // user, drain
	allowQueue  bool   // drain: the job may wait in the queue even if no other worker is suitable now
}

func ts(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// ---- placement constraints ----

// migrationAllows applies the hand-off constraints of a re-queued job: the pin and the excluded workers.
func migrationAllows(j *job, w *worker) bool {
	m := j.mig
	if m == nil || m.State != pb.MigrationState_MIGRATION_HANDOFF {
		return true
	}
	if m.TargetWorker != "" && m.TargetWorker != w.id && m.TargetWorker != w.name {
		return false
	}
	for _, id := range m.ExcludeWorkerIds {
		if id == w.id {
			return false
		}
	}
	return true
}

// whyNot explains why a worker can never run job j (static capabilities and slot capacity), or "".
func (s *Server) whyNot(j *job, w *worker) string {
	if w.caps == nil {
		return "its capabilities are not known"
	}
	c := w.caps
	needC, needG := jobNeed(j)
	totC, totG := w.slotTotals()
	r := j.spec.GetRequirements()
	if needG && (c.Gpu == nil || totG == 0) {
		return "the job needs a GPU slot and this worker has none"
	}
	if needC > totC {
		return fmt.Sprintf("the job needs %d cpu slots and this worker has %d", needC, totC)
	}
	if min := r.GetMinGpuBufferBytes(); min > 0 && w.gpuSlotsFitting(min) == 0 {
		return fmt.Sprintf("no GPU on this worker has the %d byte buffer size the job needs (min_gpu_buffer_bytes)", min)
	}
	if r.GetMinMemoryBytes() > workerMem(w) {
		return fmt.Sprintf("the job needs %d bytes of memory and this worker has %d", r.GetMinMemoryBytes(), workerMem(w))
	}
	if r.GetMinCpuCores() > 0 {
		cores := uint32(0)
		if w.avail != nil && w.avail.CpuCores > 0 {
			cores = w.avail.CpuCores
		} else if c.Total != nil {
			cores = c.Total.CpuCores
		}
		if r.GetMinCpuCores() > cores {
			return fmt.Sprintf("the job needs %d cpu cores and this worker has %d", r.GetMinCpuCores(), cores)
		}
	}
	if r.GetMinAbiVersion() > c.AbiVersion {
		return fmt.Sprintf("the job needs guest ABI %d and this worker implements %d", r.GetMinAbiVersion(), c.AbiVersion)
	}
	for k, v := range r.GetLabels() {
		if got, ok := c.Labels[k]; !ok || got != v {
			return fmt.Sprintf("label %s=%s is not satisfied (worker has %q)", k, v, got)
		}
	}
	if need := s.sharesFor(j).need; len(need) > 0 && !hasShares(w, need) {
		return fmt.Sprintf("the job needs shared file share(s) %s", strings.Join(need, ", "))
	}
	return ""
}

// findWorkerLocked resolves a worker by name or id; a name shared by several workers prefers the
// connected one and is otherwise ambiguous.
func (s *Server) findWorkerLocked(ref string) (*worker, error) {
	if ref == "" {
		return nil, status.Error(codes.InvalidArgument, "no worker given")
	}
	if w := s.workers[ref]; w != nil {
		return w, nil
	}
	var all, live []*worker
	for _, w := range s.workers {
		if w.name == ref {
			all = append(all, w)
			if w.sess != nil {
				live = append(live, w)
			}
		}
	}
	switch {
	case len(live) == 1:
		return live[0], nil
	case len(live) == 0 && len(all) == 1:
		return all[0], nil
	case len(all) == 0:
		return nil, status.Errorf(codes.NotFound, "no worker named or with id %q", ref)
	}
	return nil, status.Errorf(codes.FailedPrecondition, "%d workers are called %q: use the worker id", len(all), ref)
}

func (s *Server) workerLabelLocked(idOrName string) string {
	if w := s.workers[idOrName]; w != nil && w.name != "" {
		return w.name
	}
	return idOrName
}

// ---- events and attempt records ----

func (s *Server) emitMigLocked(j *job, typ string, f map[string]any) {
	if f == nil {
		f = map[string]any{}
	}
	f["type"] = typ
	f["time"] = s.now().UTC().Format(time.RFC3339Nano)
	js, _ := json.Marshal(f)
	attempt := uint32(0)
	if j.offered {
		attempt = j.attempt
	}
	s.appendEventLocked(j, attempt, js)
}

// openAttemptLocked records that the current attempt was accepted by its worker.
func (s *Server) openAttemptLocked(j *job) {
	if n := len(j.attempts); n > 0 && j.attempts[n-1].Attempt == j.attempt && j.attempts[n-1].Ended == nil {
		j.attempts[n-1].WorkerId, j.attempts[n-1].WorkerName = j.workerID, j.workerName
		return
	}
	rec := &pb.AttemptRecord{Attempt: j.attempt, WorkerId: j.workerID, WorkerName: j.workerName, Started: ts(s.now())}
	if ck := j.latestCkpt(); ck != nil {
		rec.ResumedFromSeq, rec.ResumedFromStep = ck.Seq, ck.Step
	}
	j.attempts = append(j.attempts, rec)
	if len(j.attempts) > maxAttemptRecords {
		j.attempts = append([]*pb.AttemptRecord(nil), j.attempts[len(j.attempts)-maxAttemptRecords:]...)
	}
}

// closeAttemptLocked ends the open attempt record when the job leaves its worker (re-queued or finished).
func (s *Server) closeAttemptLocked(j *job, st pb.JobStatus) {
	why := j.endWhy
	j.endWhy = ""
	n := len(j.attempts)
	if n == 0 || j.attempts[n-1].Ended != nil {
		return
	}
	if why == "" {
		if isTerminal(st) {
			why = strings.ToLower(st.String())
		} else {
			why = "requeued"
		}
	}
	j.attempts[n-1].Ended, j.attempts[n-1].EndReason = ts(s.now()), why
}

// clearMigrationLocked forgets a migration (the caller persists).
func (s *Server) clearMigrationLocked(j *job, evType, why string) {
	m := j.mig
	if m == nil {
		return
	}
	s.emitMigLocked(j, evType, map[string]any{"reason": why, "from": m.SourceWorkerName, "migration_state": m.State.String()})
	j.mig = nil
	j.stopAcked = false
	delete(s.migrating, j)
}

func (s *Server) migrationReasonLocked(j *job) string {
	m := j.mig
	if m == nil || m.State != pb.MigrationState_MIGRATION_HANDOFF {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "migrating from %s", m.SourceWorkerName)
	if m.CheckpointSeq > 0 {
		fmt.Fprintf(&b, " (resumes checkpoint #%d, step %d)", m.CheckpointSeq, m.CheckpointStep)
	} else {
		b.WriteString(" (restarts from scratch: no checkpoint)")
	}
	if m.TargetWorker != "" {
		fmt.Fprintf(&b, "; waiting for its target worker %s", s.workerLabelLocked(m.TargetWorker))
		if w := s.workers[m.TargetWorker]; w == nil {
			b.WriteString(" (not known to the server)")
		} else if w.sess == nil {
			b.WriteString(" (not connected)")
		} else if w.noNewWork() {
			b.WriteString(" (draining)")
		}
	} else if len(m.ExcludeWorkerIds) > 0 {
		fmt.Fprintf(&b, "; waiting for a worker other than %s", m.SourceWorkerName)
	}
	if d := m.GetPinDeadline(); d != nil && (m.TargetWorker != "" || len(m.ExcludeWorkerIds) > 0) {
		if left := d.AsTime().Sub(s.now()); left > 0 {
			fmt.Fprintf(&b, " (the restriction is dropped in %s)", left.Round(time.Second))
		}
	}
	return b.String()
}

// ---- state transitions driven by the worker ----

// migrationAcceptedLocked: the destination worker accepted the offer of a hand-off job.
func (s *Server) migrationAcceptedLocked(j *job, w *worker) {
	m := j.mig
	if m == nil || m.State != pb.MigrationState_MIGRATION_HANDOFF {
		return
	}
	s.emitMigLocked(j, "migrated", map[string]any{"from": m.SourceWorkerName, "to": w.name, "attempt": j.attempt,
		"checkpoint_seq": m.CheckpointSeq, "step": m.CheckpointStep})
}

// migrationResumedLocked: the job runs again on its destination; the migration is complete.
func (s *Server) migrationResumedLocked(j *job) {
	m := j.mig
	s.emitMigLocked(j, "resumed_on", map[string]any{"worker": j.workerName, "from": m.SourceWorkerName, "attempt": j.attempt,
		"checkpoint_seq": m.CheckpointSeq, "step": m.CheckpointStep})
	j.mig = nil
	delete(s.migrating, j)
}

// migrationSourceLostLocked: the worker of a migrating job is gone for good (reconnect grace over).
// The worker-loss path takes over (the attempt budget is consumed, the job resumes from its latest
// checkpoint); the migration becomes the hand-off so a pinned target is still honoured.
func (s *Server) migrationSourceLostLocked(j *job) {
	m := j.mig
	if m == nil || (m.State != pb.MigrationState_MIGRATION_STOPPING && m.State != pb.MigrationState_MIGRATION_KILLING) {
		return
	}
	m.State = pb.MigrationState_MIGRATION_HANDOFF
	m.StopDeadline = nil
	if ck := j.latestCkpt(); ck != nil {
		m.CheckpointSeq, m.CheckpointStep = ck.Seq, ck.Step
	} else {
		m.CheckpointSeq, m.CheckpointStep = 0, 0
	}
	if wait := time.Duration(m.WaitTimeoutS) * time.Second; wait > 0 && (m.TargetWorker != "" || len(m.ExcludeWorkerIds) > 0) {
		m.PinDeadline = ts(s.now().Add(wait))
	}
	s.emitMigLocked(j, "migrate_source_lost", map[string]any{"from": m.SourceWorkerName,
		"detail": "the source worker was lost during the migration; the worker-loss path resumes the job from its latest checkpoint"})
}

func (s *Server) stopMsg(j *job, withdraw bool) *pb.ServerMessage {
	reason := "migration"
	if j.mig != nil && j.mig.Reason != "" {
		reason = j.mig.Reason
	}
	return &pb.ServerMessage{Msg: &pb.ServerMessage_StopJob{StopJob: &pb.StopJob{JobId: j.id, Attempt: j.attempt, Reason: reason, Withdraw: withdraw}}}
}

// reconcileMigrationLocked re-sends what the worker may have missed (it reattached after a restart or reconnect).
func (s *Server) reconcileMigrationLocked(j *job) {
	m := j.mig
	if m == nil {
		return
	}
	switch m.State {
	case pb.MigrationState_MIGRATION_STOPPING:
		// The guest gets a fresh window: it may have kept working while nobody was looking.
		m.StopDeadline = ts(s.now().Add(time.Duration(m.MigrateTimeoutS) * time.Second))
		j.stopAcked = false
		s.sendToWorkerLocked(j, s.stopMsg(j, false))
		s.persistLocked(j)
	case pb.MigrationState_MIGRATION_KILLING:
		s.sendToWorkerLocked(j, &pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{
			JobId: j.id, Attempt: j.attempt, Reason: "migration: restarting elsewhere"}}})
	}
}

func (s *Server) onStopAckLocked(w *worker, a *pb.StopAck) {
	j := s.ownedLocked(w, a.GetJobId(), a.GetAttempt())
	if j == nil || a.GetWithdraw() {
		return
	}
	m := j.mig
	if m == nil || m.State != pb.MigrationState_MIGRATION_STOPPING {
		return
	}
	if !a.GetAccepted() {
		s.abortMigrationLocked(j, "the worker refused the stop request: "+a.GetReason(), false)
		return
	}
	if !j.stopAcked {
		j.stopAcked = true
		s.emitMigLocked(j, "migrate_stopping", map[string]any{"worker": w.name, "attempt": j.attempt,
			"detail":   "STOP_REQUESTED raised; the guest finishes its step, checkpoints and exits 75",
			"deadline": m.StopDeadline.AsTime().UTC().Format(time.RFC3339)})
	}
}

// onStoppedResultLocked handles the end of an attempt the server (or the worker itself, on shutdown)
// asked to stop: result reason "stopped" (exit 75 after STOP_REQUESTED), or "canceled" after a
// migration kill. It is not a failure and consumes no attempt budget. The job goes back to the queue
// as a new attempt with its original submit time and priority, resuming from the newest checkpoint.
func (s *Server) onStoppedResultLocked(w *worker, j *job, r *pb.JobResult, ack func(bool, []string), ckptBad string, ckptMissing []string) {
	ack(true, nil)
	killed := r.Reason == "canceled"
	srcName, srcID, srcAttempt := j.workerName, j.workerID, j.attempt
	if j.cancelReq {
		s.finishCanceledLocked(j, "canceled by request")
		return
	}
	incomplete := false
	if ref := r.GetCheckpoint(); ref != nil {
		if ckptBad != "" || len(ckptMissing) > 0 {
			s.log.Warn("ignoring the final checkpoint of a stopped attempt", "job", j.id, "invalid", ckptBad, "missing_blobs", len(ckptMissing))
		} else {
			s.adoptCkptLocked(j, ref)
		}
	}
	if !killed && r.GetCheckpointSeq() > j.lastCkptSeq() {
		incomplete = true // the attempt committed a checkpoint the server never received
	}
	m := j.mig
	if m == nil {
		// The worker stopped the job on its own (shutdown): nothing was asked, nothing is pinned.
		m = &pb.MigrationInfo{Reason: "worker_stop", Requested: ts(s.now()), WaitTimeoutS: uint32(defaultMigrateWait / time.Second)}
		j.mig = m
		s.migrating[j] = struct{}{}
	}
	m.State = pb.MigrationState_MIGRATION_HANDOFF
	m.SourceWorkerId, m.SourceWorkerName, m.SourceAttempt = srcID, srcName, srcAttempt
	m.StopDeadline = nil
	m.CheckpointSeq, m.CheckpointStep = 0, 0
	if ck := j.latestCkpt(); ck != nil {
		m.CheckpointSeq, m.CheckpointStep = ck.Seq, ck.Step
	}
	m.PinDeadline = nil
	if wait := time.Duration(m.WaitTimeoutS) * time.Second; wait > 0 && (m.TargetWorker != "" || len(m.ExcludeWorkerIds) > 0) {
		m.PinDeadline = ts(s.now().Add(wait))
	}
	if incomplete {
		s.emitMigLocked(j, "migrate_warning", map[string]any{"detail": fmt.Sprintf(
			"the stopped attempt committed checkpoint #%d but its upload did not finish; resuming from the newest uploaded one (#%d): work since then is redone", r.GetCheckpointSeq(), m.CheckpointSeq)})
	}
	s.emitMigLocked(j, "migrate_stopped", map[string]any{"from": srcName, "attempt": srcAttempt, "killed": killed,
		"checkpoint_seq": m.CheckpointSeq, "step": m.CheckpointStep, "reason": r.Reason})
	j.endWhy = "migrated"
	j.cooldown = nil
	desc := fmt.Sprintf("migrating from %s: attempt %d stopped", srcName, srcAttempt)
	if m.CheckpointSeq > 0 {
		desc += fmt.Sprintf(" at checkpoint #%d (step %d)", m.CheckpointSeq, m.CheckpointStep)
	} else {
		desc += " without a checkpoint; restarting from scratch"
	}
	s.requeueLocked(j, desc+"; re-queued in its original place", true)
}

// ---- starting, aborting and forcing a migration ----

var errUnsupported = "its package does not declare checkpoint support (manifest checkpoint.supported)"

// startMigrationLocked asks the job's worker to stop it for migration. permanent errors are those a
// retry cannot fix (a drain remembers them and leaves the job alone).
func (s *Server) startMigrationLocked(j *job, o migrateOpts) (msg string, permanent bool, err error) {
	fail := func(code codes.Code, perm bool, f string, a ...any) (string, bool, error) {
		return "", perm, status.Errorf(code, f, a...)
	}
	if isTerminal(j.status) {
		return fail(codes.FailedPrecondition, true, "job %s already finished (%s): nothing to migrate", j.id, j.status)
	}
	if j.mig != nil {
		return fail(codes.FailedPrecondition, false, "job %s is already being migrated (%s)", j.id, j.mig.State)
	}
	switch j.status {
	case pb.JobStatus_QUEUED:
		return fail(codes.FailedPrecondition, false, "job %s is queued: it is not running anywhere, so there is nothing to migrate (it will be placed as usual)", j.id)
	case pb.JobStatus_OFFERED, pb.JobStatus_STAGING:
		return fail(codes.FailedPrecondition, false, "job %s is %s: it has not started yet; migrate it once it is RUNNING", j.id, j.status)
	case pb.JobStatus_UPLOADING:
		return fail(codes.FailedPrecondition, false, "job %s is UPLOADING: its guest already ended", j.id)
	}
	if j.cancelReq {
		return fail(codes.FailedPrecondition, true, "job %s has a cancel request pending", j.id)
	}
	src := s.workers[j.workerID]
	if src == nil || src.sess == nil || j.orphaned {
		return fail(codes.Unavailable, false, "job %s: its worker %s is not connected right now; if it does not come back, the worker-loss path resumes the job from its latest checkpoint", j.id, j.workerName)
	}
	supported := j.spec.GetCheckpoint() == nil || j.spec.GetCheckpoint().GetSupported()
	kill := false
	if !supported {
		if !o.restart {
			return fail(codes.FailedPrecondition, true, "job %s cannot be migrated: %s, so it cannot resume elsewhere. "+
				"Use --restart to cancel it and re-run it from scratch on another worker (all progress is lost)", j.id, errUnsupported)
		}
		kill = true
	}

	// Destination.
	pin := j.spec.GetRequirements().GetWorker()
	var target *worker
	if o.target != "" {
		var terr error
		if target, terr = s.findWorkerLocked(o.target); terr != nil {
			return "", false, terr
		}
		if target == src {
			o.allowSource = true // naming the source explicitly is "otherwise"
		}
		if why := s.whyNot(j, target); why != "" {
			return fail(codes.FailedPrecondition, false, "job %s cannot run on worker %s: %s", j.id, target.name, why)
		}
		if target.noNewWork() {
			return fail(codes.FailedPrecondition, false, "worker %s is draining and takes no new work", target.name)
		}
		if pin != "" && pin != target.name && pin != target.id {
			return fail(codes.FailedPrecondition, true, "job %s is pinned to worker %q by its submission (requirements.worker): it cannot move to %s", j.id, pin, target.name)
		}
	} else if pin != "" {
		return fail(codes.FailedPrecondition, true, "job %s is pinned to worker %q by its submission (requirements.worker): there is nowhere else it may run", j.id, pin)
	} else if !o.allowQueue {
		var found bool
		var why []string
		for _, w := range s.workers {
			if w == src && !o.allowSource {
				continue
			}
			if w.noNewWork() {
				why = append(why, w.name+": draining")
				continue
			}
			if w.sess == nil {
				why = append(why, w.name+": not connected")
				continue
			}
			if x := s.whyNot(j, w); x != "" {
				why = append(why, w.name+": "+x)
				continue
			}
			found = true
		}
		if !found {
			sort.Strings(why)
			d := "there is no other worker"
			if len(why) > 0 {
				d = strings.Join(why, "; ")
			}
			return fail(codes.FailedPrecondition, false, "job %s: no other worker can take it right now (%s); migrating would only park it in the queue (name a target with --to, or --allow-source)", j.id, d)
		}
	}

	timeout, wait := o.timeout, o.wait
	if timeout <= 0 {
		timeout = defaultMigrateTimeout
	}
	if wait <= 0 {
		wait = defaultMigrateWait
	}
	now := s.now()
	m := &pb.MigrationInfo{
		State: pb.MigrationState_MIGRATION_STOPPING, Reason: o.reason,
		SourceWorkerId: src.id, SourceWorkerName: src.name, SourceAttempt: j.attempt,
		Force: o.force, Restart: o.restart, AllowSource: o.allowSource,
		MigrateTimeoutS: uint32((timeout + time.Second - 1) / time.Second), WaitTimeoutS: uint32((wait + time.Second - 1) / time.Second),
		Requested: ts(now), StopDeadline: ts(now.Add(timeout)),
	}
	if m.Reason == "" {
		m.Reason = "user"
	}
	if target != nil {
		m.TargetWorker = target.id
	}
	if !o.allowSource {
		m.ExcludeWorkerIds = []string{src.id}
	}
	if kill {
		m.State = pb.MigrationState_MIGRATION_KILLING
		m.StopDeadline = nil
	}
	j.mig, j.stopAcked = m, false
	s.migrating[j] = struct{}{}
	ev := map[string]any{"from": src.name, "attempt": j.attempt, "reason": m.Reason, "force": o.force, "restart": o.restart,
		"migrate_timeout_s": m.MigrateTimeoutS, "wait_timeout_s": m.WaitTimeoutS}
	if target != nil {
		ev["to"] = target.name
	}
	if kill {
		ev["detail"] = "the package has no checkpoint support: the attempt is cancelled and the job re-runs from scratch elsewhere"
		s.emitMigLocked(j, "migrate_requested", ev)
		if !s.sendToWorkerLocked(j, &pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{
			JobId: j.id, Attempt: j.attempt, Reason: "migration --restart: re-running elsewhere"}}}) {
			s.clearMigrationLocked(j, "migrate_failed", "could not reach the worker")
			return fail(codes.Unavailable, false, "job %s: its worker is not reachable", j.id)
		}
		s.persistLocked(j)
		return fmt.Sprintf("job %s: cancelling its attempt on %s; it re-runs from scratch on another worker (--restart)", j.id, src.name), false, nil
	}
	s.emitMigLocked(j, "migrate_requested", ev)
	if j.pause.wanted {
		// A paused guest is blocked at a host call and could not reach its safe point: resume it first.
		j.pause.wanted = false
		s.emitStateLocked(j, "resumed (to migrate)", nil)
		s.sendResumeLocked(j)
	}
	if !s.sendToWorkerLocked(j, s.stopMsg(j, false)) {
		s.clearMigrationLocked(j, "migrate_failed", "could not reach the worker")
		return fail(codes.Unavailable, false, "job %s: its worker is not reachable", j.id)
	}
	s.persistLocked(j)
	s.log.Info("migration requested", "job", j.id, "from", src.name, "target", o.target, "reason", m.Reason)
	return fmt.Sprintf("job %s: %s was asked to stop it at its next checkpoint (waiting up to %s)", j.id, src.name, timeout), false, nil
}

// abortMigrationLocked gives up on a migration whose job is still running on its source: the stop is
// withdrawn (best effort) and the job simply continues. A guest that stops anyway is handled like any
// stopped attempt: it is resumed from its final checkpoint.
func (s *Server) abortMigrationLocked(j *job, why string, withdraw bool) {
	m := j.mig
	if m == nil {
		return
	}
	if withdraw {
		s.sendToWorkerLocked(j, s.stopMsg(j, true))
	}
	if m.Reason == "drain" {
		if w := s.workers[m.SourceWorkerId]; w != nil && j.workerID == w.id {
			if w.drainSkip == nil {
				w.drainSkip = map[string]string{}
			}
			w.drainSkip[j.id] = "migration aborted: " + why
		}
	}
	s.clearMigrationLocked(j, "migrate_failed", why+"; the job keeps running on "+m.SourceWorkerName)
	s.persistLocked(j)
	s.log.Info("migration aborted", "job", j.id, "why", why)
}

// forceKillLocked is --force after the stop window: cancel the attempt and resume from the newest
// existing checkpoint (or, with --restart, from scratch).
func (s *Server) forceKillLocked(j *job) {
	m := j.mig
	if j.latestCkpt() == nil && !m.Restart {
		s.abortMigrationLocked(j, fmt.Sprintf("guest did not stop in time (%ds) and the job has no checkpoint to resume from (pass --restart to allow a restart from scratch)", m.MigrateTimeoutS), true)
		return
	}
	m.State = pb.MigrationState_MIGRATION_KILLING
	m.StopDeadline = nil
	detail := "no checkpoint: restarts from scratch"
	if ck := j.latestCkpt(); ck != nil {
		detail = fmt.Sprintf("resumes from the newest existing checkpoint #%d (step %d); work since then is lost", ck.Seq, ck.Step)
	}
	s.emitMigLocked(j, "migrate_force_kill", map[string]any{"from": m.SourceWorkerName, "detail": "guest did not stop in time: the attempt is cancelled; " + detail})
	s.sendToWorkerLocked(j, &pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{
		JobId: j.id, Attempt: j.attempt, Reason: "migration --force: the guest did not stop in time"}}})
	s.persistLocked(j)
}

// migrationTickLocked runs the migration timers (called from the server's tick) and re-applies drains.
func (s *Server) migrationTickLocked(now time.Time) {
	var js []*job
	for j := range s.migrating {
		js = append(js, j)
	}
	for _, j := range js {
		m := j.mig
		if m == nil {
			delete(s.migrating, j)
			continue
		}
		switch m.State {
		case pb.MigrationState_MIGRATION_STOPPING:
			if j.status != pb.JobStatus_RUNNING || j.orphaned || m.StopDeadline == nil || now.Before(m.StopDeadline.AsTime()) {
				continue
			}
			if m.Force {
				s.forceKillLocked(j)
			} else {
				s.abortMigrationLocked(j, fmt.Sprintf("guest did not stop in time (%ds)", m.MigrateTimeoutS), true)
			}
		case pb.MigrationState_MIGRATION_HANDOFF:
			if j.status != pb.JobStatus_QUEUED || m.PinDeadline == nil || now.Before(m.PinDeadline.AsTime()) {
				continue
			}
			if m.TargetWorker == "" && len(m.ExcludeWorkerIds) == 0 {
				continue
			}
			s.emitMigLocked(j, "migrate_pin_dropped", map[string]any{"detail": fmt.Sprintf(
				"no destination was free within %ds: the job may now run on any suitable worker (checkpoint #%d kept)", m.WaitTimeoutS, m.CheckpointSeq)})
			m.TargetWorker, m.ExcludeWorkerIds, m.PinDeadline = "", nil, nil
			s.persistLocked(j)
			s.wake()
		}
	}
	for _, w := range s.workers {
		if w.drainReq && w.drainMigrate && w.sess != nil {
			s.drainReconcileLocked(w, nil)
		}
	}
}

// ---- RPCs ----

func (s *Server) migrate(req *pb.MigrateRequest) (*pb.MigrateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, status.Error(codes.Unavailable, "server is shutting down")
	}
	j, err := s.lookupLocked(req.GetJobId())
	if err != nil {
		return nil, err
	}
	const maxSecs = 7 * 24 * 3600
	if req.GetMigrateTimeoutS() > maxSecs || req.GetWaitTimeoutS() > maxSecs {
		return nil, status.Errorf(codes.InvalidArgument, "timeouts are limited to %d seconds", maxSecs)
	}
	msg, _, err := s.startMigrationLocked(j, migrateOpts{
		target: req.GetTargetWorker(), force: req.GetForce(), restart: req.GetRestart(), allowSource: req.GetAllowSource(),
		timeout: time.Duration(req.GetMigrateTimeoutS()) * time.Second, wait: time.Duration(req.GetWaitTimeoutS()) * time.Second, reason: "user",
	})
	if err != nil {
		return nil, err
	}
	return &pb.MigrateResponse{Status: effStatus(j), Migration: proto.Clone(j.mig).(*pb.MigrationInfo), Message: msg}, nil
}

func (s *Server) drainWorker(req *pb.DrainWorkerRequest) (*pb.DrainWorkerResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, err := s.findWorkerLocked(req.GetWorker())
	if err != nil {
		return nil, err
	}
	resp := &pb.DrainWorkerResponse{WorkerId: w.id, WorkerName: w.name}
	if req.GetUndrain() {
		w.drainReq, w.drainMigrate, w.drainRestart, w.drainForce, w.drainSkip = false, false, false, false, nil
		resp.Draining = w.draining
		resp.Message = fmt.Sprintf("worker %s takes new work again", w.name)
		s.workerEventLocked(w.id, "drain ended: takes new work again")
		s.hub.markWorker(w.id)
		s.wake()
		s.fillDrainLocked(w, resp)
		return resp, nil
	}
	w.drainReq, w.drainMigrate, w.drainRestart, w.drainForce = true, req.GetMigrate(), req.GetRestart(), req.GetForce()
	w.drainTimeout = time.Duration(req.GetMigrateTimeoutS()) * time.Second
	w.drainSkip = map[string]string{}
	resp.Draining = true
	s.log.Info("worker drain requested", "worker", w.name, "migrate", req.GetMigrate(), "jobs", len(w.running))
	s.workerEventLocked(w.id, fmt.Sprintf("drain requested (migrate=%v): no new jobs, %d running", req.GetMigrate(), len(w.running)))
	s.hub.markWorker(w.id)
	s.drainReconcileLocked(w, resp)
	s.fillDrainLocked(w, resp)
	switch {
	case len(w.running) == 0:
		resp.Message = fmt.Sprintf("worker %s is draining and already empty", w.name)
	case !req.GetMigrate():
		resp.Message = fmt.Sprintf("worker %s is draining: %d job(s) finish where they are, nothing new is offered", w.name, len(w.running))
	default:
		resp.Message = fmt.Sprintf("worker %s is draining: %d job(s) are being migrated, %d are left to finish", w.name, len(resp.MigratingJobIds), len(resp.Skipped))
	}
	s.wake()
	return resp, nil
}

func (s *Server) fillDrainLocked(w *worker, resp *pb.DrainWorkerResponse) {
	for id := range w.running {
		resp.RunningJobIds = append(resp.RunningJobIds, id)
	}
	sort.Strings(resp.RunningJobIds)
}

// drainReconcileLocked moves the migratable running jobs of a draining worker away. With report set
// (the drain call) it also lists what could not be started. Jobs the drain cannot migrate for good
// are remembered in w.drainSkip and left alone.
func (s *Server) drainReconcileLocked(w *worker, resp *pb.DrainWorkerResponse) {
	ids := make([]string, 0, len(w.running))
	for id := range w.running {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for id := range w.drainSkip {
		if _, ok := w.running[id]; !ok {
			delete(w.drainSkip, id)
		}
	}
	skip := func(id, why string) {
		if resp != nil {
			resp.Skipped = append(resp.Skipped, &pb.DrainSkipped{JobId: id, Reason: why})
		}
	}
	for _, id := range ids {
		j := w.running[id]
		if why, ok := w.drainSkip[id]; ok {
			skip(id, why)
			continue
		}
		if j.mig != nil {
			if resp != nil {
				resp.MigratingJobIds = append(resp.MigratingJobIds, id)
			}
			continue
		}
		if !w.drainMigrate {
			skip(id, "drain without --migrate: it finishes where it is")
			continue
		}
		switch j.status {
		case pb.JobStatus_RUNNING:
		case pb.JobStatus_UPLOADING:
			skip(id, "finishing (uploading outputs)")
			continue
		default:
			skip(id, fmt.Sprintf("%s: it is migrated once it runs", j.status))
			continue
		}
		_, perm, err := s.startMigrationLocked(j, migrateOpts{reason: "drain", allowQueue: true, force: w.drainForce, restart: w.drainRestart, timeout: w.drainTimeout})
		switch {
		case err == nil:
			if resp != nil {
				resp.MigratingJobIds = append(resp.MigratingJobIds, id)
			}
		case perm:
			why := status.Convert(err).Message()
			if w.drainSkip == nil {
				w.drainSkip = map[string]string{}
			}
			w.drainSkip[id] = why
			skip(id, why)
		default:
			s.log.Debug("drain: cannot migrate yet", "job", id, "err", err)
			skip(id, status.Convert(err).Message())
		}
	}
}
