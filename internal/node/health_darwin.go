package node

import (
	"encoding/binary"
	"time"

	"golang.org/x/sys/unix"

	"gpurun/internal/pb"
)

// osSample fills load averages, memory and host uptime with sysctl (no cgo, no exec).
func osSample(h *pb.Health) {
	if b, err := unix.SysctlRaw("vm.loadavg"); err == nil {
		if l1, l5, l15, ok := parseLoadavgDarwin(b); ok {
			h.Load1, h.Load5, h.Load15 = &l1, &l5, &l15
		}
	}
	if total, err := unix.SysctlUint64("hw.memsize"); err == nil {
		h.MemTotalBytes = total
		h.MemAvailableBytes = darwinAvailable(total)
	}
	if tv, err := unix.SysctlTimeval("kern.boottime"); err == nil {
		up := time.Since(time.Unix(tv.Sec, int64(tv.Usec)*1000)).Seconds()
		if up > 0 {
			h.HostUptimeS = &up
		}
	}
	if rss := darwinRSS(); rss > 0 {
		h.ProcessRssBytes = &rss
	}
}

// parseLoadavgDarwin decodes `struct loadavg { fixpt_t ldavg[3]; long fscale; }` (uint32 x3, 4 bytes
// of padding, int64).
func parseLoadavgDarwin(b []byte) (l1, l5, l15 float64, ok bool) {
	if len(b) < 24 {
		return 0, 0, 0, false
	}
	scale := float64(int64(binary.LittleEndian.Uint64(b[16:24])))
	if scale <= 0 {
		return 0, 0, 0, false
	}
	f := func(i int) float64 { return float64(binary.LittleEndian.Uint32(b[i*4:i*4+4])) / scale }
	return f(0), f(1), f(2), true
}

// darwinAvailable approximates "memory a new process can get without swapping": free + speculative +
// file-backed (page cache) + purgeable pages, from the VM sysctls. Activity Monitor's "Memory Used"
// is total minus roughly this.
func darwinAvailable(total uint64) uint64 {
	var pages uint64
	got := false
	for _, k := range []string{"vm.page_free_count", "vm.page_speculative_count", "vm.page_pageable_external_count", "vm.page_purgeable_count"} {
		if n, err := unix.SysctlUint32(k); err == nil {
			pages += uint64(n)
			got = true
		}
	}
	if !got {
		return availMemory()
	}
	v := pages * uint64(unix.Getpagesize())
	if v > total {
		v = total
	}
	return v
}

// darwinRSS is the current resident set of this process. Without cgo (task_info) the kernel's
// kinfo_proc is the only source; it reports 0 on recent macOS releases, in which case the peak RSS
// from getrusage (ru_maxrss, bytes on macOS) is the best available answer and is documented as such.
func darwinRSS() uint64 {
	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err == nil && ru.Maxrss > 0 {
		return uint64(ru.Maxrss)
	}
	return 0
}

func processRSS() uint64 { return goHeapRSS() }
