package node

import (
	"testing"
	"time"

	"gpurun/internal/pb"
)

func TestHealthSampleHostOS(t *testing.T) {
	dir := t.TempDir()
	s := NewHealthSampler(dir, func() (pb.GpuDeviceState, string) { return pb.GpuDeviceState_GPU_DEVICE_OK, "" })
	time.Sleep(5 * time.Millisecond)
	h := s.Sample()
	if h.CpuCores == 0 {
		t.Error("cpu cores unknown")
	}
	if h.Sampled == nil || time.Since(h.Sampled.AsTime()) > time.Minute {
		t.Errorf("sampled = %v", h.Sampled)
	}
	if h.Load1 == nil || h.Load5 == nil || h.Load15 == nil || *h.Load1 < 0 {
		t.Errorf("load averages missing: %v %v %v", h.Load1, h.Load5, h.Load15)
	}
	if h.MemTotalBytes == 0 || h.MemAvailableBytes == 0 || h.MemAvailableBytes > h.MemTotalBytes {
		t.Errorf("memory total=%d available=%d", h.MemTotalBytes, h.MemAvailableBytes)
	}
	if h.DiskTotalBytes == 0 || h.DiskFreeBytes == 0 || h.DiskFreeBytes > h.DiskTotalBytes {
		t.Errorf("disk total=%d free=%d", h.DiskTotalBytes, h.DiskFreeBytes)
	}
	if h.ProcessRssBytes == nil || *h.ProcessRssBytes == 0 {
		t.Errorf("process rss = %v", h.ProcessRssBytes)
	}
	if h.UptimeS == nil || *h.UptimeS <= 0 {
		t.Errorf("uptime = %v", h.UptimeS)
	}
	if h.HostUptimeS == nil {
		t.Log("host uptime unavailable (a sandbox may block the sysctl); reported as unknown")
	} else if *h.HostUptimeS <= 0 {
		t.Errorf("host uptime = %v", *h.HostUptimeS)
	}
	if h.GpuDevice != pb.GpuDeviceState_GPU_DEVICE_OK {
		t.Errorf("gpu state = %v", h.GpuDevice)
	}
}

func TestHealthSampleMissingWorkDir(t *testing.T) {
	// A work dir that does not exist yet is measured at its nearest existing parent.
	h := NewHealthSampler(t.TempDir()+"/not/yet/created", nil).Sample()
	if h.DiskTotalBytes == 0 {
		t.Error("disk of a missing work dir should fall back to the parent filesystem")
	}
	if h.GpuDevice != pb.GpuDeviceState_GPU_DEVICE_UNKNOWN {
		t.Errorf("no GPU func => unknown, got %v", h.GpuDevice)
	}
}
