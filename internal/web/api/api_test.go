package api

import (
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
)

var t0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func TestStatusOf(t *testing.T) {
	type c struct {
		st     pb.JobStatus
		mig    pb.MigrationState
		status string
		phase  string
	}
	for _, x := range []c{
		{pb.JobStatus_QUEUED, 0, "queued", "queued"},
		{pb.JobStatus_QUEUED, pb.MigrationState_MIGRATION_HANDOFF, "queued", "handoff"},
		{pb.JobStatus_OFFERED, 0, "running", "offered"},
		{pb.JobStatus_STAGING, 0, "running", "staging"},
		{pb.JobStatus_RUNNING, 0, "running", "running"},
		{pb.JobStatus_RUNNING, pb.MigrationState_MIGRATION_STOPPING, "running", "stopping"},
		{pb.JobStatus_RUNNING, pb.MigrationState_MIGRATION_KILLING, "running", "stopping"},
		{pb.JobStatus_UPLOADING, 0, "running", "uploading"},
		{pb.JobStatus_PAUSING, 0, "running", "pausing"},
		{pb.JobStatus_PAUSED, 0, "paused", "paused"},
		{pb.JobStatus_SUCCEEDED, 0, "succeeded", "succeeded"},
		{pb.JobStatus_FAILED, 0, "failed", "failed"},
		{pb.JobStatus_CANCELED, 0, "canceled", "canceled"},
	} {
		var m *pb.MigrationInfo
		if x.mig != 0 {
			m = &pb.MigrationInfo{State: x.mig}
		}
		if st, ph := StatusOf(x.st, m); st != x.status || ph != x.phase {
			t.Errorf("%v/%v -> %s/%s, want %s/%s", x.st, x.mig, st, ph, x.status, x.phase)
		}
	}
}

func baseInfo(st pb.JobStatus) (*pb.JobInfo, *pb.JobSpec) {
	spec := &pb.JobSpec{Name: "n", Package: &pb.BlobRef{Digest: "sha256:" + "a1"}, Inputs: []*pb.InputFile{{Path: "a", Blob: &pb.BlobRef{Size: 10}}, {Path: "b", Blob: &pb.BlobRef{Size: 5}}}}
	return &pb.JobInfo{JobId: "j1", Status: st, Created: timestamppb.New(t0), Spec: spec, Priority: 2, Attempts: 1}, spec
}

func TestRowQueued(t *testing.T) {
	info, spec := baseInfo(pb.JobStatus_QUEUED)
	info.QueuePosition, info.QueueReason = 3, "waiting for 1 free cpu slots"
	info.Eta = &pb.EtaInfo{Queue: &pb.QueueEta{Known: true, StartP50S: 100, FinishKnown: true, FinishP50S: 160, Basis: "history", Confidence: "medium", Computed: timestamppb.New(t0.Add(20 * time.Second))}}
	r := RowFromInfo(info, spec, "", t0.Add(30*time.Second))
	if r.Status != "queued" || r.Phase != "queued" || r.QueuePosition == nil || *r.QueuePosition != 3 || r.QueueReason == nil || r.Worker != nil || r.StartedAt != nil ||
		r.DurationS != nil || r.ExitCode != nil || r.OutputBytes != nil || r.InputBytes != 15 || r.Type != "cpu" || r.CPUSlots != 1 {
		t.Errorf("row: %+v", r)
	}
	if r.QueueWaitS == nil || *r.QueueWaitS != 30 {
		t.Errorf("queue wait so far: %v", r.QueueWaitS)
	}
	// the ETA counts from the moment of the request, not of the simulation (10 s old here)
	if r.ETA == nil || r.ETA.StartInS == nil || *r.ETA.StartInS != 90 || *r.ETA.RemainingS != 150 || *r.ETA.Basis != "history" || *r.ETA.Confidence != "medium" {
		t.Errorf("eta: %+v", r.ETA)
	}
	// an unknown simulation gives no ETA at all
	info.Eta.Queue.Known = false
	if RowFromInfo(info, spec, "", t0).ETA != nil {
		t.Error("eta for an unknown queue estimate")
	}
}

func TestRowRunningAndFinished(t *testing.T) {
	info, spec := baseInfo(pb.JobStatus_RUNNING)
	info.Started = timestamppb.New(t0.Add(10 * time.Second))
	info.WorkerName = "alpha"
	info.Eta = &pb.EtaInfo{Live: &pb.JobProgress{ElapsedActiveS: 7, HasFraction: true, Fraction: 0.4, RemainingKnown: true, RemainingP50S: 12, Basis: "blend", Reported: timestamppb.New(t0.Add(15 * time.Second))},
		Prior: &pb.EtaEstimate{Known: true, Confidence: "low", P50Seconds: 30}}
	r := RowFromInfo(info, spec, "wa", t0.Add(17*time.Second))
	if r.Status != "running" || r.Worker == nil || r.Worker.ID != "wa" || r.Worker.Name != "alpha" || *r.QueueWaitS != 10 {
		t.Errorf("running: %+v", r)
	}
	if r.DurationS == nil || *r.DurationS != 7 || r.Progress == nil || *r.Progress != 0.4 {
		t.Errorf("live duration/progress: %v %v", r.DurationS, r.Progress)
	}
	if r.ETA == nil || *r.ETA.RemainingS != 10 { // 12 s reported 2 s ago
		t.Errorf("eta: %+v", r.ETA)
	}
	// no live report but a prior: counts down from the elapsed time and says so
	info.Eta.Live = nil
	r = RowFromInfo(info, spec, "wa", t0.Add(17*time.Second))
	if r.ETA == nil || *r.ETA.Basis != "prior" || *r.ETA.RemainingS != 23 || r.Progress != nil {
		t.Errorf("prior eta: %+v", r.ETA)
	}
	// paused: the countdown stops
	info.Status = pb.JobStatus_PAUSED
	info.Eta.Live = &pb.JobProgress{RemainingKnown: true, RemainingP50S: 12, Reported: timestamppb.New(t0)}
	r = RowFromInfo(info, spec, "wa", t0.Add(time.Hour))
	if r.Status != "paused" || r.ETA == nil || *r.ETA.RemainingS != 12 {
		t.Errorf("paused: %+v / %+v", r, r.ETA)
	}
	// finished: active time wins over wall time; output bytes and exit code appear
	info, spec = baseInfo(pb.JobStatus_SUCCEEDED)
	info.Started, info.Finished = timestamppb.New(t0.Add(5*time.Second)), timestamppb.New(t0.Add(65*time.Second))
	info.Outputs = []*pb.OutputFile{{Path: "o", Blob: &pb.BlobRef{Size: 7}}, {Path: "p", Blob: &pb.BlobRef{Size: 3}}}
	r = RowFromInfo(info, spec, "wa", t0.Add(time.Hour))
	if r.DurationS == nil || *r.DurationS != 60 || r.OutputBytes == nil || *r.OutputBytes != 10 || r.ExitCode == nil || *r.ExitCode != 0 || r.EndedAt == nil {
		t.Errorf("finished (wall): %+v", r)
	}
	info.Eta = &pb.EtaInfo{ActualActiveS: 42.5}
	if r = RowFromInfo(info, spec, "wa", t0); *r.DurationS != 42.5 {
		t.Errorf("active time: %v", *r.DurationS)
	}
	// canceled while queued: it never started
	info, spec = baseInfo(pb.JobStatus_CANCELED)
	info.Finished = timestamppb.New(t0.Add(9 * time.Second))
	r = RowFromInfo(info, spec, "", t0)
	if r.StartedAt != nil || r.DurationS != nil || *r.QueueWaitS != 9 || r.Worker != nil {
		t.Errorf("canceled in the queue: %+v", r)
	}
}

func TestRowCountsAndNames(t *testing.T) {
	info, spec := baseInfo(pb.JobStatus_RUNNING)
	spec.Name = ""
	spec.Eta = &pb.EtaFeatures{PackageName: "mlp", PackageVersion: "2", InputBytes: 99}
	spec.Requirements = &pb.Requirements{Gpu: true, CpuSlots: 3}
	info.Checkpoints = []*pb.CheckpointRef{{Seq: 3}, {Seq: 4}}
	info.AttemptHistory = []*pb.AttemptRecord{{EndReason: "migrated"}, {EndReason: "worker_lost"}, {EndReason: "migrated"}, {}}
	info.Migration = &pb.MigrationInfo{State: pb.MigrationState_MIGRATION_STOPPING}
	r := RowFromInfo(info, spec, "w", t0)
	if r.Name != "j1" || r.Package != "mlp@2" || r.Type != "gpu" || !r.GPU || r.CPUSlots != 3 || r.InputBytes != 99 || r.Checkpoints != 4 || r.Migrations != 3 || r.Phase != "stopping" {
		t.Errorf("row: %+v", r)
	}
}

func TestHealthFromAndCaps(t *testing.T) {
	now := t0
	l1 := 2.0
	h := &pb.Health{Load1: &l1, CpuCores: 4, MemTotalBytes: 100, MemAvailableBytes: 30, DiskTotalBytes: 1000, DiskFreeBytes: 400, Sampled: timestamppb.New(now), GpuDevice: pb.GpuDeviceState_GPU_DEVICE_OK}
	got := HealthFrom(h, now, now, 15*time.Second, true)
	if got.Status != "ok" || *got.MemUsedBytes != 70 || *got.MemTotalBytes != 100 || *got.DiskFreeBytes != 400 || got.GPUDeviceOK == nil || !*got.GPUDeviceOK || got.Reasons == nil || *got.CPUCores != 4 {
		t.Errorf("health: %+v", got)
	}
	if got := HealthFrom(nil, time.Time{}, now, 15*time.Second, true); got.Status != "unknown" || got.Load1 != nil || got.SampledAt != nil || got.Reasons == nil {
		t.Errorf("nil health: %+v", got)
	}
	// unknown sizes stay null, not zero
	if got := HealthFrom(&pb.Health{Load1: &l1, CpuCores: 4}, now, now, 15*time.Second, true); got.MemTotalBytes != nil || got.DiskTotalBytes != nil || got.MemUsedBytes != nil {
		t.Errorf("unknown sizes: %+v", got)
	}
	for in, want := range map[string]string{"discrete-gpu": "discrete", "integrated-gpu": "integrated", "cpu": "cpu", "": "unknown", "weird": "unknown"} {
		if GPUType(in) != want {
			t.Errorf("GPUType(%q) = %q", in, GPUType(in))
		}
	}
	// a pre-slot worker: max_concurrent_jobs are its slots, caps.gpu is its one GPU
	c := CapsFrom(&pb.Capabilities{MaxConcurrentJobs: 3, Gpu: &pb.GPUInfo{Name: "G", DeviceType: "integrated-gpu"}, Total: &pb.Resources{MemoryBytes: 64}})
	if c.CPUSlots != 3 || len(c.GPUs) != 1 || c.GPUs[0].Type != "integrated" || c.GPUs[0].MemoryBytes != nil || c.MemBytes == nil || *c.MemBytes != 64 {
		t.Errorf("caps: %+v", c)
	}
	if c := CapsFrom(nil); c.GPUs == nil || c.Labels == nil {
		t.Errorf("nil caps must give empty collections: %+v", c)
	}
}

func TestDetailFromInfo(t *testing.T) {
	info, spec := baseInfo(pb.JobStatus_FAILED)
	info.Started, info.Finished = timestamppb.New(t0), timestamppb.New(t0.Add(time.Minute))
	info.ExitCode, info.Reason = 3, "guest_exit"
	info.AttemptHistory = []*pb.AttemptRecord{
		{Attempt: 1, WorkerId: "w1", WorkerName: "a", Started: timestamppb.New(t0), Ended: timestamppb.New(t0.Add(10 * time.Second)), EndReason: "migrated"},
		{Attempt: 2, WorkerId: "w2", WorkerName: "b", Started: timestamppb.New(t0.Add(11 * time.Second)), ResumedFromSeq: 4},
	}
	for i := 0; i < maxDetailInputs+5; i++ {
		spec.Inputs = append(spec.Inputs, &pb.InputFile{Path: "x", Blob: &pb.BlobRef{Size: 1}})
	}
	d := DetailFromInfo(info, spec, "w2", t0.Add(time.Hour))
	if len(d.Spec.Inputs) != maxDetailInputs || d.Spec.InputsTotal != maxDetailInputs+7 {
		t.Errorf("inputs capped: %d of %d", len(d.Spec.Inputs), d.Spec.InputsTotal)
	}
	if len(d.Attempts) != 2 || d.Attempts[0].ExitCode != nil || d.Attempts[1].ExitCode == nil || *d.Attempts[1].ExitCode != 3 ||
		d.Attempts[1].ResumedFromCheckpoint == nil || *d.Attempts[1].ResumedFromCheckpoint != 4 || *d.Attempts[0].Reason != "migrated" || d.Attempts[0].ResumedFromCheckpoint != nil {
		t.Errorf("attempts: %+v", d.Attempts)
	}
	if d.Events == nil || d.Attempts == nil || d.Spec.Args == nil || d.Spec.Params == nil || d.Spec.Labels == nil {
		t.Error("collections must be empty, never null")
	}
}
