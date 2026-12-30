package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpurun/internal/gpu"
	"gpurun/internal/node"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
)

// Two guests for the slot tests. cpuGuest imports nothing from the gpu module, so jobs run on a
// worker without a GPU slot. gpuGuest imports it and drives the device (create/destroy buffers)
// so that two jobs sharing one device would be caught by the race detector (gpu.Fake is not
// goroutine-safe). Both copy /node/info.json to /out/node.json.
const slotCPUGuest = `package main

import (
	"os"
	"strconv"
	"time"
)

func main() {
	mode := os.Args[1]
	n, _ := strconv.Atoi(os.Args[2])
	b, _ := os.ReadFile("/node/info.json")
	os.WriteFile("/out/node.json", b, 0o644)
	os.Stdout.WriteString("ready\n")
	switch mode {
	case "sleep": // in short steps, so a cancel takes effect between them
		for end := time.Now().Add(time.Duration(n) * time.Millisecond); time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
	case "exit":
		os.Exit(n)
	}
}
`

const slotGPUGuest = `package main

import (
	"os"
	"strconv"
	"time"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

//go:wasmimport gpu buffer_create
func bufferCreate(size int64, usage int32) uint32

//go:wasmimport gpu buffer_destroy
func bufferDestroy(h uint32) uint32

func main() {
	n, _ := strconv.Atoi(os.Args[2])
	b, _ := os.ReadFile("/node/info.json")
	os.WriteFile("/out/node.json", b, 0o644)
	os.Stdout.WriteString("ready\n")
	end := time.Now().Add(time.Duration(n) * time.Millisecond)
	for time.Now().Before(end) {
		h := bufferCreate(64, 0)
		heartbeat(0, 0)
		bufferDestroy(h)
		time.Sleep(2 * time.Millisecond)
	}
}
`

var (
	slotGuestMu   sync.Mutex
	slotGuestTars = map[string][]byte{}
)

// slotGuest builds (once per test binary) a package for the given guest source.
func slotGuest(t testing.TB, key, src string) []byte {
	t.Helper()
	slotGuestMu.Lock()
	defer slotGuestMu.Unlock()
	if b, ok := slotGuestTars[key]; ok {
		return b
	}
	work, err := os.MkdirTemp("", "slotguest")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(work)
	srcDir, pk := filepath.Join(work, "src"), filepath.Join(work, "pkg")
	os.MkdirAll(srcDir, 0o755)
	os.MkdirAll(pk, 0o755)
	os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(src), 0o644)
	os.WriteFile(filepath.Join(pk, "manifest.json"), []byte(`{"name":"`+key+`","entry":"main.wasm"}`), 0o644)
	cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), "main.go")
	cmd.Dir = srcDir
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		cache = filepath.Join(os.TempDir(), "gocache")
	}
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOCACHE="+cache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build wasip1 guest: %v\n%s", err, out)
	}
	tarPath := filepath.Join(work, "p.tar")
	if err := pkg.Pack(pk, tarPath); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(tarPath)
	slotGuestTars[key] = b
	return b
}

// slotSpec makes a job spec for the cpu guest (gpuJob false) or the gpu guest.
func (f *fakeServer) slotSpec(t *testing.T, gpuJob bool, cpuSlots uint32, args ...string) *pb.JobSpec {
	t.Helper()
	var tar []byte
	if gpuJob {
		tar = slotGuest(t, "slotgpu", slotGPUGuest)
	} else {
		tar = slotGuest(t, "slotcpu", slotCPUGuest)
	}
	d, n, err := f.store.Put(bytes.NewReader(tar))
	if err != nil {
		t.Fatal(err)
	}
	return &pb.JobSpec{Name: "slot", Package: &pb.BlobRef{Digest: d, Size: uint64(n)}, Args: args, Submitter: "tester",
		Requirements: &pb.Requirements{Gpu: gpuJob, CpuSlots: cpuSlots}}
}

// waitReady waits until the slot guest of job id has started and written /out/node.json (it
// prints "ready"): only then does a cancel leave a node.json behind.
func (s *srvSession) waitReady(t *testing.T, id string) {
	t.Helper()
	eventually(t, 60*time.Second, id+" to start", func() bool {
		_, parsed := s.events(id)
		for _, ev := range parsed {
			if ev["type"] == "guest_output" && strings.TrimSpace(fmt.Sprint(ev["line"])) == "ready" {
				return true
			}
		}
		return false
	})
}

type nodeJSON struct {
	CPUSlots   int   `json:"cpu_slots"`
	CPUSlotIDs []int `json:"cpu_slot_ids"`
	GPU        *struct {
		Index int    `json:"index"`
		Name  string `json:"name"`
	} `json:"gpu"`
}

func nodeInfoOf(t *testing.T, f *fakeServer, r *pb.JobResult) nodeJSON {
	t.Helper()
	d := outputsByPath(r)["node.json"]
	if d == "" {
		t.Fatalf("no node.json in outputs of %s: %+v", r.JobId, r)
	}
	var n nodeJSON
	if err := json.Unmarshal([]byte(readServerBlob(t, f, d)), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSlotCapabilities(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	prov := &gpu.FakeProvider{N: 3, Software: map[int]bool{1: true}}
	startWorker(t, f, func(c *Config) { c.MaxJobs = 0; c.CPUSlots = 5; c.GPUs = prov; c.NewDevice = nil })
	h := f.waitSession(t).hello
	c := h.Caps
	if c.CpuSlots != 5 || c.MaxConcurrentJobs != 5 {
		t.Errorf("cpu slots %d, legacy max_concurrent_jobs %d", c.CpuSlots, c.MaxConcurrentJobs)
	}
	// auto: every non-software adapter (0 and 2), indexed by adapter
	if len(c.GpuSlots) != 2 || c.GpuSlots[0].Index != 0 || c.GpuSlots[1].Index != 2 || c.GpuSlots[1].Info.Name != "Fake GPU 2" {
		t.Errorf("gpu slots: %+v", c.GpuSlots)
	}
	if c.Gpu == nil || c.Gpu.Name != "Fake GPU 0" {
		t.Errorf("legacy gpu field: %+v", c.Gpu)
	}
	if got := prov.OpenedIndices(); len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Errorf("opened adapters %v, want [0 2] (the software adapter must stay closed)", got)
	}
}

func TestSlotSelection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		sel     string
		noGPU   bool
		want    []int // announced adapter indices
		opened  []int
		wantErr bool
	}{
		{"explicit one", "1", false, []int{1}, []int{1}, false},
		{"explicit order", "2,0", false, []int{0, 2}, []int{0, 2}, false}, // slots are in adapter order
		{"software explicitly", "1", false, []int{1}, []int{1}, false},
		{"none", "none", false, nil, nil, false},
		{"no-gpu alias", "auto", true, nil, nil, false},
		{"missing adapter", "7", false, nil, nil, true},
		{"junk", "zero", false, nil, nil, true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeServer(t)
			prov := &gpu.FakeProvider{N: 3, Software: map[int]bool{1: true}}
			w := startWorker(t, f, func(cfg *Config) {
				cfg.GPUs, cfg.NewDevice, cfg.GPUSlots, cfg.NoGPU = prov, nil, c.sel, c.noGPU
			})
			if c.wantErr {
				if err := w.stop(); err == nil {
					t.Fatal("bad --gpu-slots accepted")
				}
				return
			}
			caps := f.waitSession(t).hello.Caps
			var got []int
			for _, g := range caps.GpuSlots {
				got = append(got, int(g.Index))
			}
			if fmt.Sprint(got) != fmt.Sprint(c.want) || fmt.Sprint(prov.OpenedIndices()) != fmt.Sprint(c.opened) {
				t.Errorf("slots %v opened %v, want %v / %v", got, prov.OpenedIndices(), c.want, c.opened)
			}
			if (len(got) == 0) != (caps.Gpu == nil) {
				t.Errorf("legacy gpu field %+v with slots %v", caps.Gpu, got)
			}
		})
	}
}

func TestDefaultAndReservedCPUSlots(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.MaxJobs = 0; c.ReserveCores = 1 })
	if got, want := f.waitSession(t).hello.Caps.CpuSlots, uint32(node.DefaultCPUSlots(1)); got != want {
		t.Errorf("cpu slots %d, want %d", got, want)
	}
	f2 := newFakeServer(t)
	startWorker(t, f2, func(c *Config) { c.MaxJobs = 4 }) // deprecated alias
	if got := f2.waitSession(t).hello.Caps.CpuSlots; got != 4 {
		t.Errorf("--max-jobs 4 gave %d cpu slots", got)
	}
	f3 := newFakeServer(t)
	startWorker(t, f3, func(c *Config) { c.MaxJobs = 4; c.CPUSlots = 2 }) // explicit slots win
	if got := f3.waitSession(t).hello.Caps.CpuSlots; got != 2 {
		t.Errorf("cpu slots %d, want 2", got)
	}
}

// Three cpu slots: three one-core jobs run side by side, a fourth is refused as "busy" (with the
// free counts), a two-slot job needs two free slots, and slots come back when jobs end.
func TestCPUSlotPackingAndRejection(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.MaxJobs = 0; c.CPUSlots = 3; c.NoGPU = true })
	ss := f.waitSession(t)
	for _, id := range []string{"a", "b", "c"} {
		ss.offer(id, 1, f.slotSpec(t, false, 0, "sleep", "60000")) // held until cancelled below
		if a := ss.waitAck(t, id); !a.Accepted {
			t.Fatalf("%s rejected: %+v", id, a)
		}
	}
	ss.offer("d", 1, f.slotSpec(t, false, 0, "sleep", "10"))
	a := ss.waitAck(t, "d")
	if a.Accepted || !a.SlotsBusy || a.FreeCpuSlots != 0 || !strings.Contains(a.Reason, "no free slots") {
		t.Errorf("fourth job: %+v", a)
	}
	// a job asking for more than the worker has is rejected for good (not "busy")
	ss.offer("big", 1, f.slotSpec(t, false, 4, "sleep", "10"))
	if a := ss.waitAck(t, "big"); a.Accepted || a.SlotsBusy || !strings.Contains(a.Reason, "needs 4 cpu slots") {
		t.Errorf("oversized job: %+v", a)
	}
	for _, id := range []string{"a", "b", "c"} {
		ss.waitReady(t, id)
		ss.cancelJob(id, 1)
	}
	var res []*pb.JobResult
	for _, id := range []string{"a", "b", "c"} {
		res = append(res, ss.waitResult(t, id))
	}
	seen := map[int]bool{}
	for _, r := range res {
		n := nodeInfoOf(t, f, r)
		if r.Reason != "canceled" || n.CPUSlots != 1 || len(n.CPUSlotIDs) != 1 || n.GPU != nil {
			t.Errorf("%s: %+v %+v", r.JobId, r, n)
		}
		seen[n.CPUSlotIDs[0]] = true
	}
	if len(seen) != 3 {
		t.Errorf("the three concurrent jobs shared cpu slots: %v", seen)
	}
	// freed: a 2-slot job fits now, and records its two slot ids
	ss.offer("e", 1, f.slotSpec(t, false, 2, "sleep", "10"))
	if a := ss.waitAck(t, "e"); !a.Accepted {
		t.Fatalf("two-slot job after release: %+v", a)
	}
	r := ss.waitResult(t, "e")
	if n := nodeInfoOf(t, f, r); n.CPUSlots != 2 || len(n.CPUSlotIDs) != 2 {
		t.Errorf("e node info %+v", n)
	}
	// the job's state messages carry its slots and the worker's free counts
	var st *pb.JobState
	for _, m := range ss.filter(func(m *pb.WorkerMessage) bool { return m.GetJobState().GetJobId() == "e" }) {
		st = m.GetJobState()
	}
	if st == nil || len(st.Slots.GetCpuSlots()) != 2 || st.Slots.GpuIndex != nil {
		t.Errorf("job state slots: %+v", st)
	}
}

// One GPU slot per adapter, exclusive, in addition to the job's cpu slot.
func TestGPUSlotExclusivityAndAssignment(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	prov := &gpu.FakeProvider{N: 2}
	startWorker(t, f, func(c *Config) { c.MaxJobs = 0; c.CPUSlots = 4; c.GPUs = prov; c.NewDevice = nil })
	ss := f.waitSession(t)
	ss.offer("g0", 1, f.slotSpec(t, true, 0, "gpu", "60000")) // held until cancelled below
	ss.offer("g1", 1, f.slotSpec(t, true, 0, "gpu", "60000"))
	for _, id := range []string{"g0", "g1"} {
		if a := ss.waitAck(t, id); !a.Accepted {
			t.Fatalf("%s: %+v", id, a)
		}
	}
	// both GPU slots taken: a third GPU job is busy although two cpu slots are free ...
	ss.offer("g2", 1, f.slotSpec(t, true, 0, "gpu", "10"))
	if a := ss.waitAck(t, "g2"); a.Accepted || !a.SlotsBusy || a.FreeCpuSlots != 2 || a.FreeGpuSlots != 0 || !strings.Contains(a.Reason, "gpu slot") {
		t.Errorf("g2: %+v", a)
	}
	// ... and a CPU-only job is not held up by busy GPUs
	ss.offer("c0", 1, f.slotSpec(t, false, 0, "sleep", "10"))
	if a := ss.waitAck(t, "c0"); !a.Accepted {
		t.Errorf("cpu job refused while only the gpu slots are busy: %+v", a)
	}
	ss.waitReady(t, "g0")
	ss.waitReady(t, "g1")
	ss.cancelJob("g0", 1)
	ss.cancelJob("g1", 1)
	r0, r1 := ss.waitResult(t, "g0"), ss.waitResult(t, "g1")
	n0, n1 := nodeInfoOf(t, f, r0), nodeInfoOf(t, f, r1)
	if r0.Reason != "canceled" || r1.Reason != "canceled" || n0.GPU == nil || n1.GPU == nil || n0.GPU.Index == n1.GPU.Index {
		t.Fatalf("results %+v %+v nodes %+v %+v", r0, r1, n0, n1)
	}
	for _, n := range []nodeJSON{n0, n1} {
		// the guest sees the GPU of ITS slot: the device opened on that adapter
		if n.GPU.Name != fmt.Sprintf("Fake GPU %d", n.GPU.Index) {
			t.Errorf("slot for adapter %d got device %q", n.GPU.Index, n.GPU.Name)
		}
		if n.CPUSlots != 1 {
			t.Errorf("a GPU job also holds one cpu slot: %+v", n)
		}
	}
	if got := prov.OpenedIndices(); len(got) != 2 {
		t.Errorf("devices are opened once per slot, not per job: %v", got)
	}
	// the freed GPU slot can be taken again, and the same device is reused sequentially
	// (gpu.Fake is not goroutine-safe: -race checks there is no unsynchronised sharing)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("seq%d", i)
		ss.offer(id, 1, f.slotSpec(t, true, 0, "gpu", "30"))
		if a := ss.waitAck(t, id); !a.Accepted {
			t.Fatalf("%s: %+v", id, a)
		}
		if r := ss.waitResult(t, id); r.Reason != "ok" {
			t.Fatalf("%s: %+v", id, r)
		}
	}
}

// A guest that imports the gpu module on a job without a GPU slot gets a clear error.
func TestGuestNeedsGPUSlot(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	spec := f.slotSpec(t, true, 0, "gpu", "10")
	spec.Requirements.Gpu = false
	ss.offer("n1", 1, spec)
	if a := ss.waitAck(t, "n1"); !a.Accepted {
		t.Fatalf("%+v", a)
	}
	r := ss.waitResult(t, "n1")
	if r.Reason != "host_error" || !strings.Contains(r.Error, "no GPU slot") || !strings.Contains(r.Error, "require-gpu") {
		t.Errorf("result: %+v", r)
	}
}

// min_gpu_buffer_bytes picks a slot whose adapter is big enough.
func TestGPUSlotBufferRequirement(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.NoGPU = false })
	ss := f.waitSession(t)
	big := f.slotSpec(t, true, 0, "gpu", "10")
	big.Requirements.MinGpuBufferBytes = 1 << 40 // the fake offers 1 GiB
	ss.offer("bb", 1, big)
	if a := ss.waitAck(t, "bb"); a.Accepted || !strings.Contains(a.Reason, "buffer") {
		t.Errorf("%+v", a)
	}
}

// Offers racing each other and completions: the worker's own table is the authority. Many
// goroutines call accept at once while "jobs" finish at random; the number of jobs that hold
// slots must never exceed the table, and everything must be free at the end.
func TestAcceptRaceNeverOversubscribes(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	cfg := Config{
		ServerAddr: "passthrough:///x", Insecure: true, WorkDir: t.TempDir(), CPUSlots: 4, WasmCacheDir: sharedWasmCache,
		GPUs: &gpu.FakeProvider{N: 1}, Logger: quietLogger(),
	}
	w, err := newWorker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	spec := f.slotSpec(t, false, 0, "sleep", "1")
	// have the package in the worker's own cache: checkSpec then needs no disk/memory probe
	// (which spawns a process on macOS) and the race below is about the slot table only
	if _, _, err := w.store.Put(bytes.NewReader(slotGuest(t, "slotcpu", slotCPUGuest))); err != nil {
		t.Fatal(err)
	}
	var holding, holdingGPU, accepted, busy atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(g)))
			for i := 0; i < 150; i++ {
				s := spec
				cpu, wantGPU := uint32(1+r.Intn(2)), r.Intn(4) == 0
				s = &pb.JobSpec{Package: spec.Package, Requirements: &pb.Requirements{CpuSlots: cpu, Gpu: wantGPU}}
				id := fmt.Sprintf("j%d-%d", g, i)
				j, _, reason, isBusy := w.accept(&pb.JobOffer{JobId: id, Attempt: 1, Spec: s})
				if reason != "" {
					if !isBusy {
						t.Errorf("rejection that is not busy: %s", reason)
					}
					busy.Add(1)
					continue
				}
				accepted.Add(1)
				if n := holding.Add(int64(len(j.alloc.CPU))); n > 4 {
					t.Errorf("%d cpu slots held on a 4-slot worker", n)
				}
				if j.alloc.HasGPU() {
					if n := holdingGPU.Add(1); n > 1 {
						t.Errorf("%d gpu slots held on a 1-slot worker", n)
					}
				}
				time.Sleep(time.Duration(r.Intn(300)) * time.Microsecond)
				holding.Add(-int64(len(j.alloc.CPU)))
				if j.alloc.HasGPU() {
					holdingGPU.Add(-1)
				}
				w.finish(j)
				if r.Intn(5) == 0 {
					w.finish(j) // a second release (e.g. an error path after the normal one) is harmless
				}
			}
		}(g)
	}
	wg.Wait()
	if accepted.Load() == 0 || busy.Load() == 0 {
		t.Errorf("test did not exercise both outcomes: accepted %d busy %d", accepted.Load(), busy.Load())
	}
	if fc, fg := w.slots.Free(); fc != 4 || fg != 1 || w.slots.Held() != 0 || w.numJobs() != 0 {
		t.Fatalf("slot leak: free cpu %d gpu %d held %d jobs %d", fc, fg, w.slots.Held(), w.numJobs())
	}
}

// Run many jobs with random outcomes (ok, guest failure, trap, cancel while running, cancel
// before it starts, bad spec, missing blob) and check that the worker's table returns to full
// free, as the worker itself reports in its Status message.
func TestNoSlotLeakUnderFailuresAndCancels(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	f.statusInterval = 1
	startWorker(t, f, func(c *Config) { c.MaxJobs = 0; c.CPUSlots = 3; c.GPUs = &gpu.FakeProvider{N: 1}; c.NewDevice = nil })
	ss := f.waitSession(t)
	r := rand.New(rand.NewSource(7))
	const total = 36
	var pending []string
	var cancelLater []string
	finish := func(n int) { // wait until at most n jobs are outstanding
		eventually(t, 60*time.Second, "outstanding jobs to finish", func() bool {
			left := pending[:0]
			for _, id := range pending {
				if len(ss.filter(func(m *pb.WorkerMessage) bool { return m.GetResult().GetJobId() == id })) == 0 {
					left = append(left, id)
				}
			}
			pending = left
			return len(pending) <= n
		})
	}
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("r%d", i)
		var spec *pb.JobSpec
		switch k := r.Intn(8); k {
		case 0:
			spec = f.slotSpec(t, false, 0, "exit", "3")
		case 1:
			spec = f.slotSpec(t, false, 0, "sleep", "20")
		case 2: // runs long, will be cancelled
			spec = f.slotSpec(t, false, 0, "sleep", "20000")
			cancelLater = append(cancelLater, id)
		case 3:
			spec = f.slotSpec(t, true, 0, "gpu", "30")
		case 4: // gpu job cancelled mid-run
			spec = f.slotSpec(t, true, 0, "gpu", "20000")
			cancelLater = append(cancelLater, id)
		case 5: // a blob the server does not have: staging fails permanently
			spec = f.slotSpec(t, false, 0, "sleep", "10")
			spec.Inputs = []*pb.InputFile{{Path: "x", Blob: &pb.BlobRef{Digest: "sha256:" + strings.Repeat("ab", 32), Size: 3}}}
		case 6: // the guest needs a gpu slot it does not have: host_error
			spec = f.slotSpec(t, true, 0, "gpu", "10")
			spec.Requirements.Gpu = false
		default:
			spec = f.slotSpec(t, false, uint32(1+r.Intn(2)), "sleep", "15")
		}
		// offer until the worker has room (busy rejections are retried like the server would)
		for {
			ss.offer(id, 1, spec)
			a := ss.waitAck(t, id)
			if a.Accepted {
				break
			}
			if !a.SlotsBusy {
				t.Fatalf("%s rejected for good: %+v", id, a)
			}
			// forget the ack so the next waitAck sees the new one
			ss.mu.Lock()
			var kept []*pb.WorkerMessage
			for _, m := range ss.msgs {
				if m.GetJobAck().GetJobId() != id {
					kept = append(kept, m)
				}
			}
			ss.msgs = kept
			ss.mu.Unlock()
			for _, c := range cancelLater {
				ss.cancelJob(c, 1)
			}
			time.Sleep(5 * time.Millisecond)
		}
		pending = append(pending, id)
		if len(cancelLater) > 0 && r.Intn(2) == 0 {
			c := cancelLater[0]
			cancelLater = cancelLater[1:]
			time.Sleep(50 * time.Millisecond)
			ss.cancelJob(c, 1)
		}
	}
	for _, c := range cancelLater {
		ss.cancelJob(c, 1)
	}
	finish(0)
	// A cancel for a job that already ended is a no-op and must not disturb the table.
	ss.cancelJob("r0", 1)
	eventually(t, 20*time.Second, "all slots free in a Status message", func() bool {
		ms := ss.filter(func(m *pb.WorkerMessage) bool { return m.GetStatus() != nil })
		if len(ms) == 0 {
			return false
		}
		s := ms[len(ms)-1].GetStatus()
		return s.RunningJobs == 0 && s.FreeCpuSlots == 3 && s.FreeGpuSlots == 1
	})
}

// A reconnect lists what each running job holds so the server can rebuild its accounting.
func TestHelloListsHeldSlots(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.MaxJobs = 0; c.CPUSlots = 4; c.GPUs = &gpu.FakeProvider{N: 1}; c.NewDevice = nil })
	ss := f.waitSession(t)
	ss.offer("h1", 1, f.slotSpec(t, true, 2, "gpu", "3000"))
	ss.waitPhase(t, "h1", pb.JobPhase_PHASE_RUNNING)
	ss.kill()
	ss2 := f.waitSession(t)
	if len(ss2.hello.Running) != 1 {
		t.Fatalf("hello.running: %+v", ss2.hello.Running)
	}
	rj := ss2.hello.Running[0]
	if rj.JobId != "h1" || len(rj.Slots.GetCpuSlots()) != 2 || rj.Slots.GpuIndex == nil || *rj.Slots.GpuIndex != 0 {
		t.Errorf("running job: %+v", rj)
	}
	ss2.cancelJob("h1", 1)
	ss2.waitResult(t, "h1")
}
