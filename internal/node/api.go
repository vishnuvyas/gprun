// Package node probes the machine a worker runs on and describes it as pb.Capabilities.
package node

// Options configure Capabilities.
type Options struct {
	Name    string            // worker name; default hostname
	WorkDir string            // where jobs are staged (disk space is measured here)
	Version string            // gpurun version string to announce
	MaxJobs int               // max_concurrent_jobs; default 1
	Labels  map[string]string // announced as-is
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
