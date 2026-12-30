package node

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gpurun/internal/abi"
	"gpurun/internal/gpu"
)

func TestCapabilitiesSanity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not", "yet", "there")
	c := Capabilities(nil, Options{WorkDir: dir, Version: "v1", Labels: map[string]string{"a": "b"}})
	host, _ := os.Hostname()
	if c.Hostname != host || c.Os != runtime.GOOS || c.Arch != runtime.GOARCH {
		t.Errorf("identity: %+v", c)
	}
	if c.Total.CpuCores == 0 || c.Total.MemoryBytes == 0 {
		t.Errorf("total = %+v", c.Total)
	}
	if c.Available.MemoryBytes == 0 || c.Available.MemoryBytes > c.Total.MemoryBytes {
		t.Errorf("available mem %d vs total %d", c.Available.MemoryBytes, c.Total.MemoryBytes)
	}
	if c.Available.DiskFreeBytes == 0 {
		t.Error("disk free is 0 for non-existent workdir")
	}
	if c.Available.CpuCores == 0 {
		t.Error("available cores 0")
	}
	if c.Gpu != nil {
		t.Error("gpu set for nil device")
	}
	if c.MaxConcurrentJobs != 1 || c.Version != "v1" || c.AbiVersion != abi.Version || c.Labels["a"] != "b" {
		t.Errorf("defaults: %+v", c)
	}
	if c2 := Capabilities(nil, Options{MaxJobs: 3}); c2.MaxConcurrentJobs != 3 {
		t.Errorf("max jobs = %d", c2.MaxConcurrentJobs)
	}
}

func TestCapabilitiesFakeGPU(t *testing.T) {
	f := gpu.NewFake()
	c := Capabilities(f, Options{})
	want := f.Info()
	g := c.Gpu
	if g == nil || g.Name != want.Name || g.Vendor != want.Vendor || g.Backend != want.Backend ||
		g.DeviceType != want.DeviceType || g.Driver != want.Driver || g.MaxBufferSize != want.MaxBufferSize ||
		g.MaxStorageBindingSize != want.MaxStorageBindingSize ||
		g.MaxInvocationsPerWorkgroup != want.MaxInvocationsPerWorkgroup {
		t.Errorf("gpu = %+v, want %+v", g, want)
	}
}

func TestAvailableAndLoad(t *testing.T) {
	a := Available("")
	if a.DiskFreeBytes == 0 || a.CpuCores == 0 {
		t.Errorf("%+v", a)
	}
	if Load1() < 0 {
		t.Error("negative load")
	}
	if Available("/definitely/missing/dir/x").DiskFreeBytes == 0 {
		t.Error("missing dir: no disk fallback")
	}
}

func TestRealGPUInfo(t *testing.T) {
	dev, err := gpu.NewWGPU()
	if err != nil {
		t.Skipf("no GPU: %v", err)
	}
	defer dev.Close()
	i := dev.Info()
	t.Logf("%+v", i)
	if i.Name == "" || i.Backend == "" || i.MaxBufferSize == 0 {
		t.Errorf("incomplete info: %+v", i)
	}
}

func TestCapabilitiesSlots(t *testing.T) {
	c := Capabilities(nil, Options{CPUSlots: 6, MaxJobs: 2,
		GPUSlots: []GPUSlot{
			{Index: 0, Info: gpu.DeviceInfo{Name: "A", DeviceType: "discrete-gpu"}, MemoryBytes: 8 << 30},
			{Index: 2, Info: gpu.DeviceInfo{Name: "B", DeviceType: "integrated-gpu"}},
		}})
	if c.CpuSlots != 6 || c.MaxConcurrentJobs != 6 {
		t.Errorf("cpu slots %d, max jobs %d (slots override MaxJobs)", c.CpuSlots, c.MaxConcurrentJobs)
	}
	if len(c.GpuSlots) != 2 || c.GpuSlots[1].Index != 2 || c.GpuSlots[1].Info.Name != "B" || c.GpuSlots[0].MemoryBytes != 8<<30 {
		t.Errorf("gpu slots %+v", c.GpuSlots)
	}
	if c.Gpu == nil || c.Gpu.Name != "A" {
		t.Errorf("legacy gpu field = %+v, want the first slot", c.Gpu)
	}
	// A bare device announces one slot (adapter 0); no slots announces a pre-slot worker.
	if c := Capabilities(gpu.NewFake(), Options{CPUSlots: 1}); len(c.GpuSlots) != 1 || c.GpuSlots[0].Index != 0 {
		t.Errorf("single device slots: %+v", c.GpuSlots)
	}
	if c := Capabilities(nil, Options{MaxJobs: 3}); c.CpuSlots != 0 || len(c.GpuSlots) != 0 {
		t.Errorf("pre-slot worker announced slots: %+v", c)
	}
}

func TestDefaultCPUSlots(t *testing.T) {
	n := DefaultCPUSlots(0)
	if n != runtime.GOMAXPROCS(0) || n < 1 {
		t.Errorf("DefaultCPUSlots(0) = %d, GOMAXPROCS %d", n, runtime.GOMAXPROCS(0))
	}
	if got := DefaultCPUSlots(1); got != max(1, n-1) {
		t.Errorf("reserve 1: %d", got)
	}
	if got := DefaultCPUSlots(1000); got != 1 {
		t.Errorf("reserve everything must still leave one slot, got %d", got)
	}
}
