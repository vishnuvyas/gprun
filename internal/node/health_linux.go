package node

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"gpurun/internal/pb"
)

// osSample fills load averages, memory and host uptime from /proc.
func osSample(h *pb.Health) {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		l1, l5, l15, ok := parseLoadavg(string(b))
		if ok {
			h.Load1, h.Load5, h.Load15 = &l1, &l5, &l15
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		total, avail := parseMeminfo(b)
		h.MemTotalBytes, h.MemAvailableBytes = total, avail
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			if v, err := strconv.ParseFloat(f[0], 64); err == nil {
				h.HostUptimeS = &v
			}
		}
	}
	if rss := statmRSS(); rss > 0 {
		h.ProcessRssBytes = &rss
	}
}

func parseLoadavg(s string) (l1, l5, l15 float64, ok bool) {
	f := strings.Fields(s)
	if len(f) < 3 {
		return 0, 0, 0, false
	}
	var err error
	if l1, err = strconv.ParseFloat(f[0], 64); err != nil {
		return 0, 0, 0, false
	}
	if l5, err = strconv.ParseFloat(f[1], 64); err != nil {
		return 0, 0, 0, false
	}
	if l15, err = strconv.ParseFloat(f[2], 64); err != nil {
		return 0, 0, 0, false
	}
	return l1, l5, l15, true
}

// parseMeminfo returns MemTotal and MemAvailable in bytes (MemAvailable falls back to
// MemFree+Buffers+Cached on kernels older than 3.14).
func parseMeminfo(b []byte) (total, avail uint64) {
	var free, buffers, cached uint64
	var haveAvail bool
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		k, v, ok := strings.Cut(string(line), ":")
		if !ok {
			continue
		}
		fs := strings.Fields(v)
		if len(fs) == 0 {
			continue
		}
		n, err := strconv.ParseUint(fs[0], 10, 64)
		if err != nil {
			continue
		}
		n *= 1024
		switch k {
		case "MemTotal":
			total = n
		case "MemAvailable":
			avail, haveAvail = n, true
		case "MemFree":
			free = n
		case "Buffers":
			buffers = n
		case "Cached":
			cached = n
		}
	}
	if !haveAvail {
		avail = free + buffers + cached
	}
	return total, avail
}

func statmRSS() uint64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(unix.Getpagesize())
}

func processRSS() uint64 { return goHeapRSS() }
