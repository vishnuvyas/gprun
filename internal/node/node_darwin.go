package node

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func hostCores() int {
	n, err := unix.SysctlUint32("hw.ncpu")
	if err != nil {
		return 0
	}
	return int(n)
}

func totalMemory() uint64 {
	n, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return n
}

// availMemory is (free + inactive + speculative) pages from vm_stat; falls back to the
// free+speculative sysctls (inactive is not exposed there).
func availMemory() uint64 {
	if v := vmStatAvailable(); v > 0 {
		return capTotal(v)
	}
	free, e1 := unix.SysctlUint32("vm.page_free_count")
	spec, e2 := unix.SysctlUint32("vm.page_speculative_count")
	if e1 != nil && e2 != nil {
		return 0
	}
	return capTotal((uint64(free) + uint64(spec)) * uint64(unix.Getpagesize()))
}

func capTotal(v uint64) uint64 {
	if t := totalMemory(); t > 0 && v > t {
		return t
	}
	return v
}

func vmStatAvailable() uint64 {
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return 0
	}
	return parseVMStat(out)
}

func parseVMStat(out []byte) uint64 {
	pageSize := uint64(unix.Getpagesize())
	var pages uint64
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "Mach Virtual Memory Statistics") {
			if i := strings.Index(line, "page size of "); i >= 0 {
				f := strings.Fields(line[i+len("page size of "):])
				if len(f) > 0 {
					if n, err := strconv.ParseUint(f[0], 10, 64); err == nil && n > 0 {
						pageSize = n
					}
				}
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Pages free", "Pages inactive", "Pages speculative":
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), "."), 10, 64)
			if err == nil {
				pages += n
			}
		}
	}
	return pages * pageSize
}

func load1() float64 {
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(b) < 24 {
		return 0
	}
	// struct loadavg { fixpt_t ldavg[3]; long fscale; } (uint32 x3, 4 pad, int64)
	ld := binary.LittleEndian.Uint32(b[0:4])
	scale := int64(binary.LittleEndian.Uint64(b[16:24]))
	if scale <= 0 {
		return 0
	}
	return float64(ld) / float64(scale)
}
