package node

import (
	"os"
	"runtime"

	"golang.org/x/sys/unix"

	"gpurun/internal/abi"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
)

// GPUInfo converts a gpu.DeviceInfo to its protobuf form.
func GPUInfo(i gpu.DeviceInfo) *pb.GPUInfo {
	return &pb.GPUInfo{
		Name:                       i.Name,
		Vendor:                     i.Vendor,
		Backend:                    i.Backend,
		DeviceType:                 i.DeviceType,
		Driver:                     i.Driver,
		MaxBufferSize:              i.MaxBufferSize,
		MaxStorageBindingSize:      i.MaxStorageBindingSize,
		MaxInvocationsPerWorkgroup: i.MaxInvocationsPerWorkgroup,
	}
}

// Capabilities describes this machine. dev may be nil (CPU-only worker: Gpu unset).
// pb.Capabilities has no name field; Options.Name is the caller's concern (Hello.name).
func Capabilities(dev gpu.Device, o Options) *pb.Capabilities {
	host, _ := os.Hostname()
	maxJobs := o.MaxJobs
	if maxJobs <= 0 {
		maxJobs = 1
	}
	c := &pb.Capabilities{
		Hostname: host,
		Os:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Total: &pb.Resources{
			CpuCores:      uint32(totalCores()),
			MemoryBytes:   totalMemory(),
			DiskFreeBytes: Available(o.WorkDir).DiskFreeBytes,
		},
		Available:         Available(o.WorkDir),
		MaxConcurrentJobs: uint32(maxJobs),
		Version:           o.Version,
		AbiVersion:        abi.Version,
		Labels:            o.Labels,
	}
	gpus := o.GPUSlots
	if len(gpus) == 0 && dev != nil {
		gpus = []GPUSlot{{Index: 0, Info: dev.Info()}}
	}
	for _, g := range gpus {
		c.GpuSlots = append(c.GpuSlots, &pb.GPUSlot{Index: uint32(g.Index), Info: GPUInfo(g.Info), MemoryBytes: g.MemoryBytes})
	}
	if len(c.GpuSlots) > 0 {
		c.Gpu = c.GpuSlots[0].Info // old readers see the first adapter
	} else if dev != nil {
		c.Gpu = GPUInfo(dev.Info())
	}
	if o.CPUSlots > 0 {
		c.CpuSlots = uint32(o.CPUSlots)
		c.MaxConcurrentJobs = uint32(o.CPUSlots)
	}
	return c
}

// DefaultCPUSlots is the number of CPU slots a worker advertises when the operator does not say:
// one per logical core the Go runtime may use, minus `reserve` cores kept free (at least 1 slot).
//
// It uses runtime.GOMAXPROCS(0), not runtime.NumCPU(): since Go 1.25 the runtime's default
// GOMAXPROCS honours a container's cgroup CPU limit (rounded up; e.g. `docker run --cpus=2.5`
// gives 3) and tracks changes to it, while NumCPU always reports the host's cores. An explicit
// GOMAXPROCS environment variable therefore also lowers the default slot count.
func DefaultCPUSlots(reserve int) int {
	n := runtime.GOMAXPROCS(0) - reserve
	if n < 1 {
		n = 1
	}
	return n
}

// Available returns the currently available resources. Never panics; zeros on failure.
func Available(workDir string) *pb.Resources {
	return &pb.Resources{
		CpuCores:      uint32(runtime.NumCPU()),
		MemoryBytes:   availMemory(),
		DiskFreeBytes: diskFree(workDir),
	}
}

// Load1 is the 1-minute load average, 0 if unavailable.
func Load1() float64 { return load1() }

func totalCores() int {
	if n := hostCores(); n > 0 {
		return n
	}
	return runtime.NumCPU()
}

// diskFree is the free space (to unprivileged users) of the filesystem holding dir, using the
// nearest existing parent if dir does not exist yet.
func diskFree(dir string) uint64 {
	if dir == "" {
		dir = "."
	}
	for i := 0; i < 64; i++ {
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err == nil {
			return uint64(st.Bavail) * uint64(st.Bsize)
		}
		parent := parentDir(dir)
		if parent == dir {
			return 0
		}
		dir = parent
	}
	return 0
}

// diskSpace is the total and free (to unprivileged users) bytes of the filesystem holding dir, using the
// nearest existing parent if dir does not exist yet; zeros when it cannot be determined.
func diskSpace(dir string) (total, free uint64) {
	if dir == "" {
		dir = "."
	}
	for i := 0; i < 64; i++ {
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err == nil {
			return uint64(st.Blocks) * uint64(st.Bsize), uint64(st.Bavail) * uint64(st.Bsize)
		}
		parent := parentDir(dir)
		if parent == dir {
			return 0, 0
		}
		dir = parent
	}
	return 0, 0
}
