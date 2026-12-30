package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/shares"
	"gpurun/internal/store"
)

// Submission limits.
const (
	maxNameLen      = 256
	maxInputs       = 10000
	maxPathLen      = 1024
	maxArgs         = 1024
	maxArgsBytes    = 256 << 10
	maxParams       = 1024
	maxParamsBytes  = 256 << 10
	maxLabels       = 128
	maxLabelsBytes  = 32 << 10
	maxFieldLen     = 256
	maxEventJSON    = 1 << 20
	maxListLimit    = 10000
	defaultListSize = 100
)

// job is the in-memory state of one job. All fields are guarded by Server.mu.
type job struct {
	id          string
	spec        *pb.JobSpec // resolved (defaults applied)
	status      pb.JobStatus
	created     time.Time
	started     time.Time
	finished    time.Time
	workerID    string
	workerName  string
	attempt     uint32 // attempt number of the current (or next) offer; unique per offer after a loss
	offered     bool   // at least one offer was made
	lost        int    // attempts abandoned because the worker was lost while RUNNING/UPLOADING
	maxAttempts int
	exitCode    int32
	reason      string
	errMsg      string
	outputs     []*pb.OutputFile
	cancelReq   bool
	orphaned    bool
	orphanUntil time.Time
	slots       *pb.SlotAssignment  // what the job holds on its worker, as the worker reported it
	pause       pauseState          // pause/resume (pause.go)
	ckpts       []*pb.CheckpointRef // committed checkpoints, oldest first (at most `keep`)
	cooldown    map[string]time.Time
	roots       *shareRoots // lazily computed (see sharesFor)
	heldNote    string      // set by the scheduler: why a job that would fit is waiting (slots held for an earlier job)
	priority    int32       // queue priority (higher first); starts as spec.priority, changed by SetPriority
	events      uint64      // number of events stored for the job (== seq of the last one)
	// Migration (migrate.go).
	mig       *pb.MigrationInfo   // nil = not migrating
	attempts  []*pb.AttemptRecord // started attempts, oldest first
	endWhy    string              // end reason for the attempt record closed by the next requeue/terminal change
	stopAcked bool                // the worker acknowledged the StopJob of the current migration (not persisted)

	// Runtime estimates (eta.go).
	prior          *pb.EtaEstimate // whole-run active-runtime estimate (cached; see priorLocked)
	priorGen       uint64          // history generation it was computed from
	priorClass     string          // worker class it is for ("" = pooled)
	live           *pb.JobProgress // latest live report from the worker
	liveEvTotal    float64         // predicted total runtime at the last eta_revised event
	liveEvBasis    string          // its basis ("" = no event yet)
	actualActive   float64         // active seconds of the finished run
	resumedAttempt bool            // the current attempt was offered a checkpoint to resume from
	notify         chan struct{}
}

func isTerminal(st pb.JobStatus) bool {
	return st == pb.JobStatus_SUCCEEDED || st == pb.JobStatus_FAILED || st == pb.JobStatus_CANCELED
}

func isActive(st pb.JobStatus) bool {
	return st >= pb.JobStatus_OFFERED && st <= pb.JobStatus_UPLOADING
}

// jobLess is the queue order: higher priority first, then FIFO by submit time, then id.
func jobLess(a, b *job) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.created.Equal(b.created) {
		return a.id < b.id
	}
	return a.created.Before(b.created)
}

// ---- queue ----

func (s *Server) insertQueue(j *job) {
	i := sort.Search(len(s.queue), func(i int) bool { return !jobLess(s.queue[i], j) })
	s.queue = append(s.queue, nil)
	copy(s.queue[i+1:], s.queue[i:])
	s.queue[i] = j
}

func (s *Server) queueIndex(j *job) int {
	i := sort.Search(len(s.queue), func(i int) bool { return !jobLess(s.queue[i], j) })
	if i < len(s.queue) && s.queue[i] == j {
		return i
	}
	for k, q := range s.queue {
		if q == j {
			return k
		}
	}
	return -1
}

func (s *Server) removeQueue(j *job) {
	if i := s.queueIndex(j); i >= 0 {
		s.queue = append(s.queue[:i], s.queue[i+1:]...)
	}
}

// ---- persistence ----

// baseInfoLocked is the persisted/API view of a job without the per-request parts (queue
// position and reason).
func (s *Server) baseInfoLocked(j *job) *pb.JobInfo {
	info := &pb.JobInfo{
		JobId:        j.id,
		Spec:         j.spec,
		Status:       effStatus(j),
		Checkpoints:  j.ckpts,
		WorkerName:   j.workerName,
		Created:      timestamppb.New(j.created),
		ExitCode:     j.exitCode,
		Reason:       j.reason,
		Error:        j.errMsg,
		Outputs:      j.outputs,
		LastEventSeq: j.events,
		Priority:     j.priority,
		RetriesUsed:  uint32(j.lost),
	}
	if j.mig != nil {
		info.Migration = proto.Clone(j.mig).(*pb.MigrationInfo)
	}
	for _, a := range j.attempts {
		info.AttemptHistory = append(info.AttemptHistory, proto.Clone(a).(*pb.AttemptRecord))
	}
	if j.offered {
		info.Attempts = j.attempt
	}
	if j.prior != nil || j.live != nil || j.actualActive > 0 {
		info.Eta = &pb.EtaInfo{Prior: j.prior, Live: j.live, ActualActiveS: j.actualActive}
	}
	if isActive(j.status) || isTerminal(j.status) {
		info.Slots = j.slots
	}
	if !j.started.IsZero() {
		info.Started = timestamppb.New(j.started)
	}
	if !j.finished.IsZero() {
		info.Finished = timestamppb.New(j.finished)
	}
	return info
}

func (s *Server) infoLocked(j *job, qpos uint32) *pb.JobInfo {
	return s.infoWithQueueEta(j, qpos, nil)
}

// infoWithQueueEta is infoLocked with a precomputed queue simulation (list computes it once for all
// jobs); nil computes it for this job when it is queued.
func (s *Server) infoWithQueueEta(j *job, qpos uint32, qe map[*job]*pb.QueueEta) *pb.JobInfo {
	if j.status == pb.JobStatus_QUEUED {
		s.priorLocked(j, "") // refresh when the history changed since submit
	}
	info := s.baseInfoLocked(j)
	info.QueuePosition = qpos
	if j.status == pb.JobStatus_QUEUED {
		info.QueueReason = s.queueReasonLocked(j)
		if note := s.migrationReasonLocked(j); note != "" {
			if info.QueueReason != "" {
				note += "; " + info.QueueReason
			}
			info.QueueReason = note
		}
		if qe == nil {
			qe = s.queueEtasLocked()
		}
		if q := qe[j]; q != nil {
			if info.Eta == nil {
				info.Eta = &pb.EtaInfo{}
			}
			info.Eta.Queue = q
		}
	}
	return info
}

// recordLocked is the store record of a job.
func (s *Server) recordLocked(j *job) *store.JobRecord {
	info := s.baseInfoLocked(j)
	info.Spec = nil
	return &store.JobRecord{Info: info, Spec: j.spec, WorkerID: j.workerID, Attempt: j.attempt, Offered: j.offered,
		Lost: j.lost, MaxAttempts: j.maxAttempts, CancelReq: j.cancelReq}
}

// persistLocked writes the job's record (durably: it returns after the store committed it). The
// error is logged; callers that must not lose the write (Submit) also look at it.
func (s *Server) persistLocked(j *job) error {
	if s.closed {
		return nil
	}
	if err := s.db.PutJob(s.recordLocked(j)); err != nil {
		s.log.Error("persist job", "job", j.id, "err", err)
		return err
	}
	return nil
}

// ---- events ----

type stateEvent struct {
	Type          string `json:"type"`
	Status        string `json:"status"`
	Worker        string `json:"worker,omitempty"`
	Attempt       uint32 `json:"attempt"`
	Reason        string `json:"reason,omitempty"`
	ExitCode      *int32 `json:"exit_code,omitempty"`
	EventsDropped uint64 `json:"events_dropped,omitempty"`
	Time          string `json:"time"`
}

func (s *Server) appendEventLocked(j *job, attempt uint32, js []byte) {
	if s.closed {
		return
	}
	seq, err := s.db.AppendEvent(j.id, attempt, js)
	if err != nil {
		s.log.Error("append event", "job", j.id, "err", err)
		return
	}
	j.events = seq
	close(j.notify)
	j.notify = make(chan struct{})
	if !bulkEvent(js) { // guest output and heartbeats do not change anything the dashboard tables show
		s.hub.markJob(j.id)
	}
}

func (s *Server) emitStateLocked(j *job, reason string, extra func(*stateEvent)) {
	ev := stateEvent{Type: "job_state", Status: effStatus(j).String(), Worker: j.workerName, Attempt: j.attempt,
		Reason: reason, Time: s.now().UTC().Format(time.RFC3339Nano)}
	if !j.offered {
		ev.Attempt = 0
	}
	if extra != nil {
		extra(&ev)
	}
	js, _ := json.Marshal(ev)
	s.appendEventLocked(j, ev.Attempt, js)
}

// setStatusLocked changes a job's status, emits the job_state event, persists, logs and wakes the scheduler.
func (s *Server) setStatusLocked(j *job, st pb.JobStatus, reason string, extra func(*stateEvent)) error {
	old := j.status
	if old == pb.JobStatus_QUEUED && st != pb.JobStatus_QUEUED {
		s.removeQueue(j)
	}
	j.status = st
	if st == pb.JobStatus_QUEUED && old != pb.JobStatus_QUEUED {
		s.insertQueue(j)
	}
	if isTerminal(st) {
		j.finished = s.now()
		j.pause.reset()
		j.orphaned = false
		delete(s.orphans, j)
		if j.mig != nil {
			s.clearMigrationLocked(j, "migrate_canceled", "the job ended ("+st.String()+") before the migration completed")
		}
	}
	if (isTerminal(st) || st == pb.JobStatus_QUEUED) && old != pb.JobStatus_QUEUED {
		s.closeAttemptLocked(j, st)
	}
	s.emitStateLocked(j, reason, extra)
	err := s.persistLocked(j)
	s.hub.markAll(j.id)
	if isTerminal(st) {
		s.web.totDirty.Store(true) // after the persist above, so the next totals refresh sees this job
	}
	s.log.Info("job state", "job", j.id, "from", old.String(), "to", st.String(), "worker", j.workerName,
		"attempt", j.attempt, "reason", reason)
	s.wake()
	return err
}

// requeueLocked sends a job back to QUEUED. bump allocates a fresh attempt number (the previous
// attempt may still be alive on a disconnected worker); the attempt budget is untouched.
func (s *Server) requeueLocked(j *job, reason string, bump bool) {
	if w := s.workers[j.workerID]; w != nil {
		delete(w.running, j.id)
	}
	j.workerID, j.workerName = "", ""
	j.started = time.Time{}
	j.slots = nil
	j.orphaned = false
	j.live, j.liveEvTotal, j.liveEvBasis = nil, 0, "" // the next attempt measures afresh
	j.pause.reset()                                   // the next attempt starts running; a pause does not follow a job to another worker
	delete(s.orphans, j)
	if bump {
		j.attempt++
		j.cooldown = nil
	}
	s.setStatusLocked(j, pb.JobStatus_QUEUED, reason, nil)
}

func (s *Server) finishCanceledLocked(j *job, reason string) {
	if w := s.workers[j.workerID]; w != nil {
		delete(w.running, j.id)
	}
	j.reason = "canceled"
	j.errMsg = reason
	s.setStatusLocked(j, pb.JobStatus_CANCELED, reason, nil)
}

// ---- validation ----

func validRelPath(p string) error {
	if p == "" {
		return fmt.Errorf("empty path")
	}
	if len(p) > maxPathLen {
		return fmt.Errorf("path %q too long", truncate(p, 40))
	}
	if strings.ContainsRune(p, 0) {
		return fmt.Errorf("path contains NUL")
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("path %q is absolute", p)
	}
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".", "..":
			return fmt.Errorf("path %q has an invalid component %q", p, c)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// checkPaths validates a set of relative file paths for duplicates and file/directory conflicts.
func checkPaths(what string, paths []string) error {
	files := make(map[string]bool, len(paths))
	dirs := map[string]bool{}
	for _, p := range paths {
		if err := validRelPath(p); err != nil {
			return fmt.Errorf("%s: %v", what, err)
		}
		if files[p] {
			return fmt.Errorf("%s: duplicate path %q", what, p)
		}
		files[p] = true
	}
	for p := range files {
		for i := 0; i < len(p); i++ {
			if p[i] == '/' {
				dirs[p[:i]] = true
			}
		}
	}
	for d := range dirs {
		if files[d] {
			return fmt.Errorf("%s: path %q is both a file and a directory", what, d)
		}
	}
	return nil
}

func checkStringMap(what string, m map[string]string, maxN, maxBytes int) error {
	if len(m) > maxN {
		return fmt.Errorf("too many %s (max %d)", what, maxN)
	}
	total := 0
	for k, v := range m {
		if k == "" {
			return fmt.Errorf("empty %s key", what)
		}
		if len(k) > maxFieldLen {
			return fmt.Errorf("%s key too long", what)
		}
		total += len(k) + len(v)
	}
	if total > maxBytes {
		return fmt.Errorf("%s too large (max %d bytes)", what, maxBytes)
	}
	return nil
}

func (s *Server) validateSpec(spec *pb.JobSpec) error {
	if spec == nil {
		return fmt.Errorf("missing spec")
	}
	if len(spec.Name) > maxNameLen {
		return fmt.Errorf("name too long (max %d)", maxNameLen)
	}
	if len(spec.Submitter) > maxFieldLen {
		return fmt.Errorf("submitter too long")
	}
	if spec.Package == nil || !blobs.ValidDigest(spec.Package.Digest) {
		return fmt.Errorf("package: missing or malformed digest")
	}
	if len(spec.Args) > maxArgs {
		return fmt.Errorf("too many args (max %d)", maxArgs)
	}
	n := 0
	for _, a := range spec.Args {
		n += len(a)
	}
	if n > maxArgsBytes {
		return fmt.Errorf("args too large (max %d bytes)", maxArgsBytes)
	}
	if err := checkStringMap("params", spec.Params, maxParams, maxParamsBytes); err != nil {
		return err
	}
	if err := checkStringMap("labels", spec.Labels, maxLabels, maxLabelsBytes); err != nil {
		return err
	}
	if len(spec.Inputs) > maxInputs {
		return fmt.Errorf("too many inputs (max %d)", maxInputs)
	}
	paths := make([]string, 0, len(spec.Inputs))
	for _, in := range spec.Inputs {
		if in == nil {
			return fmt.Errorf("nil input")
		}
		if in.Blob == nil && in.Shared == nil {
			return fmt.Errorf("input %q: needs a blob or a shared path", in.GetPath())
		}
		if in.Blob != nil && !blobs.ValidDigest(in.Blob.Digest) {
			return fmt.Errorf("input %q: missing or malformed digest", in.GetPath())
		}
		if in.Shared != nil {
			if err := validShared(in.Shared); err != nil {
				return fmt.Errorf("input %q: %v", in.Path, err)
			}
			if _, ok := pb.VerifyPolicy_name[int32(in.Verify)]; !ok {
				return fmt.Errorf("input %q: unknown verify policy %d", in.Path, in.Verify)
			}
			if in.Verify == pb.VerifyPolicy_VERIFY_FULL && in.Blob == nil {
				return fmt.Errorf("input %q: verify=full needs a digest (blob)", in.Path)
			}
		} else if in.Verify != pb.VerifyPolicy_VERIFY_AUTO {
			return fmt.Errorf("input %q: verify policy needs a shared path", in.Path)
		}
		if _, ok := pb.LazyMode_name[int32(in.Lazy)]; !ok {
			return fmt.Errorf("input %q: unknown lazy mode %d", in.Path, in.Lazy)
		}
		if in.Lazy == pb.LazyMode_LAZY_ON && in.Blob == nil {
			return fmt.Errorf("input %q: lazy needs a blob (a shared-only input has nothing to fetch on demand)", in.Path)
		}
		paths = append(paths, in.Path)
	}
	if err := checkPaths("inputs", paths); err != nil {
		return err
	}
	if c := spec.Checkpoint; c != nil {
		if c.Keep > 100 {
			return fmt.Errorf("checkpoint.keep %d is more than the limit of 100", c.Keep)
		}
		if c.EverySeconds > 0 && !c.Supported {
			return fmt.Errorf("checkpoint.every_seconds needs a package that declares checkpoint support")
		}
	}
	if r := spec.Requirements; r != nil {
		if len(r.Worker) > maxFieldLen {
			return fmt.Errorf("requirements.worker too long")
		}
		if r.CpuSlots > maxSlots {
			return fmt.Errorf("requirements.cpu_slots %d is more than the limit of %d", r.CpuSlots, maxSlots)
		}
		if err := checkStringMap("requirements.labels", r.Labels, maxLabels, maxLabelsBytes); err != nil {
			return err
		}
	}
	return nil
}

// validShared checks a shared-file locator: a logical share name and a relative path.
func validShared(sh *pb.SharedPath) error {
	if err := shares.ValidName(sh.Root); err != nil {
		return fmt.Errorf("shared root: %v", err)
	}
	if err := validRelPath(sh.Path); err != nil {
		return fmt.Errorf("shared path: %v", err)
	}
	if strings.ContainsRune(sh.Path, '\\') {
		return fmt.Errorf("shared path %q contains a backslash", truncate(sh.Path, 40))
	}
	if !utf8.ValidString(sh.Path) {
		return fmt.Errorf("shared path is not valid UTF-8")
	}
	return nil
}

func (s *Server) checkBlobs(spec *pb.JobSpec) error {
	refs := []*pb.BlobRef{spec.Package}
	optional := map[*pb.BlobRef]bool{}
	for _, in := range spec.Inputs {
		if in.Blob == nil {
			continue
		}
		refs = append(refs, in.Blob)
		if in.Shared != nil {
			optional[in.Blob] = true // may live only on the share: not required in the store
		}
	}
	var missing []string
	for _, r := range refs {
		size, err := s.tstore.Stat(r.Digest)
		if err != nil {
			if !optional[r] {
				missing = append(missing, r.Digest)
			}
			continue
		}
		s.tstore.touch(r.Digest)
		if r.Size != 0 && uint64(size) != r.Size {
			return status.Errorf(codes.InvalidArgument, "blob %s has size %d, spec says %d", r.Digest, size, r.Size)
		}
		r.Size = uint64(size) // workers decide lazy vs full download by size: never leave it unset
	}
	if len(missing) > 0 {
		if len(missing) > 5 {
			missing = append(missing[:5], "...")
		}
		return status.Errorf(codes.FailedPrecondition, "blobs not in the server store (upload with Blobs.Put first): %s", strings.Join(missing, ", "))
	}
	return nil
}

func newJobID(now time.Time) string {
	var b [3]byte
	rand.Read(b[:])
	return now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// ---- Jobs service ----

type jobsSvc struct {
	pb.UnimplementedJobsServer
	s *Server
}

func (j *jobsSvc) Submit(ctx context.Context, req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	return j.s.submit(req)
}
func (j *jobsSvc) Get(ctx context.Context, req *pb.JobRef) (*pb.JobInfo, error) { return j.s.get(req) }
func (j *jobsSvc) List(ctx context.Context, req *pb.ListRequest) (*pb.ListResponse, error) {
	return j.s.list(req)
}
func (j *jobsSvc) Cancel(ctx context.Context, req *pb.JobRef) (*pb.CancelResponse, error) {
	return j.s.cancel(req)
}
func (j *jobsSvc) SetPriority(ctx context.Context, req *pb.SetPriorityRequest) (*pb.SetPriorityResponse, error) {
	return j.s.setPriority(req)
}
func (j *jobsSvc) Workers(ctx context.Context, req *pb.WorkersRequest) (*pb.WorkersResponse, error) {
	return j.s.workersInfo(), nil
}
func (j *jobsSvc) Pause(ctx context.Context, req *pb.PauseRequest) (*pb.PauseResponse, error) {
	return j.s.pause(req)
}
func (j *jobsSvc) Resume(ctx context.Context, req *pb.JobRef) (*pb.PauseResponse, error) {
	return j.s.resume(req)
}
func (j *jobsSvc) Checkpoint(ctx context.Context, req *pb.CheckpointJobRequest) (*pb.CheckpointJobResponse, error) {
	return j.s.checkpointJob(ctx, req)
}
func (j *jobsSvc) Checkpoints(ctx context.Context, req *pb.JobRef) (*pb.CheckpointsResponse, error) {
	return j.s.listCheckpoints(req)
}
func (j *jobsSvc) Migrate(ctx context.Context, req *pb.MigrateRequest) (*pb.MigrateResponse, error) {
	return j.s.migrate(req)
}
func (j *jobsSvc) DrainWorker(ctx context.Context, req *pb.DrainWorkerRequest) (*pb.DrainWorkerResponse, error) {
	return j.s.drainWorker(req)
}
func (j *jobsSvc) Watch(req *pb.WatchRequest, stream pb.Jobs_WatchServer) error {
	return j.s.watch(req, stream)
}

func (s *Server) submit(req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	if err := s.validateSpec(req.GetSpec()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	spec := proto.Clone(req.Spec).(*pb.JobSpec)
	if err := s.checkBlobs(spec); err != nil {
		return nil, err
	}
	finalizeEta(spec)
	if spec.Limits == nil {
		spec.Limits = &pb.JobLimits{}
	}
	if spec.Limits.MaxOutputBytes == 0 {
		spec.Limits.MaxOutputBytes = s.cfg.DefaultMaxOutputBytes
	}
	if spec.Limits.MaxAttempts == 0 {
		spec.Limits.MaxAttempts = uint32(s.cfg.MaxAttempts)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, status.Error(codes.Unavailable, "server is shutting down")
	}
	now := s.now()
	var id string
	for {
		id = newJobID(now)
		if _, dup := s.jobs[id]; !dup {
			break
		}
	}
	j := &job{id: id, spec: spec, created: now, attempt: 1, maxAttempts: int(spec.Limits.MaxAttempts),
		priority: spec.Priority, notify: make(chan struct{})}
	s.jobs[id] = j
	s.order = append(s.order, j)
	s.priorLocked(j, "")
	if err := s.setStatusLocked(j, pb.JobStatus_QUEUED, "submitted", nil); err != nil {
		// Not durable: do not acknowledge a job that a crash would forget.
		s.removeQueue(j)
		delete(s.jobs, id)
		s.order = s.order[:len(s.order)-1]
		s.db.DeleteJobs([]string{id})
		return nil, status.Errorf(codes.Internal, "store job: %v", err)
	}
	return &pb.SubmitResponse{JobId: id}, nil
}

func (s *Server) get(req *pb.JobRef) (*pb.JobInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[req.GetJobId()]
	if j == nil {
		return nil, status.Errorf(codes.NotFound, "job %q not found", req.GetJobId())
	}
	return s.infoLocked(j, s.qposLocked(j)), nil
}

func (s *Server) qposLocked(j *job) uint32 {
	if j.status != pb.JobStatus_QUEUED {
		return 0
	}
	if s.cfg.SJFTiebreak {
		for i, q := range s.queueOrderLocked() {
			if q == j {
				return uint32(i + 1)
			}
		}
		return 0
	}
	if i := s.queueIndex(j); i >= 0 {
		return uint32(i + 1)
	}
	return 0
}

func (s *Server) list(req *pb.ListRequest) (*pb.ListResponse, error) {
	limit := int(req.GetLimit())
	if limit == 0 {
		limit = defaultListSize
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	want := map[pb.JobStatus]bool{}
	for _, st := range req.GetStatuses() {
		want[st] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &pb.ListResponse{}
	var qe map[*job]*pb.QueueEta
	if len(s.queue) > 0 && (len(want) == 0 || want[pb.JobStatus_QUEUED]) {
		qe = s.queueEtasLocked()
	}
	for i := len(s.order) - 1; i >= 0 && len(resp.Jobs) < limit; i-- {
		j := s.order[i]
		if len(want) > 0 && !want[effStatus(j)] {
			continue
		}
		if p := req.GetNamePrefix(); p != "" && !strings.HasPrefix(j.spec.Name, p) {
			continue
		}
		if qe == nil {
			qe = map[*job]*pb.QueueEta{} // no queued job in view: nothing to simulate
		}
		resp.Jobs = append(resp.Jobs, s.infoWithQueueEta(j, s.qposLocked(j), qe))
	}
	return resp, nil
}

func (s *Server) cancel(req *pb.JobRef) (*pb.CancelResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[req.GetJobId()]
	if j == nil {
		return nil, status.Errorf(codes.NotFound, "job %q not found", req.GetJobId())
	}
	switch {
	case isTerminal(j.status):
	case j.status == pb.JobStatus_QUEUED:
		s.finishCanceledLocked(j, "canceled by request")
	default:
		j.cancelReq = true
		s.persistLocked(j)
		if w := s.workers[j.workerID]; w != nil && w.sess != nil && !j.orphaned {
			s.send(w.sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{
				JobId: j.id, Attempt: j.attempt, Reason: "canceled by request"}}})
		}
		s.log.Info("cancel requested", "job", j.id, "status", j.status.String())
	}
	return &pb.CancelResponse{Status: j.status}, nil
}

// priorityEvent is the {"type":"priority_changed"} event of a job's log (`gpurun jobs get` shows the
// history from these).
type priorityEvent struct {
	Type   string `json:"type"`
	Old    int32  `json:"old"`
	New    int32  `json:"new"`
	Status string `json:"status"`
	Time   string `json:"time"`
}

func clampPriority(v int64) int32 {
	return int32(max(math.MinInt32, min(math.MaxInt32, v)))
}

// setPriority implements Jobs.SetPriority. A queued job is re-ordered at once; for a job that
// already left the queue only the stored priority changes (it is used if the job is re-queued).
func (s *Server) setPriority(req *pb.SetPriorityRequest) (*pb.SetPriorityResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[req.GetJobId()]
	if j == nil {
		return nil, status.Errorf(codes.NotFound, "job %q not found", req.GetJobId())
	}
	if isTerminal(j.status) {
		return nil, status.Errorf(codes.FailedPrecondition, "job %s already finished (%s): its priority can no longer change", j.id, j.status)
	}
	old := j.priority
	var next int32
	switch req.GetMode() {
	case pb.PriorityMode_PRIORITY_SET:
		next = req.GetValue()
	case pb.PriorityMode_PRIORITY_ADD:
		next = clampPriority(int64(old) + int64(req.GetValue()))
	case pb.PriorityMode_PRIORITY_TOP, pb.PriorityMode_PRIORITY_BOTTOM:
		// relative to the other queued jobs, so a job that is already first (or last) stays put
		var hi, lo int32
		n := 0
		for _, q := range s.queue {
			if q == j {
				continue
			}
			if n == 0 || q.priority > hi {
				hi = q.priority
			}
			if n == 0 || q.priority < lo {
				lo = q.priority
			}
			n++
		}
		next = old
		if n > 0 {
			if req.GetMode() == pb.PriorityMode_PRIORITY_TOP && old <= hi {
				next = clampPriority(int64(hi) + 1)
			}
			if req.GetMode() == pb.PriorityMode_PRIORITY_BOTTOM && old >= lo {
				next = clampPriority(int64(lo) - 1)
			}
		}
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unknown priority mode %d", req.GetMode())
	}
	if next != old {
		queued := j.status == pb.JobStatus_QUEUED
		if queued {
			s.removeQueue(j) // before the key changes: the queue is searched by it
		}
		j.priority = next
		if queued {
			s.insertQueue(j)
		}
		ev := priorityEvent{Type: "priority_changed", Old: old, New: next, Status: j.status.String(), Time: s.now().UTC().Format(time.RFC3339Nano)}
		js, _ := json.Marshal(ev)
		attempt := uint32(0)
		if j.offered {
			attempt = j.attempt
		}
		s.appendEventLocked(j, attempt, js)
		if err := s.persistLocked(j); err != nil {
			// not durable: undo, so memory never gets ahead of the database
			if queued {
				s.removeQueue(j)
			}
			j.priority = old
			if queued {
				s.insertQueue(j)
			}
			return nil, status.Errorf(codes.Internal, "store job: %v", err)
		}
		s.log.Info("priority changed", "job", j.id, "old", old, "new", next, "status", j.status.String())
		s.wake()
	}
	return &pb.SetPriorityResponse{OldPriority: old, NewPriority: next, Status: j.status, QueuePosition: s.qposLocked(j)}, nil
}

func (s *Server) workersInfo() *pb.WorkersResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &pb.WorkersResponse{}
	for _, w := range s.workers {
		wi := &pb.WorkerInfo{WorkerId: w.id, Name: w.name, Connected: w.sess != nil, Draining: w.noNewWork(), DrainMigrate: w.drainReq && w.drainMigrate}
		if w.caps != nil {
			c := proto.Clone(w.caps).(*pb.Capabilities)
			if w.avail != nil {
				c.Available = proto.Clone(w.avail).(*pb.Resources)
			}
			wi.Caps = c
		}
		if !w.connectedSince.IsZero() {
			wi.ConnectedSince = timestamppb.New(w.connectedSince)
		}
		if !w.lastSeen.IsZero() {
			wi.LastSeen = timestamppb.New(w.lastSeen)
		}
		v := w.slotView()
		wi.CpuSlotsTotal, wi.CpuSlotsFree = uint32(v.totalCPU), uint32(v.freeCPU)
		wi.GpuSlotsTotal, wi.GpuSlotsFree = uint32(v.totalGPU), uint32(v.freeGPU)
		for id, j := range w.running {
			wi.RunningJobIds = append(wi.RunningJobIds, id)
			if st := effStatus(j); st == pb.JobStatus_PAUSING || st == pb.JobStatus_PAUSED {
				wi.PausedJobIds = append(wi.PausedJobIds, id)
			}
			if j.mig != nil {
				wi.MigratingJobIds = append(wi.MigratingJobIds, id)
			}
		}
		sort.Strings(wi.MigratingJobIds)
		sort.Strings(wi.RunningJobIds)
		sort.Strings(wi.PausedJobIds)
		resp.Workers = append(resp.Workers, wi)
	}
	sort.Slice(resp.Workers, func(a, b int) bool {
		x, y := resp.Workers[a], resp.Workers[b]
		if x.Name != y.Name {
			return x.Name < y.Name
		}
		return x.WorkerId < y.WorkerId
	})
	return resp
}

func (s *Server) watch(req *pb.WatchRequest, stream pb.Jobs_WatchServer) error {
	s.mu.Lock()
	j := s.jobs[req.GetJobId()]
	s.mu.Unlock()
	if j == nil {
		return status.Errorf(codes.NotFound, "job %q not found", req.GetJobId())
	}
	ctx := stream.Context()
	after := req.GetFromSeq()
	for {
		s.mu.Lock()
		ch := j.notify
		terminal := isTerminal(j.status)
		total := j.events
		s.mu.Unlock()

		last, err := s.db.ReadEvents(j.id, after, func(ev store.Event) error {
			return stream.Send(&pb.JobEvent{JobId: j.id, Attempt: ev.Attempt, Seq: ev.Seq, Json: ev.JSON})
		})
		after = last
		if err != nil {
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			if errors.Is(err, store.ErrNotFound) {
				return status.Errorf(codes.NotFound, "job %q was deleted", j.id)
			}
			return status.Errorf(codes.Internal, "read events: %v", err)
		}
		if !req.GetFollow() {
			return nil
		}
		if terminal && after >= total {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-s.closingCh:
			return status.Error(codes.Unavailable, "server is shutting down")
		}
	}
}
