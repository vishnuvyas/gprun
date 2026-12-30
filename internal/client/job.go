package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
	"gpurun/internal/ckpt"
	"gpurun/internal/ctl"
	"gpurun/internal/events"
	"gpurun/internal/gpu"
	"gpurun/internal/node"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
	"gpurun/internal/runner"
	"gpurun/internal/shares"
	"gpurun/internal/slots"
	"gpurun/internal/vfs"
)

const (
	// DefaultMaxOutputBytes is the output cap when the spec sets none (DIST.md §2).
	DefaultMaxOutputBytes = 4 << 30
	downloadParallel      = 4
	eventFlushWait        = 5 * time.Second
)

// Staging retry policy (variables so tests can shorten them).
var (
	stageBackoffMin = time.Second
	stageBackoffMax = 30 * time.Second
	stageMaxFails   = 12
)

var jobIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type runEnd struct {
	ExitCode  float64 `json:"exit_code"`
	Reason    string  `json:"reason"`
	Error     string  `json:"error"`
	ElapsedMs float64 `json:"elapsed_ms"`
}

type job struct {
	w       *worker
	key     jobKey
	spec    *pb.JobSpec
	dir     string
	digests []string // package + inputs: protected from cache GC while the job lives

	ctx         context.Context // lifetime: only cancelled on hard stop / completion
	cancel      context.CancelFunc
	workCtx     context.Context // staging + run: cancelled by Cancel and shutdown
	workCancel  context.CancelFunc
	ph          atomic.Int32
	q           *eventQueue
	fwdDone     chan struct{}
	limitHit    atomic.Bool
	limitSize   atomic.Uint64
	alloc       *slots.Alloc // CPU/GPU slots held from accept until the job leaves w.jobs
	mu          sync.Mutex
	cancelWhy   string
	end         *runEnd
	forceExited bool
	lazy        *lazyJob        // nil until the inputs are planned
	prior       *pb.EtaEstimate // the server's runtime estimate for this job on this worker (JobOffer.eta_prior)

	// Pause/resume/checkpoint (DIST.md section 14).
	ctl          *ctl.Control
	ck           *ckptState
	resume       *pb.CheckpointRef // the checkpoint this attempt starts from, nil on a fresh start
	recP         atomic.Pointer[events.Recorder]
	ckptLimitHit atomic.Bool
}

func (j *job) phase() pb.JobPhase { return pb.JobPhase(j.ph.Load()) }

// assignment is what the job holds, in wire form.
func (j *job) assignment() *pb.SlotAssignment {
	if j.alloc == nil {
		return nil
	}
	a := &pb.SlotAssignment{}
	for _, c := range j.alloc.CPU {
		a.CpuSlots = append(a.CpuSlots, uint32(c))
	}
	if j.alloc.HasGPU() {
		g := uint32(j.alloc.GPUIndex)
		a.GpuIndex = &g
	}
	return a
}

// device is the GPU device of the job's GPU slot, nil when it holds none (the guest then has no
// gpu module). The job has exclusive use of it until its slots are released.
func (j *job) device() gpu.Device {
	if j.alloc == nil || !j.alloc.HasGPU() {
		return nil
	}
	return j.w.gpuDevs[j.alloc.GPUSlot()]
}

// needSlots is the slot demand of a spec: requirements.cpu_slots (0 = 1) and a GPU slot when the
// job needs a GPU.
func needSlots(spec *pb.JobSpec) (cpu int, gpu bool) {
	r := spec.GetRequirements()
	cpu = int(r.GetCpuSlots())
	if cpu < 1 {
		cpu = 1
	}
	return cpu, r.GetGpu()
}

// finish takes the job out of the worker's table and gives its slots back. It is the only place
// either happens, and it is idempotent, so every exit path (result sent, ack could not be sent,
// panic) can call it.
func (w *worker) finish(j *job) {
	w.mu.Lock()
	delete(w.jobs, j.key)
	w.mu.Unlock()
	j.alloc.Release()
}

func (j *job) requestCancel(reason string) {
	j.mu.Lock()
	if j.cancelWhy == "" {
		j.cancelWhy = reason
	}
	j.mu.Unlock()
	j.workCancel()
}

func (j *job) cancelReason() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancelWhy
}

func (j *job) hardStop() { j.cancel() }

func (j *job) setEnd(e *runEnd) {
	j.mu.Lock()
	j.end = e
	j.mu.Unlock()
}

func (j *job) getEnd() *runEnd {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.end
}

// ---------- offers ----------

func (w *worker) onOffer(s *session, o *pb.JobOffer) {
	if o == nil {
		return
	}
	ack := &pb.JobAck{JobId: o.JobId, Attempt: o.Attempt}
	j, existing, reason, busy := w.accept(o)
	if reason != "" {
		ack.Reason = reason
		ack.SlotsBusy = busy
		fc, fg := w.slots.Free()
		ack.FreeCpuSlots, ack.FreeGpuSlots = uint32(fc), uint32(fg)
		w.log.Info("rejecting offer", "job", o.JobId, "attempt", o.Attempt, "reason", reason, "slots_busy", busy)
	} else {
		ack.Accepted = true
	}
	sctx, cancel := context.WithTimeout(w.bg, 10*time.Second)
	err := s.send(sctx, &pb.WorkerMessage{Msg: &pb.WorkerMessage_JobAck{JobAck: ack}})
	cancel()
	if !ack.Accepted || existing {
		return
	}
	if err != nil {
		// The server never learned we took the job; do not run it.
		w.log.Warn("could not send job ack; dropping the job", "job", j.key, "err", err)
		w.finish(j)
		j.workCancel()
		j.cancel()
		return
	}
	w.log.Info("accepted job", "job", j.key.String(), "name", o.GetSpec().GetName())
	w.wg.Add(2)
	go func() { defer w.wg.Done(); w.forward(j) }()
	go func() { defer w.wg.Done(); w.runJob(j) }()
}

// accept validates the offer and reserves the job's slots. It returns the (new or existing) job,
// or a rejection reason; busy marks a rejection that is only because the slots are taken right
// now (the server re-queues such a job and retries soon). The worker's own slot table is the
// authority: an offer the server thought would fit is still refused if it does not, and the
// check-and-reserve is atomic under w.mu, so offers racing with completions or each other can
// never oversubscribe the worker.
func (w *worker) accept(o *pb.JobOffer) (j *job, existing bool, reason string, busy bool) {
	spec := o.GetSpec()
	switch {
	case !jobIDRE.MatchString(o.JobId):
		return nil, false, "invalid job id", false
	case o.Attempt == 0:
		return nil, false, "invalid attempt", false
	case spec == nil:
		return nil, false, "offer has no job spec", false
	}
	key := jobKey{o.JobId, o.Attempt}
	digests, reason := w.checkSpec(spec)
	if reason != "" {
		return nil, false, reason, false
	}
	if r := o.GetResumeFrom(); r != nil {
		if err := ckpt.ValidateRef(r); err != nil {
			return nil, false, "invalid resume_from checkpoint: " + err.Error(), false
		}
		need := uint64(0)
		for _, f := range r.Files {
			if !w.store.Has(f.Blob.Digest) {
				need += f.Blob.Size
			}
		}
		if free := node.Available(w.workDir).GetDiskFreeBytes(); need > 0 && free > 0 && need > free {
			return nil, false, fmt.Sprintf("insufficient disk for the checkpoint: %d bytes needed, %d free", need, free), false
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if old, ok := w.jobs[key]; ok {
		return old, true, "", false // duplicate offer: idempotent
	}
	if w.draining {
		return nil, false, "worker is draining", false
	}
	if w.stopping {
		return nil, false, "worker is shutting down", false
	}
	cpu, needGPU := needSlots(spec)
	alloc, err := w.slots.AcquireFit(cpu, needGPU, w.gpuFits(spec.GetRequirements()))
	if err != nil {
		var be *slots.BusyError
		return nil, false, err.Error(), errors.As(err, &be) && !be.Never
	}
	ctx, cancel := context.WithCancel(w.bg)
	wctx, wcancel := context.WithCancel(ctx)
	j = &job{
		w: w, key: key, spec: spec, digests: digests,
		dir: filepath.Join(w.jobsDir, fmt.Sprintf("%s-%d", key.id, key.attempt)),
		ctx: ctx, cancel: cancel, workCtx: wctx, workCancel: wcancel,
		q: newEventQueue(w.cfg.EventQueueSize), fwdDone: make(chan struct{}),
		alloc: alloc,
	}
	j.ph.Store(int32(pb.JobPhase_PHASE_STAGING))
	j.ctl, j.ck = ctl.New(), newCkptState()
	// Whatever changes the pause state (a PauseJob/ResumeJob message, the guest reaching a pause
	// point, an abandoned pause) is reported to the server from the Control's current state.
	j.ctl.Subscribe(func(e ctl.Event) {
		switch e.Kind {
		case ctl.EvPauseRequested, ctl.EvPaused, ctl.EvResumed, ctl.EvPauseCanceled:
			w.reportPause(j)
		}
	})
	j.prior = o.GetEtaPrior()
	if r := o.GetResumeFrom(); r != nil {
		j.resume = r
		j.digests = append(append([]string(nil), j.digests...), ckpt.AllDigests(r)...)
	}
	w.jobs[key] = j
	return j, false, "", false
}

// gpuFits restricts which GPU slot a job may get: with min_gpu_buffer_bytes, only adapters whose
// max buffer size is large enough.
func (w *worker) gpuFits(r *pb.Requirements) func(adapter int) bool {
	min := r.GetMinGpuBufferBytes()
	if min == 0 {
		return nil
	}
	return func(adapter int) bool {
		for _, g := range w.gpuInfo {
			if g.Index == adapter {
				return g.Info.MaxBufferSize >= min
			}
		}
		return false
	}
}

// checkSpec validates the spec and this worker's ability to run it. It returns the digests the
// job needs (package first).
func (w *worker) checkSpec(spec *pb.JobSpec) ([]string, string) {
	pk := spec.GetPackage()
	if pk == nil || !blobs.ValidDigest(pk.Digest) {
		return nil, "invalid package digest"
	}
	digests := []string{pk.Digest}
	need := uint64(0)
	if !w.store.Has(pk.Digest) {
		need += pk.Size
	}
	files := map[string]bool{}
	dirs := map[string]bool{}
	for _, in := range spec.Inputs {
		if in == nil || (in.Blob == nil && in.Shared == nil) {
			return nil, "input without a blob or shared path"
		}
		if err := vfs.ValidatePath(in.Path); err != nil {
			return nil, fmt.Sprintf("invalid input path %q: %v", in.Path, err)
		}
		if files[in.Path] {
			return nil, fmt.Sprintf("duplicate input path %q", in.Path)
		}
		files[in.Path] = true
		parts := strings.Split(in.Path, "/")
		for i := 1; i < len(parts); i++ {
			dirs[strings.Join(parts[:i], "/")] = true
		}
		haveShare := false
		if sh := in.Shared; sh != nil {
			if err := shares.ValidName(sh.Root); err != nil {
				return nil, fmt.Sprintf("input %q: %v", in.Path, err)
			}
			if err := vfs.ValidatePath(sh.Path); err != nil {
				return nil, fmt.Sprintf("invalid shared path %q for input %q: %v", sh.Path, in.Path, err)
			}
			if _, ok := pb.VerifyPolicy_name[int32(in.Verify)]; !ok {
				return nil, fmt.Sprintf("input %q: unknown verify policy %d", in.Path, in.Verify)
			}
			if in.Verify == pb.VerifyPolicy_VERIFY_FULL && in.Blob.GetDigest() == "" {
				return nil, fmt.Sprintf("input %q: verify=full needs a digest", in.Path)
			}
			haveShare = w.shares.Has(sh.Root)
			if !haveShare && in.Blob == nil {
				return nil, fmt.Sprintf("input %q needs share %q, which this worker does not have", in.Path, sh.Root)
			}
		}
		if in.Blob != nil {
			if !blobs.ValidDigest(in.Blob.Digest) {
				return nil, fmt.Sprintf("invalid digest for input %q", in.Path)
			}
			digests = append(digests, in.Blob.Digest)
			if !haveShare && !w.store.Has(in.Blob.Digest) && !w.wantLazy(in) {
				need += in.Blob.Size // a lazy input only needs the blocks it touches
			}
		}
	}
	for f := range files {
		if dirs[f] {
			return nil, fmt.Sprintf("input %q is both a file and a directory", f)
		}
	}

	req := spec.Requirements
	if req.GetGpu() && len(w.gpuDevs) == 0 {
		return nil, "job needs a GPU; this worker has none"
	}
	if cpu, _ := needSlots(spec); cpu > w.cpuSlots {
		return nil, fmt.Sprintf("job needs %d cpu slots; this worker has %d", cpu, w.cpuSlots)
	}
	if req != nil {
		static := w.static()
		if req.Worker != "" && req.Worker != w.name && req.Worker != w.id {
			return nil, "job is pinned to another worker"
		}
		for k, v := range req.Labels {
			if got, ok := w.cfg.Labels[k]; !ok || got != v {
				return nil, fmt.Sprintf("label %s=%s not satisfied", k, v)
			}
		}
		if c := static.GetTotal().GetCpuCores(); c > 0 && req.MinCpuCores > c {
			return nil, fmt.Sprintf("needs %d cpu cores, worker has %d", req.MinCpuCores, c)
		}
		if a := static.GetAbiVersion(); a > 0 && req.MinAbiVersion > a {
			return nil, fmt.Sprintf("needs ABI >= %d, worker implements %d", req.MinAbiVersion, a)
		}
		if req.MinGpuBufferBytes > 0 && !w.anyGPUFits(req.MinGpuBufferBytes) {
			return nil, "gpu buffer size requirement not met"
		}
		if req.MinMemoryBytes > 0 {
			if m := node.Available(w.workDir).GetMemoryBytes(); m > 0 && m < req.MinMemoryBytes {
				return nil, fmt.Sprintf("insufficient memory: %d available, %d required", m, req.MinMemoryBytes)
			}
		}
	}
	if need > 0 {
		if free := node.Available(w.workDir).GetDiskFreeBytes(); free > 0 && need > free {
			return nil, fmt.Sprintf("insufficient disk: %d bytes needed, %d free", need, free)
		}
	}
	return digests, ""
}

func (w *worker) static() *pb.Capabilities { return w.staticCaps }

func (w *worker) anyGPUFits(minBuffer uint64) bool {
	for _, g := range w.gpuInfo {
		if g.Info.MaxBufferSize >= minBuffer {
			return true
		}
	}
	return false
}

func (w *worker) onCancel(c *pb.Cancel) {
	if c == nil {
		return
	}
	w.mu.Lock()
	j := w.jobs[jobKey{c.JobId, c.Attempt}]
	w.mu.Unlock()
	if j == nil {
		w.log.Info("cancel for a job we are not running", "job", c.JobId, "attempt", c.Attempt)
		return
	}
	w.log.Info("cancelling job", "job", j.key.String(), "reason", c.Reason)
	j.requestCancel("canceled")
}

// ---------- events ----------

// forward streams a job's queued events to whichever session is current. It never affects the
// job: the queue absorbs (and drops under pressure) whatever it cannot send.
func (w *worker) forward(j *job) {
	defer close(j.fwdDone)
	var dead *session
	for {
		ev, ok := j.q.next(w.bg)
		if !ok {
			return
		}
		msg := &pb.WorkerMessage{Msg: &pb.WorkerMessage_Event{Event: &pb.JobEvent{
			JobId: j.key.id, Attempt: j.key.attempt, Seq: ev.seq, Json: ev.json,
		}}}
		for {
			s, err := w.waitSession(w.bg, dead)
			if err != nil {
				return
			}
			if s.send(w.bg, msg) == nil {
				break
			}
			dead = s
		}
	}
}

func (w *worker) sendState(j *job, ph pb.JobPhase) {
	j.ph.Store(int32(ph))
	if s := w.currentSession(); s != nil {
		fc, fg := w.slots.Free()
		s.trySend(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobState{JobState: &pb.JobState{
			JobId: j.key.id, Attempt: j.key.attempt, Phase: ph,
			Slots: j.assignment(), FreeCpuSlots: uint32(fc), FreeGpuSlots: uint32(fg),
		}}})
	}
}

// ---------- running a job ----------

func (w *worker) runJob(j *job) {
	defer w.finish(j) // whatever happens below, the slots are given back
	var res *pb.JobResult
	func() {
		defer func() {
			if r := recover(); r != nil {
				w.log.Error("panic running job", "job", j.key.String(), "panic", r)
				res = w.failure(j, "host_error", fmt.Errorf("internal error: %v", r), false)
			}
		}()
		res = w.process(j)
	}()
	j.q.close()
	res.EventsDropped = j.q.droppedCount()
	if err := w.spool.put(res); err != nil {
		w.log.Error("spooling result", "job", j.key.String(), "err", err)
	}
	w.startDelivery(res, j)
	w.finish(j)
	j.workCancel()
	j.cancel()
	w.log.Info("job finished", "job", j.key.String(), "reason", res.Reason, "exit", res.ExitCode, "outputs", len(res.Outputs))
	go w.gc()
}

func (w *worker) failure(j *job, reason string, err error, partial bool) *pb.JobResult {
	r := &pb.JobResult{JobId: j.key.id, Attempt: j.key.attempt, ExitCode: 1, Reason: reason, OutputsPartial: true}
	if err != nil {
		r.Error = err.Error()
	}
	if reason == "canceled" || reason == "worker_shutdown" {
		r.ExitCode = 130
	}
	return r
}

// canceledResult is the result of a job stopped before it ran.
func (w *worker) canceledResult(j *job) *pb.JobResult {
	reason := "canceled"
	if j.cancelReason() == "worker_shutdown" {
		reason = "worker_shutdown"
	}
	return w.failure(j, reason, errors.New("job cancelled before it started"), true)
}

func permanentBlobErr(err error) bool {
	if errors.Is(err, blobs.ErrNotFound) || errors.Is(err, blobs.ErrBadDigest) {
		return true
	}
	switch status.Code(err) {
	case codes.NotFound, codes.InvalidArgument:
		return true
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// download fetches the given blobs (those missing from the cache), retrying transient failures
// while the job is live. report, if non-nil, is called per fetched blob.
func (w *worker) download(j *job, digests []string, report func(string, int64, time.Duration)) error {
	backoff := stageBackoffMin
	fails := 0
	for {
		w.stageMu.RLock()
		err := blobs.DownloadAllReport(j.workCtx, w.blobsC, w.store, digests, downloadParallel, report)
		w.stageMu.RUnlock()
		if err == nil {
			return nil
		}
		if j.workCtx.Err() != nil {
			return j.workCtx.Err()
		}
		if permanentBlobErr(err) {
			return err
		}
		fails++
		limit := stageMaxFails
		if errors.Is(err, blobs.ErrDigestMismatch) {
			limit = 3
		}
		if fails >= limit {
			return fmt.Errorf("giving up after %d failed attempts: %w", fails, err)
		}
		w.log.Warn("blob download failed; retrying", "job", j.key.String(), "err", err, "in", backoff)
		if !sleepCtx(j.workCtx, jitter(backoff)) {
			return j.workCtx.Err()
		}
		if backoff *= 2; backoff > stageBackoffMax {
			backoff = stageBackoffMax
		}
	}
}

func (w *worker) process(j *job) *pb.JobResult {
	spec := j.spec
	w.sendState(j, pb.JobPhase_PHASE_STAGING)

	// Negotiate each input's source (cache, shared, stream), then fetch what must be streamed.
	plans, err := w.planInputs(j)
	if err != nil {
		if j.workCtx.Err() != nil {
			return w.canceledResult(j)
		}
		return w.failure(j, "host_error", err, true)
	}
	lz := w.newLazyJob(j)
	defer lz.close()
	if err := w.openLazy(j, plans, lz); err != nil {
		if j.workCtx.Err() != nil {
			return w.canceledResult(j)
		}
		return w.failure(j, "host_error", err, true)
	}
	j.lazy = lz
	if err := w.fetchStream(j, plans); err != nil {
		if j.workCtx.Err() != nil {
			return w.canceledResult(j)
		}
		return w.failure(j, "host_error", fmt.Errorf("fetching blobs: %w", err), true)
	}
	p, err := w.loadPackage(spec.Package.Digest)
	if err != nil {
		return w.failure(j, "host_error", err, true)
	}
	supported := p.Manifest.Checkpoint.Supported
	j.ck.mu.Lock()
	j.ck.supported = supported
	j.ck.mu.Unlock()
	if j.resume != nil && !supported {
		return w.failure(j, "host_error", errors.New("the job resumes from a checkpoint but the package does not declare checkpoint support"), true)
	}
	if j.device() == nil && !supported {
		// Without a GPU slot the guest has no gpu module and would only trap at instantiation:
		// say what is wrong instead. (A checkpoint-capable package gets the module without a device.)
		if uses, _ := pkg.ImportsModule(p.Wasm, "gpu"); uses {
			return w.failure(j, "host_error", errors.New("the guest imports the gpu module but the job holds no GPU slot: submit it with requirements.gpu (gpurun submit --require-gpu)"), true)
		}
	}
	if j.workCtx.Err() != nil {
		return w.canceledResult(j)
	}

	// Per-job limits override a COPY of the manifest's.
	m := *p.Manifest
	lim := spec.GetLimits()
	if v := lim.GetTimeoutSeconds(); v > 0 {
		m.Limits.TimeoutSeconds = int(v)
	}
	if v := lim.GetHeartbeatTimeoutSeconds(); v > 0 {
		m.Limits.HeartbeatTimeoutSeconds = int(v)
	}
	if v := lim.GetMaxCheckpointBytes(); v > 0 {
		m.Limits.MaxCheckpointBytes = int64(v)
	}
	p2 := *p
	p2.Manifest = &m
	maxOut := lim.GetMaxOutputBytes()
	if maxOut == 0 {
		maxOut = DefaultMaxOutputBytes
	}

	jobDoc := vfs.JobDoc{
		JobID: j.key.id, Name: spec.Name, Attempt: int(j.key.attempt), Args: spec.Args,
		Params: spec.Params, Labels: spec.Labels, Submitter: spec.Submitter,
		Limits: vfs.Limits{
			TimeoutSeconds: uint32(m.Limits.TimeoutSeconds), HeartbeatTimeoutSeconds: uint32(m.Limits.HeartbeatTimeoutSeconds),
			MaxOutputBytes: maxOut,
		},
	}
	var ckptFiles []vfs.CkptFile
	minInterval := time.Duration(m.Checkpoint.MinIntervalSeconds) * time.Second
	if supported {
		jobDoc.Checkpoint = &vfs.CheckpointDoc{MaxBytes: uint64(m.Limits.MaxCheckpointBytes),
			MinIntervalSeconds: uint32(m.Checkpoint.MinIntervalSeconds), EverySeconds: spec.GetCheckpoint().GetEverySeconds()}
	}
	if r := j.resume; r != nil {
		jobDoc.Resume = &vfs.ResumeDoc{CheckpointID: r.CheckpointId, Seq: r.Seq, Step: r.Step}
		if len(r.Meta) > 0 {
			jobDoc.Resume.Meta = r.Meta
		}
		for _, f := range r.Files {
			ckptFiles = append(ckptFiles, vfs.CkptFile{Path: f.Path, Digest: f.Blob.Digest})
		}
	}
	w.stageMu.RLock()
	layout, err := vfs.Prepare(vfs.Spec{
		Dir:       j.dir,
		Job:       jobDoc,
		Node:      w.nodeDoc(j),
		Inputs:    vfsInputs(plans),
		Store:     w.store,
		CkptFiles: ckptFiles,
		CkptStore: w.store,
	})
	w.stageMu.RUnlock()
	if err != nil {
		return w.failure(j, "host_error", fmt.Errorf("preparing guest filesystem: %w", err), true)
	}
	defer func() {
		layout.Close()
		os.RemoveAll(j.dir)
	}()
	for i, st := range layout.Staged {
		if i < len(plans) {
			plans[i].staged = st.Mode
		}
	}
	if j.workCtx.Err() != nil {
		return w.canceledResult(j)
	}

	// Run log + live tap.
	rec, rerr := events.OpenAt(w.logsDir, fmt.Sprintf("%s-%d", j.key.id, j.key.attempt), time.Now())
	if rerr != nil {
		w.log.Error("opening run log; live events disabled for this job", "job", j.key.String(), "err", rerr)
	} else {
		rec.SetSink(func(line []byte) {
			if eventType(line) == "run_end" {
				var e runEnd
				if json.Unmarshal(line, &e) == nil {
					j.setEnd(&e)
				}
			}
			j.q.push(line)
		})
		w.emitInputSources(j, rec, plans)
		j.recP.Store(rec)
		if r := j.resume; r != nil {
			rec.Emit("resume_from", map[string]any{"checkpoint_id": r.CheckpointId, "checkpoint_seq": r.Seq, "step": r.Step,
				"from_attempt": r.Attempt, "bytes": r.TotalSize, "files": len(r.Files)})
		}
	}
	stopCkpt := func(time.Duration) {}
	if supported {
		stopCkpt = w.ckptSetup(j, layout.CkptDir(), uint64(m.Limits.MaxCheckpointBytes), rec, minInterval)
	}

	w.sendState(j, pb.JobPhase_PHASE_RUNNING)
	w.reportPause(j) // a pause requested while the job was staging takes effect at the first host call
	runCtx, runCancel := context.WithCancel(j.workCtx)
	var wd sync.WaitGroup
	if len(lz.inputs) > 0 {
		// A fatal lazy read error stops the run (fail fast); stats are reported while it runs.
		wd.Add(1)
		go func() {
			defer wd.Done()
			select {
			case <-lz.failCh:
				runCancel()
			case <-runCtx.Done():
			}
		}()
		if rec != nil {
			wd.Add(1)
			go func() { defer wd.Done(); lz.statsLoop(runCtx, rec) }()
		}
	}
	if supported && m.Limits.MaxCheckpointBytes > 0 {
		// /ckpt may hold a new checkpoint next to the previous one while it is being written, so the
		// hard stop is twice the commit-time limit.
		wd.Add(1)
		go func() {
			defer wd.Done()
			hard := uint64(m.Limits.MaxCheckpointBytes) * 2
			t := time.NewTicker(w.cfg.OutputPollInterval)
			defer t.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-t.C:
					if ckpt.DirSize(layout.CkptDir()) > hard {
						j.ckptLimitHit.Store(true)
						runCancel()
						return
					}
				}
			}
		}()
	}
	wd.Add(1)
	go func() {
		defer wd.Done()
		layout.WatchOutput(runCtx, maxOut, w.cfg.OutputPollInterval, func(size uint64) {
			j.limitSize.Store(size)
			j.limitHit.Store(true)
			runCancel()
		})
	}()
	start := time.Now()
	tr := w.startEta(j)
	code, runErr := runner.Run(runCtx, &p2, j.device(), runner.Config{
		Rec:              rec,
		OnProgress:       tr.observe,
		OnGuestStart:     tr.guestStarted,
		Control:          j.ctl,
		Slots:            j.slotsRecord(),
		CompilationCache: w.wasmCache,
		FS:               layout.FS,
		ForceExit:        func(c int) { w.onForceExit(j, c) },
		// Bytes of a lazy input arriving count as liveness for the heartbeat watchdog.
		Liveness: lz.liveness,
		// A blocked lazy read gives up when the run is torn down (timeout, watchdog stall, cancel).
		OnRunContext: func(ctx context.Context) { context.AfterFunc(ctx, lz.cancel) },
	}, io.Discard, io.Discard, spec.Args)
	elapsed := time.Since(start)
	active, marks := tr.finish()
	runCancel()
	wd.Wait()
	if len(lz.inputs) > 0 && lz.failure() == nil && j.workCtx.Err() == nil {
		lz.finish(j.workCtx) // whole-file sha256 + promotion of fully present inputs
	}
	if rec != nil {
		lz.emitStats(rec, true)
		rec.SetSink(nil)
		rec.Close()
	}
	wait := ckptUploadWait // the last checkpoint is worth a moment unless the job was torn down
	stopped := code == ctl.ExitStopped && j.ctl.StopEverRequested() && supported
	switch {
	case stopped && j.workCtx.Err() == nil:
		// Stopped for migration (or the worker's shutdown): the final checkpoint is the job's only
		// progress, so give its upload a long time. The guest has ended: say so.
		wait = w.cfg.StopUploadWait
		if w.isStopping() && w.cfg.ShutdownGrace < wait {
			wait = w.cfg.ShutdownGrace
		}
		w.sendState(j, pb.JobPhase_PHASE_UPLOADING)
	case j.workCtx.Err() != nil:
		wait = 2 * time.Second
	}
	stopCkpt(wait)

	reason, errStr := w.decideReason(j, code, runErr)
	if f := lz.failure(); f != nil && j.cancelReason() == "" {
		// The guest saw an I/O error (or was stopped because of it): the real cause is the host's.
		reason, errStr = "host_error", f.text()
		if code == 0 {
			code = 1
		}
	}
	res := &pb.JobResult{
		JobId: j.key.id, Attempt: j.key.attempt, ExitCode: int32(code), Reason: reason, Error: errStr,
		ElapsedMs: uint64(elapsed.Milliseconds()),
		ActiveMs:  uint64(active.Milliseconds()), Node: w.etaNode(j), Marks: marks,
	}
	if reason == "ok" {
		res.ExitCode = 0
	}
	if reason == "stopped" {
		// Not a result: the attempt stopped on request. Its outputs are of no use (the next attempt
		// resumes from the checkpoint); what the server needs is the final checkpoint.
		res.OutputsPartial = true
		res.Checkpoint, res.CheckpointSeq = j.finalCheckpoint()
		return res
	}

	// Collect and store the outputs (whatever the outcome).
	w.sendState(j, pb.JobPhase_PHASE_UPLOADING)
	outs, cerr := layout.Collect(vfs.CollectLimits{MaxBytes: maxOut})
	if cerr != nil {
		msg := fmt.Sprintf("collecting outputs: %v", cerr)
		cr := "host_error"
		if errors.Is(cerr, vfs.ErrOutput) && (strings.Contains(cerr.Error(), "exceeds") || strings.Contains(cerr.Error(), "more than")) {
			cr = "output_limit"
		}
		if res.Reason == "ok" || res.Reason == "canceled" && cr == "output_limit" {
			res.Reason, res.ExitCode = cr, 1
		}
		if res.Error == "" {
			res.Error = msg
		} else {
			res.Error += "; " + msg
		}
		outs = nil
	}
	w.stageMu.RLock()
	for _, o := range outs {
		d, n, err := w.store.PutFile(o.Abs)
		if err != nil {
			w.stageMu.RUnlock()
			res.Outputs = nil
			res.OutputsPartial = true
			if res.Reason == "ok" {
				res.Reason, res.ExitCode = "host_error", 1
			}
			res.Error = strings.TrimPrefix(res.Error+"; storing output "+o.Path+": "+err.Error(), "; ")
			return res
		}
		res.Outputs = append(res.Outputs, &pb.OutputFile{Path: o.Path, Blob: &pb.BlobRef{Digest: d, Size: uint64(n)}})
	}
	w.stageMu.RUnlock()
	res.OutputsPartial = res.Reason != "ok"
	return res
}

func (w *worker) loadPackage(digest string) (*pkg.Package, error) {
	w.stageMu.RLock()
	defer w.stageMu.RUnlock()
	r, err := w.store.Open(digest)
	if err != nil {
		return nil, fmt.Errorf("opening package blob: %w", err)
	}
	defer r.Close()
	p, err := pkg.ReadFrom(bufio.NewReaderSize(r, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("invalid package: %w", err)
	}
	return p, nil
}

// decideReason turns the runner's (code, err) and its run_end event into the wire reason.
func (w *worker) decideReason(j *job, code int, runErr error) (reason, errStr string) {
	if e := j.getEnd(); e != nil {
		reason, errStr = e.Reason, e.Error
	}
	if reason == "" {
		switch {
		case code == 0 && runErr == nil:
			reason = "ok"
		case code == 124:
			reason = "timeout"
		case code == 125:
			reason = "heartbeat_timeout"
		case code == 70:
			reason = "gpu_error"
		case runErr != nil && code == 130:
			reason = "interrupted"
		case runErr != nil:
			reason = "guest_trap"
		default:
			reason = "guest_exit"
		}
	}
	if errStr == "" && runErr != nil {
		errStr = runErr.Error()
	}
	// A cancel (or shutdown) also unblocks the guest's host calls, in particular a blocked lazy read,
	// which fail; the guest may then exit on that I/O error before the runner notices the cancelled
	// context. Which of the two the runner reports is a race, but the cause is the cancel.
	if (reason == "guest_exit" || reason == "guest_trap") && j.workCtx.Err() != nil && j.cancelReason() != "" {
		reason, errStr = "interrupted", ""
	}
	if reason == "interrupted" {
		reason = "canceled"
		if j.cancelReason() == "worker_shutdown" {
			reason = "worker_shutdown"
		}
	}
	if j.ckptLimitHit.Load() && (reason == "canceled" || reason == "ok") {
		reason = "output_limit"
		errStr = "the checkpoint directory /ckpt grew beyond twice max_checkpoint_bytes"
		if code == 0 {
			code = 1
		}
	}
	if j.limitHit.Load() && (reason == "canceled" || reason == "ok") {
		reason = "output_limit"
		errStr = fmt.Sprintf("job output exceeded the limit (%d bytes seen)", j.limitSize.Load())
		if code == 0 {
			code = 1
		}
	}
	return reason, errStr
}

// slotsRecord is what run_start records about the job's slots.
func (j *job) slotsRecord() map[string]any {
	m := map[string]any{"cpu": j.alloc.CPU, "cpu_total": j.w.cpuSlots}
	if j.alloc.HasGPU() {
		m["gpu_index"] = j.alloc.GPUIndex
		m["gpu_name"] = j.w.gpuInfo[j.alloc.GPUSlot()].Info.Name
	}
	return m
}

// onForceExit runs when the runner is about to terminate the process because a guest is stuck
// inside a host call: persist the result so it is delivered after the restart.
func (w *worker) onForceExit(j *job, code int) {
	res := &pb.JobResult{JobId: j.key.id, Attempt: j.key.attempt, ExitCode: int32(code), Reason: "heartbeat_timeout", OutputsPartial: true,
		EventsDropped: j.q.droppedCount()}
	if e := j.getEnd(); e != nil {
		res.Reason, res.Error = e.Reason, e.Error
		res.ElapsedMs = uint64(e.ElapsedMs)
	}
	if err := w.spool.put(res); err != nil {
		w.log.Error("spooling forced-exit result", "err", err)
	}
	w.forceExit(code)
}

// nodeDoc is /node/info.json for job j: the machine, the CPU slots the job reserved and, when it
// holds a GPU slot, the GPU of that slot (with its adapter index).
func (w *worker) nodeDoc(j *job) vfs.NodeDoc {
	c := w.static()
	d := vfs.NodeDoc{
		Name: w.name, Hostname: c.Hostname, OS: c.Os, Arch: c.Arch,
		CPUCores: c.GetTotal().GetCpuCores(), MemoryBytes: c.GetTotal().GetMemoryBytes(),
		ABIVersion: c.AbiVersion, Version: w.cfg.Version, Labels: w.cfg.Labels,
		CPUSlots: uint32(len(j.alloc.CPU)), CPUSlotIDs: append([]int(nil), j.alloc.CPU...),
	}
	if j.alloc.HasGPU() {
		g := w.gpuInfo[j.alloc.GPUSlot()].Info
		d.GPU = &vfs.GPUDoc{
			Index: j.alloc.GPUIndex,
			Name:  g.Name, Vendor: g.Vendor, Backend: g.Backend, DeviceType: g.DeviceType, Driver: g.Driver,
			MaxBufferSize: g.MaxBufferSize, MaxStorageBindingSize: g.MaxStorageBindingSize,
			MaxInvocationsPerWorkgroup: g.MaxInvocationsPerWorkgroup,
		}
	}
	return d
}

// ---------- results ----------

type delivery struct {
	key  jobKey
	res  *pb.JobResult
	job  *job // nil for results recovered from the spool
	acks chan *pb.ResultAck
}

func (w *worker) startDelivery(res *pb.JobResult, j *job) {
	k := keyOf(res)
	d := &delivery{key: k, res: res, job: j, acks: make(chan *pb.ResultAck, 4)}
	w.mu.Lock()
	if _, dup := w.deliveries[k]; dup {
		w.mu.Unlock()
		return
	}
	w.deliveries[k] = d
	w.mu.Unlock()
	w.wg.Add(1)
	go func() { defer w.wg.Done(); w.deliver(d) }()
}

func (w *worker) onResultAck(a *pb.ResultAck) {
	if a == nil {
		return
	}
	w.mu.Lock()
	d := w.deliveries[jobKey{a.JobId, a.Attempt}]
	w.mu.Unlock()
	if d == nil {
		return
	}
	select {
	case d.acks <- a:
	default:
	}
}

// deliver gets one result acknowledged: upload the outputs the server lacks, send the result,
// wait for the ack, and start over after a session loss or a "missing digests" ack.
func (w *worker) deliver(d *delivery) {
	var dead *session
	backoff := 500 * time.Millisecond
	for {
		s, err := w.waitSession(w.bg, dead)
		if err != nil {
			return
		}
		if !w.ensureUploaded(d) {
			select {
			case <-s.done:
				dead = s
			case <-w.bg.Done():
				return
			case <-time.After(jitter(backoff)):
			}
			if backoff *= 2; backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
			continue
		}
		if d.job != nil { // events first, so the server sees them before the result
			select {
			case <-d.job.fwdDone:
			case <-s.done:
			case <-w.bg.Done():
				return
			case <-time.After(eventFlushWait):
			}
		}
		if s.send(w.bg, &pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: d.res}}) != nil {
			dead = s
			continue
		}
		select {
		case a := <-d.acks:
			if a.Accepted {
				w.completeDelivery(d)
				return
			}
			w.log.Info("server lacks output blobs; re-uploading", "job", d.key.String(), "missing", len(a.MissingDigests))
			if !sleepCtx(w.bg, jitter(backoff)) {
				return
			}
			if backoff *= 2; backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		case <-s.done:
			dead = s
		case <-w.bg.Done():
			return
		}
	}
}

// ensureUploaded makes sure the server has every output blob. Outputs that vanished from the
// local store cannot be recovered: they are dropped from the result (marked partial).
func (w *worker) ensureUploaded(d *delivery) bool {
	var digs []string
	kept := d.res.Outputs[:0:0]
	for _, o := range d.res.Outputs {
		if !w.store.Has(o.GetBlob().GetDigest()) {
			w.log.Error("output blob missing from the local store; dropping it from the result", "job", d.key.String(), "path", o.Path)
			d.res.OutputsPartial = true
			continue
		}
		kept = append(kept, o)
		digs = append(digs, o.Blob.Digest)
	}
	if len(kept) != len(d.res.Outputs) {
		d.res.Outputs = kept
		w.spool.put(d.res)
	}
	if err := blobs.UploadMissing(w.bg, w.blobsC, w.store, digs, downloadParallel); err != nil {
		if w.bg.Err() == nil {
			w.log.Warn("uploading outputs", "job", d.key.String(), "err", err)
		}
		return false
	}
	return true
}

func (w *worker) completeDelivery(d *delivery) {
	w.spool.remove(d.key)
	w.mu.Lock()
	delete(w.deliveries, d.key)
	w.mu.Unlock()
	if d.job != nil {
		os.RemoveAll(d.job.dir)
	}
	w.log.Info("result acknowledged", "job", d.key.String())
	w.checkDrained()
	go w.gc()
}
