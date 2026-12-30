package client

import (
	"testing"
	"time"

	"gpurun/internal/gpu"
	"gpurun/internal/pb"
)

func lastHealth(ss *srvSession) *pb.Health {
	ms := ss.filter(func(m *pb.WorkerMessage) bool { return m.GetStatus() != nil })
	if len(ms) == 0 {
		return nil
	}
	return ms[len(ms)-1].GetStatus().GetHealth()
}

// Every Status carries a fresh host sample, and a GPU device that failed for good turns
// gpu_device into FAILED (it is what the server's dashboard shows as CRITICAL).
func TestStatusCarriesHealth(t *testing.T) {
	f := newFakeServer(t)
	f.statusInterval = 1
	w := startWorker(t, f, func(c *Config) { c.HealthInterval = 20 * time.Millisecond })
	ss := f.waitSession(t)
	eventually(t, 10*time.Second, "first health", func() bool { return lastHealth(ss) != nil })
	h := lastHealth(ss)
	if h.CpuCores == 0 || h.MemTotalBytes == 0 || h.DiskTotalBytes == 0 || h.Sampled == nil || h.UptimeS == nil {
		t.Errorf("incomplete sample: %+v", h)
	}
	if h.GpuDevice != pb.GpuDeviceState_GPU_DEVICE_OK {
		t.Errorf("healthy fake GPU: state %v", h.GpuDevice)
	}
	first := h.Sampled.AsTime()
	eventually(t, 10*time.Second, "a newer sample", func() bool {
		x := lastHealth(ss)
		return x != nil && x.Sampled.AsTime().After(first)
	})
	w.fake.MarkFailed("lost submission")
	eventually(t, 10*time.Second, "failed gpu reported", func() bool {
		x := lastHealth(ss)
		return x != nil && x.GpuDevice == pb.GpuDeviceState_GPU_DEVICE_FAILED && x.GpuDetail != ""
	})
}

func TestGPUStateSummary(t *testing.T) {
	if st, _ := gpuState(nil); st != pb.GpuDeviceState_GPU_DEVICE_UNKNOWN {
		t.Errorf("no devices: %v", st)
	}
	a, b := gpu.NewFake(), gpu.NewFake()
	if st, _ := gpuState([]gpu.Device{a, b}); st != pb.GpuDeviceState_GPU_DEVICE_OK {
		t.Errorf("healthy: %v", st)
	}
	b.MarkFailed("x")
	if st, why := gpuState([]gpu.Device{a, b}); st != pb.GpuDeviceState_GPU_DEVICE_FAILED || why != "GPU slot 1: x" {
		t.Errorf("failed: %v %q", st, why)
	}
}
