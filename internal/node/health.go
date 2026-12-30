package node

import (
	"runtime"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
)

// HealthSampler measures the host a worker runs on: load, memory, disk of the work directory, the
// worker process and the GPU devices. Pure Go (no cgo): Linux reads /proc and statfs, macOS uses
// sysctl and statfs. Whatever a platform cannot tell stays unset or 0 ("unknown"); Sample never fails
// and never panics.
type HealthSampler struct {
	WorkDir string
	// GPU reports the state of the worker's GPU devices (nil = no GPU slots: unknown).
	GPU func() (state pb.GpuDeviceState, detail string)

	start time.Time
	now   func() time.Time
}

// NewHealthSampler starts the process-uptime clock now.
func NewHealthSampler(workDir string, gpuState func() (pb.GpuDeviceState, string)) *HealthSampler {
	return &HealthSampler{WorkDir: workDir, GPU: gpuState, start: time.Now(), now: time.Now}
}

// Sample takes one measurement.
func (s *HealthSampler) Sample() *pb.Health {
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	h := &pb.Health{CpuCores: uint32(totalCores()), Sampled: timestamppb.New(now)}
	osSample(h)
	if h.MemTotalBytes == 0 {
		h.MemTotalBytes = totalMemory()
		h.MemAvailableBytes = availMemory()
	}
	if h.MemAvailableBytes > h.MemTotalBytes {
		h.MemAvailableBytes = h.MemTotalBytes
	}
	h.DiskTotalBytes, h.DiskFreeBytes = diskSpace(s.WorkDir)
	if !s.start.IsZero() {
		up := now.Sub(s.start).Seconds()
		h.UptimeS = &up
	}
	if h.ProcessRssBytes == nil {
		if rss := processRSS(); rss > 0 {
			h.ProcessRssBytes = &rss
		}
	}
	if s.GPU != nil {
		h.GpuDevice, h.GpuDetail = s.GPU()
	}
	return h
}

// goHeapRSS is the last-resort estimate of the process footprint: what the Go runtime has obtained
// from the OS (HeapSys + stacks), a lower bound of the resident set.
func goHeapRSS() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Sys - m.HeapReleased
}
