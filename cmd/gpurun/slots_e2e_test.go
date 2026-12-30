package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
)

// sampleJobs polls the server until every job in ids is terminal, recording how many jobs held
// each kind of state at once. It returns the final infos.
type sampleResult struct {
	maxRunning, maxHolding int
	sawSlots               bool
	sawWorkerBusy          bool
	final                  map[string]*pb.JobInfo
}

func (e *e2eEnv) sample(t *testing.T, ids []string, workerSlots uint32) sampleResult {
	t.Helper()
	c := e.client(t)
	res := sampleResult{final: map[string]*pb.JobInfo{}}
	deadline := time.Now().Add(90 * time.Second)
	for {
		jobs, err := c.List(context.Background(), nil, 100, "")
		if err != nil {
			t.Fatal(err)
		}
		running, holding, terminal := 0, 0, 0
		for _, j := range jobs {
			want := false
			for _, id := range ids {
				want = want || j.JobId == id
			}
			if !want {
				continue
			}
			res.final[j.JobId] = j
			switch j.Status {
			case pb.JobStatus_RUNNING:
				running++
				if len(j.GetSlots().GetCpuSlots()) > 0 {
					res.sawSlots = true
				}
				fallthrough
			case pb.JobStatus_OFFERED, pb.JobStatus_STAGING, pb.JobStatus_UPLOADING:
				holding++
			case pb.JobStatus_SUCCEEDED, pb.JobStatus_FAILED, pb.JobStatus_CANCELED:
				terminal++
			}
		}
		res.maxRunning, res.maxHolding = max(res.maxRunning, running), max(res.maxHolding, holding)
		if holding >= 1 && workerSlots > 0 {
			ws, err := c.Workers(context.Background())
			if err == nil && len(ws) == 1 && ws[0].GetCpuSlotsTotal() == workerSlots && ws[0].GetCpuSlotsFree() == 0 {
				res.sawWorkerBusy = true
			}
		}
		if terminal == len(ids) {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs did not finish: %d/%d terminal", terminal, len(ids))
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// A worker advertising 3 cpu slots runs at most 3 of 5 jobs at once; the other 2 start as slots
// free up.
func TestE2ESlotsLimitConcurrency(t *testing.T) {
	cpuTar := slotGuestPackage(t, "slotcpu", slotCPUGuest)
	env := startE2EOpts(t, true, nil, func(c *client.Config) { c.MaxJobs, c.CPUSlots, c.NoGPU = 0, 3, true })
	var ids []string
	for i := 0; i < 5; i++ {
		code, so, se := env.cli(t, "submit", cpuTar, "--name", "slot-job", "--", "1500")
		if code != 0 {
			t.Fatalf("submit %d: %d %s", i, code, se)
		}
		ids = append(ids, strings.TrimSpace(so))
	}
	// the first three fill the worker; the others report why they wait
	eventually := time.Now().Add(20 * time.Second)
	var sawReason bool
	for time.Now().Before(eventually) && !sawReason {
		code, so, _ := env.cli(t, "jobs", "get", ids[4])
		sawReason = code == 0 && strings.Contains(so, "waiting for 1 free cpu slots on any worker")
		time.Sleep(50 * time.Millisecond)
	}
	if !sawReason {
		t.Error("a queued job never showed the 'waiting for ... free cpu slots' reason in jobs get")
	}
	res := env.sample(t, ids, 3)
	if res.maxRunning > 3 || res.maxHolding > 3 {
		t.Errorf("worker with 3 cpu slots had %d jobs running / %d holding slots at once", res.maxRunning, res.maxHolding)
	}
	if res.maxRunning < 3 {
		t.Errorf("only %d jobs ran at once; the 3 slots were not all used", res.maxRunning)
	}
	if !res.sawSlots || !res.sawWorkerBusy {
		t.Errorf("jobs get/workers never showed slots in use (job slots %v, worker busy %v)", res.sawSlots, res.sawWorkerBusy)
	}
	var started, finished []time.Time
	for _, id := range ids {
		j := res.final[id]
		if j.Status != pb.JobStatus_SUCCEEDED {
			t.Errorf("%s: %v %s %s", id, j.Status, j.Reason, j.Error)
		}
		started = append(started, j.Started.AsTime())
		finished = append(finished, j.Finished.AsTime())
	}
	// the 4th and 5th to start did so only after earlier jobs ended
	sort.Slice(started, func(a, b int) bool { return started[a].Before(started[b]) })
	sort.Slice(finished, func(a, b int) bool { return finished[a].Before(finished[b]) })
	if started[3].Before(finished[0]) || started[4].Before(finished[1]) {
		t.Errorf("jobs 4 and 5 started before slots were free:\nstarted  %v\nfinished %v", started, finished)
	}
	// the table shows used/total, JSON has the raw numbers
	code, so, _ := env.cli(t, "workers")
	if code != 0 || !strings.Contains(so, "CPU SLOTS") || !strings.Contains(so, "0/3") || !strings.Contains(so, "GPU SLOTS") {
		t.Errorf("workers: %d\n%s", code, so)
	}
	code, so, _ = env.cli(t, "workers", "--json")
	var ws struct {
		Workers []struct {
			CpuSlotsTotal int `json:"cpuSlotsTotal"`
			CpuSlotsFree  int `json:"cpuSlotsFree"`
		}
	}
	if code != 0 || json.Unmarshal([]byte(so), &ws) != nil || len(ws.Workers) != 1 || ws.Workers[0].CpuSlotsTotal != 3 || ws.Workers[0].CpuSlotsFree != 3 {
		t.Errorf("workers --json: %d %s", code, so)
	}
}

// Two fake GPUs = two GPU slots: of three GPU jobs two run at once, each on its own adapter,
// while a CPU job runs next to them; the third waits for a GPU slot (and says so).
func TestE2EGPUSlots(t *testing.T) {
	gpuTar := slotGuestPackage(t, "slotgpu", slotGPUGuest)
	cpuTar := slotGuestPackage(t, "slotcpu", slotCPUGuest)
	prov := &gpu.FakeProvider{N: 2}
	env := startE2EOpts(t, true, nil, func(c *client.Config) {
		c.MaxJobs, c.CPUSlots, c.GPUs, c.NewDevice = 0, 4, prov, nil
	})
	work := t.TempDir()
	var gids []string
	for i := 0; i < 3; i++ {
		code, so, se := env.cli(t, "submit", gpuTar, "--name", "gpu-job", "--", "1200") // gpu import => GPU slot
		if code != 0 {
			t.Fatalf("submit gpu %d: %d %s", i, code, se)
		}
		gids = append(gids, strings.TrimSpace(so))
	}
	code, so, se := env.cli(t, "submit", cpuTar, "--name", "cpu-job", "--", "300")
	if code != 0 {
		t.Fatalf("submit cpu: %d %s", code, se)
	}
	cid := strings.TrimSpace(so)
	var sawReason bool
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !sawReason {
		_, so, _ := env.cli(t, "jobs", "get", gids[2])
		sawReason = strings.Contains(so, "no worker with a free GPU slot")
		time.Sleep(50 * time.Millisecond)
	}
	if !sawReason {
		t.Error("third gpu job never showed 'no worker with a free GPU slot'")
	}
	res := env.sample(t, append(append([]string{}, gids...), cid), 0)
	// two gpu jobs overlap, never three; the cpu job overlapped them (it needs no gpu slot)
	if res.maxRunning > 3 {
		t.Errorf("%d jobs ran at once on 2 gpu slots + 1 cpu job", res.maxRunning)
	}
	indices := map[int]string{}
	for i, id := range gids {
		if st := res.final[id].Status; st != pb.JobStatus_SUCCEEDED {
			t.Fatalf("gpu job %d: %v %s %s", i, st, res.final[id].Reason, res.final[id].Error)
		}
		out := filepath.Join(work, id)
		if code, so, se := env.cli(t, "jobs", "fetch", id, "--out", out); code != 0 {
			t.Fatalf("fetch: %d %s %s", code, so, se)
		}
		raw, _ := os.ReadFile(filepath.Join(out, "node.json"))
		var n struct {
			CPUSlots int `json:"cpu_slots"`
			GPU      *struct {
				Index int    `json:"index"`
				Name  string `json:"name"`
			} `json:"gpu"`
		}
		if json.Unmarshal(raw, &n) != nil || n.GPU == nil || n.CPUSlots != 1 || n.GPU.Name != "Fake GPU "+string(rune('0'+n.GPU.Index)) {
			t.Fatalf("gpu job %d node.json: %s", i, raw)
		}
		if sl := res.final[id].GetSlots(); sl == nil || sl.GpuIndex == nil || int(*sl.GpuIndex) != n.GPU.Index {
			t.Errorf("job %s: server slots %+v vs guest gpu index %d", id, sl, n.GPU.Index)
		}
		indices[n.GPU.Index] += " " + id
	}
	if len(indices) != 2 {
		t.Errorf("3 gpu jobs on 2 adapters used indices %v, want both adapters", indices)
	}
	// the cpu job has no gpu
	out := filepath.Join(work, "cpu")
	if code, _, _ := env.cli(t, "jobs", "fetch", cid, "--out", out); code != 0 {
		t.Fatal("fetch cpu job")
	}
	raw, _ := os.ReadFile(filepath.Join(out, "node.json"))
	if !strings.Contains(string(raw), `"gpu": null`) && !strings.Contains(string(raw), `"gpu":null`) {
		t.Errorf("cpu job saw a gpu: %s", raw)
	}
	code, so, _ = env.cli(t, "workers")
	if code != 0 || !strings.Contains(so, "Fake GPU 0 (+1)") || !strings.Contains(so, "0/2") {
		t.Errorf("workers: %d\n%s", code, so)
	}
}

// --cpu-slots on submit: a job reserving 3 of 3 slots runs alone.
func TestE2EJobReservesSeveralCPUSlots(t *testing.T) {
	cpuTar := slotGuestPackage(t, "slotcpu", slotCPUGuest)
	env := startE2EOpts(t, true, nil, func(c *client.Config) { c.MaxJobs, c.CPUSlots, c.NoGPU = 0, 3, true })
	var ids []string
	for _, n := range []string{"3", "1", "1"} {
		code, so, se := env.cli(t, "submit", cpuTar, "--cpu-slots", n, "--", "600")
		if code != 0 {
			t.Fatalf("submit: %d %s", code, se)
		}
		ids = append(ids, strings.TrimSpace(so))
	}
	res := env.sample(t, ids, 0)
	wide := res.final[ids[0]]
	for _, id := range ids[1:] {
		j := res.final[id]
		if j.Started.AsTime().Before(wide.Finished.AsTime().Add(-5 * time.Millisecond)) {
			t.Errorf("a one-slot job started at %v while the 3-slot job was still running until %v", j.Started.AsTime(), wide.Finished.AsTime())
		}
	}
	// a job bigger than the worker is reported, not left silently
	code, so, _ := env.cli(t, "submit", cpuTar, "--cpu-slots", "9", "--", "10")
	if code != 0 {
		t.Fatal("submit 9")
	}
	id := strings.TrimSpace(so)
	var reason string
	for i := 0; i < 100 && !strings.Contains(reason, "unschedulable"); i++ {
		_, reason, _ = env.cli(t, "jobs", "get", id)
		time.Sleep(30 * time.Millisecond)
	}
	if !strings.Contains(reason, "unschedulable") || !strings.Contains(reason, "needs 9 cpu slots") {
		t.Errorf("jobs get of an oversized job:\n%s", reason)
	}
}
