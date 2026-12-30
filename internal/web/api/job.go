package api

import (
	"math"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

// JobRow is the table row of a job (WEB.md section 4).
type JobRow struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Package       string     `json:"package"`
	Type          string     `json:"type"`   // cpu | gpu
	Status        string     `json:"status"` // queued | running | paused | succeeded | failed | canceled
	Phase         string     `json:"phase"`
	Attempt       uint32     `json:"attempt"`
	Priority      int32      `json:"priority"`
	QueuePosition *uint32    `json:"queue_position"`
	QueueReason   *string    `json:"queue_reason"`
	SubmittedAt   string     `json:"submitted_at"`
	StartedAt     *string    `json:"started_at"`
	EndedAt       *string    `json:"ended_at"`
	QueueWaitS    *float64   `json:"queue_wait_s"`
	DurationS     *float64   `json:"duration_s"`
	Worker        *WorkerRef `json:"worker"`
	ExitCode      *int32     `json:"exit_code"`
	Reason        *string    `json:"reason"`
	Error         *string    `json:"error"`
	CPUSlots      uint32     `json:"cpu_slots"`
	GPU           bool       `json:"gpu"`
	InputBytes    uint64     `json:"input_bytes"`
	OutputBytes   *uint64    `json:"output_bytes"`
	Progress      *float64   `json:"progress"`
	ETA           *JobETA    `json:"eta"`
	Checkpoints   int        `json:"checkpoints"`
	Migrations    int        `json:"migrations"`
}

type WorkerRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type JobETA struct {
	RemainingS *float64 `json:"remaining_s"`
	StartInS   *float64 `json:"start_in_s"`
	Basis      *string  `json:"basis"`
	Confidence *string  `json:"confidence"`
}

// StatusOf maps a server job status (and migration state) to the row's status and phase words.
// Staging, offered and uploading are phases of status "running"; a requested pause that the guest has
// not reached yet is phase "pausing" of status "running".
func StatusOf(st pb.JobStatus, mig *pb.MigrationInfo) (status, phase string) {
	switch st {
	case pb.JobStatus_QUEUED:
		if mig.GetState() == pb.MigrationState_MIGRATION_HANDOFF {
			return "queued", "handoff"
		}
		return "queued", "queued"
	case pb.JobStatus_OFFERED:
		return "running", "offered"
	case pb.JobStatus_STAGING:
		return "running", "staging"
	case pb.JobStatus_RUNNING:
		if s := mig.GetState(); s == pb.MigrationState_MIGRATION_STOPPING || s == pb.MigrationState_MIGRATION_KILLING {
			return "running", "stopping"
		}
		return "running", "running"
	case pb.JobStatus_UPLOADING:
		return "running", "uploading"
	case pb.JobStatus_PAUSING:
		return "running", "pausing"
	case pb.JobStatus_PAUSED:
		return "paused", "paused"
	case pb.JobStatus_SUCCEEDED:
		return "succeeded", "succeeded"
	case pb.JobStatus_FAILED:
		return "failed", "failed"
	case pb.JobStatus_CANCELED:
		return "canceled", "canceled"
	}
	return "queued", "queued"
}

// IsActiveStatus is true for statuses where a worker holds the job (OFFERED..UPLOADING, pause states).
func IsActiveStatus(st pb.JobStatus) bool {
	switch st {
	case pb.JobStatus_OFFERED, pb.JobStatus_STAGING, pb.JobStatus_RUNNING, pb.JobStatus_UPLOADING, pb.JobStatus_PAUSING, pb.JobStatus_PAUSED:
		return true
	}
	return false
}

// IsTerminalStatus is true for succeeded/failed/canceled.
func IsTerminalStatus(st pb.JobStatus) bool {
	return st == pb.JobStatus_SUCCEEDED || st == pb.JobStatus_FAILED || st == pb.JobStatus_CANCELED
}

// RowFromInfo builds the row of a job from its JobInfo (spec attached in info.Spec or passed as
// spec), the id of the worker it is on (or was last on) and the current time. It reads, never
// modifies, its arguments.
func RowFromInfo(info *pb.JobInfo, spec *pb.JobSpec, workerID string, now time.Time) JobRow {
	if spec == nil {
		spec = info.GetSpec()
	}
	status, phase := StatusOf(info.GetStatus(), info.GetMigration())
	r := JobRow{
		ID: info.GetJobId(), Name: spec.GetName(), Package: store.PackageName(spec),
		Type: "cpu", Status: status, Phase: phase, Attempt: info.GetAttempts(), Priority: info.GetPriority(),
		CPUSlots: max(1, spec.GetRequirements().GetCpuSlots()), GPU: store.NeedsGPU(spec),
		Checkpoints: checkpointCount(info), Migrations: migrationCount(info),
	}
	if r.GPU {
		r.Type = "gpu"
	}
	if r.Name == "" {
		r.Name = r.ID
	}
	created := tsOrZero(info.GetCreated())
	started, finished := tsOrZero(info.GetStarted()), tsOrZero(info.GetFinished())
	r.SubmittedAt = Time(created)
	r.StartedAt, r.EndedAt = TimeP(started), TimeP(finished)

	if q := info.GetQueuePosition(); q > 0 && info.GetStatus() == pb.JobStatus_QUEUED {
		r.QueuePosition = &q
	}
	r.QueueReason = SNil(info.GetQueueReason())

	// Queue wait: until the job started; for jobs still waiting (or that ended without ever starting)
	// the wait so far.
	switch {
	case !started.IsZero():
		r.QueueWaitS = F(secs(started.Sub(created)))
	case !finished.IsZero():
		r.QueueWaitS = F(secs(finished.Sub(created)))
	case status == "queued":
		r.QueueWaitS = F(secs(now.Sub(created)))
	}
	// Duration: ACTIVE time where known (guest running, not paused/staging/uploading), else wall time
	// since the job started.
	live := info.GetEta().GetLive()
	switch {
	case IsTerminalStatus(info.GetStatus()):
		if a := info.GetEta().GetActualActiveS(); a > 0 {
			r.DurationS = F(a)
		} else if !started.IsZero() && !finished.IsZero() {
			r.DurationS = F(secs(finished.Sub(started)))
		}
	case live != nil && live.ElapsedActiveS > 0:
		r.DurationS = F(live.ElapsedActiveS)
	case !started.IsZero():
		r.DurationS = F(secs(now.Sub(started)))
	}
	if workerID != "" || info.GetWorkerName() != "" {
		r.Worker = &WorkerRef{ID: workerID, Name: info.GetWorkerName()}
		if r.Worker.ID == "" {
			r.Worker.ID = r.Worker.Name
		}
	}
	if IsTerminalStatus(info.GetStatus()) {
		ec := info.GetExitCode()
		r.ExitCode = &ec
		o := uint64(0)
		for _, f := range info.GetOutputs() {
			o += f.GetBlob().GetSize()
		}
		r.OutputBytes = &o
	}
	r.Reason, r.Error = SNil(info.GetReason()), SNil(info.GetError())
	r.InputBytes = inputBytes(spec)
	if live != nil && live.HasFraction && !IsTerminalStatus(info.GetStatus()) && status != "queued" {
		p := math.Min(1, math.Max(0, live.Fraction))
		r.Progress = &p
	}
	r.ETA = etaOf(info, status, now)
	return r
}

func tsOrZero(t *timestamppb.Timestamp) time.Time {
	if t == nil || !t.IsValid() {
		return time.Time{}
	}
	return t.AsTime()
}

func secs(d time.Duration) float64 {
	if d < 0 {
		return 0
	}
	return math.Round(d.Seconds()*1000) / 1000
}

func inputBytes(spec *pb.JobSpec) uint64 {
	if n := spec.GetEta().GetInputBytes(); n > 0 {
		return n
	}
	var n uint64
	for _, in := range spec.GetInputs() {
		n += in.GetBlob().GetSize()
	}
	return n
}

// checkpointCount is the number of checkpoints the job has taken (the highest seq, as seqs continue
// across attempts; the server keeps only the newest few records).
func checkpointCount(info *pb.JobInfo) int {
	var n uint64
	for _, c := range info.GetCheckpoints() {
		n = max(n, c.GetSeq())
	}
	return int(n)
}

// migrationCount counts completed moves to another worker plus one in flight.
func migrationCount(info *pb.JobInfo) int {
	n := 0
	for _, a := range info.GetAttemptHistory() {
		if a.GetEndReason() == "migrated" {
			n++
		}
	}
	if m := info.GetMigration(); m != nil && m.State != pb.MigrationState_MIGRATION_NONE {
		n++
	}
	return n
}

func etaOf(info *pb.JobInfo, status string, now time.Time) *JobETA {
	e := info.GetEta()
	if e == nil {
		return nil
	}
	switch status {
	case "queued":
		q := e.GetQueue()
		if q == nil || !q.Known {
			return nil
		}
		age := 0.0
		if q.Computed != nil {
			age = math.Max(0, now.Sub(q.Computed.AsTime()).Seconds())
		}
		out := &JobETA{StartInS: F(math.Max(0, q.StartP50S-age)), Basis: SNil(q.Basis), Confidence: SNil(q.Confidence)}
		if q.FinishKnown {
			out.RemainingS = F(math.Max(0, q.FinishP50S-age))
		}
		return out
	case "running", "paused":
		if l := e.GetLive(); l != nil && l.RemainingKnown {
			age := 0.0
			if l.Reported != nil && status == "running" {
				age = math.Max(0, now.Sub(l.Reported.AsTime()).Seconds())
			}
			return &JobETA{RemainingS: F(math.Max(0, l.RemainingP50S-age)), Basis: SNil(l.Basis), Confidence: SNil(e.GetPrior().GetConfidence())}
		}
		if p := e.GetPrior(); p != nil && p.Known && info.GetStarted() != nil {
			el := e.GetLive().GetElapsedActiveS()
			if el == 0 {
				el = now.Sub(info.GetStarted().AsTime()).Seconds()
			}
			return &JobETA{RemainingS: F(math.Max(0, p.P50Seconds-el)), Basis: S("prior"), Confidence: SNil(p.Confidence)}
		}
	}
	return nil
}

// ---- job detail ----

// JobDetail is GET /api/v1/jobs/{id}.
type JobDetail struct {
	Job      JobRow        `json:"job"`
	Spec     SpecView      `json:"spec"`
	Attempts []AttemptView `json:"attempts"`
	Metrics  Metrics       `json:"metrics"`
	Events   []EventView   `json:"events"`
	Preview  Preview       `json:"preview"`
	// Additions beyond the contract.
	EventsTotal     uint64 `json:"events_total"`     // stored events of the job (log lines included)
	EventsTruncated bool   `json:"events_truncated"` // `events` shows only the lifecycle subset, capped
}

type SpecView struct {
	Args         []string          `json:"args"`
	Params       map[string]string `json:"params"`
	Inputs       []InputView       `json:"inputs"`
	InputsTotal  int               `json:"inputs_total"`
	Limits       LimitsView        `json:"limits"`
	Requirements ReqView           `json:"requirements"`
	Labels       map[string]string `json:"labels"`
	Submitter    *string           `json:"submitter"`
	Package      PackageView       `json:"package"`
}

type PackageView struct {
	Digest string  `json:"digest"`
	Size   uint64  `json:"size"`
	Name   *string `json:"name"`
}

type InputView struct {
	Path   string  `json:"path"`
	Size   *uint64 `json:"size"`
	Source string  `json:"source"` // server | shared
	Shared *string `json:"shared"` // "root:path" for shared inputs
	Lazy   bool    `json:"lazy"`
}

type LimitsView struct {
	TimeoutS          *uint32 `json:"timeout_s"`
	HeartbeatTimeoutS *uint32 `json:"heartbeat_timeout_s"`
	MaxOutputBytes    *uint64 `json:"max_output_bytes"`
	MaxAttempts       *uint32 `json:"max_attempts"`
	MaxCheckpointB    *uint64 `json:"max_checkpoint_bytes"`
}

type ReqView struct {
	GPU               bool              `json:"gpu"`
	CPUSlots          uint32            `json:"cpu_slots"`
	MinMemoryBytes    *uint64           `json:"min_memory_bytes"`
	MinCPUCores       *uint32           `json:"min_cpu_cores"`
	MinGPUBufferBytes *uint64           `json:"min_gpu_buffer_bytes"`
	MinABIVersion     *uint32           `json:"min_abi_version"`
	Worker            *string           `json:"worker"`
	Labels            map[string]string `json:"labels"`
}

type AttemptView struct {
	Attempt               uint32  `json:"attempt"`
	Worker                *string `json:"worker"`
	WorkerID              *string `json:"worker_id"`
	StartedAt             *string `json:"started_at"`
	EndedAt               *string `json:"ended_at"`
	Reason                *string `json:"reason"`
	ResumedFromCheckpoint *uint64 `json:"resumed_from_checkpoint"`
	ExitCode              *int32  `json:"exit_code"`
}

type EventView struct {
	Seq  uint64 `json:"seq"`
	TS   string `json:"ts"`
	Type string `json:"type"`
	Text string `json:"text"`
}

// Metrics is a free-form object: gpu_seconds, dispatches, bytes_uploaded, bytes_downloaded,
// peak_memory_bytes always present (null when not recorded), plus whatever else is known.
type Metrics map[string]any

type Preview struct {
	Available bool    `json:"available"`
	Reason    *string `json:"reason"`
}

const maxDetailInputs = 1000

func nz32(v uint32) *uint32 {
	if v == 0 {
		return nil
	}
	return &v
}
func nz64(v uint64) *uint64 {
	if v == 0 {
		return nil
	}
	return &v
}

// DetailFromInfo builds everything of the detail that comes from the job record itself (the job row,
// spec, attempts). Events, metrics and preview are filled by the caller.
func DetailFromInfo(info *pb.JobInfo, spec *pb.JobSpec, workerID string, now time.Time) *JobDetail {
	if spec == nil {
		spec = info.GetSpec()
	}
	d := &JobDetail{Job: RowFromInfo(info, spec, workerID, now), Events: []EventView{}, Attempts: []AttemptView{}}
	req := spec.GetRequirements()
	lim := spec.GetLimits()
	sv := SpecView{
		Args: append([]string{}, spec.GetArgs()...), Params: map[string]string{}, Inputs: []InputView{}, InputsTotal: len(spec.GetInputs()),
		Labels: map[string]string{}, Submitter: SNil(spec.GetSubmitter()),
		Package: PackageView{Digest: spec.GetPackage().GetDigest(), Size: spec.GetPackage().GetSize()},
		Limits: LimitsView{TimeoutS: nz32(lim.GetTimeoutSeconds()), HeartbeatTimeoutS: nz32(lim.GetHeartbeatTimeoutSeconds()),
			MaxOutputBytes: nz64(lim.GetMaxOutputBytes()), MaxAttempts: nz32(lim.GetMaxAttempts()), MaxCheckpointB: nz64(lim.GetMaxCheckpointBytes())},
		Requirements: ReqView{GPU: req.GetGpu(), CPUSlots: max(1, req.GetCpuSlots()), MinMemoryBytes: nz64(req.GetMinMemoryBytes()),
			MinCPUCores: nz32(req.GetMinCpuCores()), MinGPUBufferBytes: nz64(req.GetMinGpuBufferBytes()), MinABIVersion: nz32(req.GetMinAbiVersion()),
			Worker: SNil(req.GetWorker()), Labels: map[string]string{}},
	}
	if f := spec.GetEta(); f.GetPackageName() != "" {
		sv.Package.Name = S(store.PackageName(spec))
	}
	for k, v := range spec.GetParams() {
		sv.Params[k] = v
	}
	for k, v := range spec.GetLabels() {
		sv.Labels[k] = v
	}
	for k, v := range req.GetLabels() {
		sv.Requirements.Labels[k] = v
	}
	for i, in := range spec.GetInputs() {
		if i >= maxDetailInputs {
			break
		}
		iv := InputView{Path: in.GetPath(), Source: "server", Lazy: in.GetLazy() == pb.LazyMode_LAZY_ON}
		if b := in.GetBlob(); b != nil && b.Size > 0 {
			iv.Size = U(b.Size)
		}
		if sh := in.GetShared(); sh != nil {
			iv.Source = "shared"
			iv.Shared = S(sh.Root + ":" + sh.Path)
			if in.GetBlob().GetDigest() == "" {
				iv.Lazy = false
			}
		}
		sv.Inputs = append(sv.Inputs, iv)
	}
	d.Spec = sv

	terminal := IsTerminalStatus(info.GetStatus())
	hist := info.GetAttemptHistory()
	for i, a := range hist {
		av := AttemptView{Attempt: a.GetAttempt(), Worker: SNil(a.GetWorkerName()), WorkerID: SNil(a.GetWorkerId()),
			StartedAt: TimeP(tsOrZero(a.GetStarted())), EndedAt: TimeP(tsOrZero(a.GetEnded())), Reason: SNil(a.GetEndReason())}
		if a.GetResumedFromSeq() > 0 {
			av.ResumedFromCheckpoint = U(a.GetResumedFromSeq())
		}
		if terminal && i == len(hist)-1 {
			ec := info.GetExitCode()
			av.ExitCode = &ec
		}
		d.Attempts = append(d.Attempts, av)
	}
	if len(hist) == 0 && (IsActiveStatus(info.GetStatus()) || terminal) && !tsOrZero(info.GetStarted()).IsZero() {
		av := AttemptView{Attempt: max(1, info.GetAttempts()), Worker: SNil(info.GetWorkerName()), WorkerID: SNil(workerID),
			StartedAt: TimeP(tsOrZero(info.GetStarted())), EndedAt: TimeP(tsOrZero(info.GetFinished()))}
		if terminal {
			ec := info.GetExitCode()
			av.ExitCode, av.Reason = &ec, SNil(strings.TrimSpace(info.GetReason()))
		}
		d.Attempts = append(d.Attempts, av)
	}
	return d
}
