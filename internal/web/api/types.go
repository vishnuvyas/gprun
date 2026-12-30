// Package api holds the JSON shapes of the dashboard API (WEB.md section 4) and the pure functions
// that build them from the server's protobuf state. It has no dependency on the server, so the
// server can build snapshots under its own lock and the HTTP layer can marshal them afterwards.
//
// Conventions (WEB.md section 4): times are RFC 3339 UTC strings, durations float seconds, sizes
// integer bytes; absent values are `null` (pointers here); unknown fields must be ignored by clients.
package api

import (
	"time"

	"gpurun/internal/health"
	"gpurun/internal/pb"
)

// Time formats a time as RFC 3339 UTC with millisecond precision.
func Time(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

// TimeP is Time, or nil for the zero time.
func TimeP(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := Time(t)
	return &s
}

func F(v float64) *float64 { return &v }
func U(v uint64) *uint64   { return &v }
func S(v string) *string   { return &v }
func SNil(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// Summary is GET /api/v1/summary.
type Summary struct {
	Server  ServerInfo   `json:"server"`
	Now     string       `json:"now"`
	Counts  Counts       `json:"counts"`
	Workers WorkerCounts `json:"workers"`
}

type ServerInfo struct {
	Version   string  `json:"version"`
	StartedAt string  `json:"started_at"`
	UptimeS   float64 `json:"uptime_s"`
	Store     string  `json:"store"`
}

type Counts struct {
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Paused    int `json:"paused"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Canceled  int `json:"canceled"`
}

type WorkerCounts struct {
	Total    int `json:"total"`
	Online   int `json:"online"`
	Offline  int `json:"offline"`
	Draining int `json:"draining"`
}

// Worker is one entry of GET /api/v1/workers.
type Worker struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	State          string     `json:"state"` // online | offline | draining
	LastSeen       *string    `json:"last_seen"`
	ConnectedSince *string    `json:"connected_since"`
	Version        *string    `json:"version"`
	OS             *string    `json:"os"`
	Arch           *string    `json:"arch"`
	Caps           WorkerCaps `json:"caps"`
	Slots          Slots      `json:"slots"`
	Health         Health     `json:"health"`
	Totals         Totals     `json:"totals"`
	Current        []Current  `json:"current"`
}

// WorkerDetail is GET /api/v1/workers/{id}: a Worker plus its recent events.
type WorkerDetail struct {
	Worker
	RecentEvents []WorkerEvent `json:"recent_events"`
}

type WorkerEvent struct {
	TS   string `json:"ts"`
	Text string `json:"text"`
}

type WorkerCaps struct {
	CPUSlots uint32            `json:"cpu_slots"`
	GPUs     []GPU             `json:"gpus"`
	MemBytes *uint64           `json:"mem_bytes"`
	Labels   map[string]string `json:"labels"`
}

type GPU struct {
	Index       uint32  `json:"index"`
	Name        string  `json:"name"`
	Type        string  `json:"type"` // discrete | integrated | cpu | unknown
	MemoryBytes *uint64 `json:"memory_bytes"`
}

type Slots struct {
	CPUUsed  int `json:"cpu_used"`
	CPUTotal int `json:"cpu_total"`
	GPUUsed  int `json:"gpu_used"`
	GPUTotal int `json:"gpu_total"`
}

// Health is the derived status plus the raw numbers it was derived from.
type Health struct {
	Status          string   `json:"status"` // ok | warn | critical | unknown
	Reasons         []string `json:"reasons"`
	SampledAt       *string  `json:"sampled_at"`
	Load1           *float64 `json:"load1"`
	Load5           *float64 `json:"load5"`
	MemUsedBytes    *uint64  `json:"mem_used_bytes"`
	MemTotalBytes   *uint64  `json:"mem_total_bytes"`
	DiskFreeBytes   *uint64  `json:"disk_free_bytes"`
	DiskTotalBytes  *uint64  `json:"disk_total_bytes"`
	ProcessRSSBytes *uint64  `json:"process_rss_bytes"`
	UptimeS         *float64 `json:"uptime_s"`
	GPUDeviceOK     *bool    `json:"gpu_device_ok"`
	// Additions beyond the contract (clients may ignore them).
	Load15            *float64 `json:"load15"`
	CPUCores          *uint32  `json:"cpu_cores"`
	MemAvailableBytes *uint64  `json:"mem_available_bytes"`
	HostUptimeS       *float64 `json:"host_uptime_s"`
	ReceivedAt        *string  `json:"received_at"`
}

type Totals struct {
	Succeeded uint64 `json:"succeeded"`
	Failed    uint64 `json:"failed"`
	Canceled  uint64 `json:"canceled"`
}

// Current is a job a worker holds right now.
type Current struct {
	JobID     string   `json:"job_id"`
	Name      string   `json:"name"`
	Phase     string   `json:"phase"`
	StartedAt *string  `json:"started_at"`
	Progress  *float64 `json:"progress"`
	ETAS      *float64 `json:"eta_s"`
}

// HealthFrom derives the API health object. h may be nil (no report yet).
func HealthFrom(h *pb.Health, receivedAt, now time.Time, interval time.Duration, online bool) Health {
	res := health.Default.Evaluate(h, receivedAt, now, interval, online)
	out := Health{Status: res.Status.String(), Reasons: res.Reasons}
	if out.Reasons == nil {
		out.Reasons = []string{}
	}
	if h == nil {
		return out
	}
	if h.Sampled != nil {
		out.SampledAt = TimeP(h.Sampled.AsTime())
	}
	if !receivedAt.IsZero() {
		out.ReceivedAt = TimeP(receivedAt)
	}
	out.Load1, out.Load5, out.Load15 = h.Load1, h.Load5, h.Load15
	if h.CpuCores > 0 {
		c := h.CpuCores
		out.CPUCores = &c
	}
	if h.MemTotalBytes > 0 {
		out.MemTotalBytes = U(h.MemTotalBytes)
		if h.MemAvailableBytes > 0 {
			out.MemAvailableBytes = U(h.MemAvailableBytes)
			out.MemUsedBytes = U(h.MemTotalBytes - min(h.MemTotalBytes, h.MemAvailableBytes))
		}
	}
	if h.DiskTotalBytes > 0 {
		out.DiskTotalBytes, out.DiskFreeBytes = U(h.DiskTotalBytes), U(h.DiskFreeBytes)
	}
	out.ProcessRSSBytes, out.UptimeS, out.HostUptimeS = h.ProcessRssBytes, h.UptimeS, h.HostUptimeS
	switch h.GpuDevice {
	case pb.GpuDeviceState_GPU_DEVICE_OK:
		t := true
		out.GPUDeviceOK = &t
	case pb.GpuDeviceState_GPU_DEVICE_FAILED:
		f := false
		out.GPUDeviceOK = &f
	}
	return out
}

// CapsFrom converts the announced capabilities (nil: a worker that never connected since the server
// started).
func CapsFrom(c *pb.Capabilities) WorkerCaps {
	out := WorkerCaps{GPUs: []GPU{}, Labels: map[string]string{}}
	if c == nil {
		return out
	}
	out.CPUSlots = c.CpuSlots
	if out.CPUSlots == 0 {
		out.CPUSlots = c.MaxConcurrentJobs
	}
	if m := c.GetTotal().GetMemoryBytes(); m > 0 {
		out.MemBytes = U(m)
	}
	for k, v := range c.Labels {
		out.Labels[k] = v
	}
	add := func(idx uint32, info *pb.GPUInfo, mem uint64) {
		g := GPU{Index: idx, Name: info.GetName(), Type: GPUType(info.GetDeviceType())}
		if mem > 0 {
			g.MemoryBytes = U(mem)
		}
		out.GPUs = append(out.GPUs, g)
	}
	for _, s := range c.GpuSlots {
		add(s.Index, s.Info, s.MemoryBytes)
	}
	if len(out.GPUs) == 0 && c.Gpu != nil {
		add(0, c.Gpu, 0)
	}
	return out
}

// GPUType maps wgpu's device type names to the contract's four values.
func GPUType(t string) string {
	switch t {
	case "discrete-gpu", "discrete", "DiscreteGPU":
		return "discrete"
	case "integrated-gpu", "integrated", "IntegratedGPU":
		return "integrated"
	case "cpu", "CPU":
		return "cpu"
	}
	return "unknown"
}
