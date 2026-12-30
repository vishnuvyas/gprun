// Package node probes the machine a worker runs on and describes it as pb.Capabilities.
package node

import "gpurun/internal/gpu"

// Options configure Capabilities.
type Options struct {
	Name    string            // worker name; default hostname
	WorkDir string            // where jobs are staged (disk space is measured here)
	Version string            // gpurun version string to announce
	MaxJobs int               // max_concurrent_jobs; default 1 (ignored when CPUSlots > 0)
	Labels  map[string]string // announced as-is

	// CPUSlots > 0 makes the worker slot-aware: it is announced as Capabilities.cpu_slots (and as
	// max_concurrent_jobs for old readers). 0 announces a pre-slot worker (MaxJobs only).
	CPUSlots int
	// GPUSlots lists the GPU slots (one per adapter). Empty with a non-nil dev announces one slot
	// (adapter 0) for that device.
	GPUSlots []GPUSlot
}

// GPUSlot is one GPU slot as announced: the adapter index it stands for and what is known of it.
type GPUSlot struct {
	Index       int
	Info        gpu.DeviceInfo
	MemoryBytes uint64 // 0 = unknown
}

// The implemented API (see stub.go for the signatures):
//
//	func Capabilities(dev gpu.Device, o Options) *pb.Capabilities
//	    Static facts (hostname, os, arch, cpu cores, total memory, GPU info from dev.Info() when
//	    dev != nil, abi.Version, labels) plus current `available` resources. dev may be nil
//	    (CPU-only worker: caps.Gpu unset).
//	func Available(workDir string) *pb.Resources
//	    Current free memory (macOS: from vm_stat/host_statistics: free + inactive + speculative
//	    pages; Linux: MemAvailable) and free disk at workDir. cpu_cores = logical CPUs.
//	func Load1() float64
//	    1-minute load average (0 if unavailable).
