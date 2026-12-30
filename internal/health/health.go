// Package health turns a worker's raw host measurements (pb.Health, sampled by internal/node every
// ~10 s and sent in Status) into the ok/warn/critical/unknown status the dashboard shows. The worker
// only measures; the thresholds live here, on the server, so they can change without touching
// workers (DIST.md section 17 documents them).
package health

import (
	"fmt"
	"time"

	"gpurun/internal/pb"
)

// Status is the derived health level. Order matters: a higher value is worse, except Unknown which is
// handled separately.
type Status int

const (
	OK Status = iota
	Warn
	Critical
	Unknown
)

func (s Status) String() string {
	switch s {
	case OK:
		return "ok"
	case Warn:
		return "warn"
	case Critical:
		return "critical"
	}
	return "unknown"
}

// Thresholds are the documented limits. A value at or beyond Warn (resp. Crit) moves the status.
type Thresholds struct {
	DiskFreeWarnPct, DiskFreeCritPct float64 // free disk % below which: warn / critical (10 / 5)
	MemAvailWarnPct, MemAvailCritPct float64 // available memory % below which: warn / critical (10 / 5)
	LoadWarnPerCore, LoadCritPerCore float64 // load1 per logical core above which: warn / critical (1.5 / 3)
	StaleAfterIntervals              float64 // no health report for this many status intervals -> unknown (3)
}

// Default is what the server uses.
var Default = Thresholds{
	DiskFreeWarnPct: 10, DiskFreeCritPct: 5,
	MemAvailWarnPct: 10, MemAvailCritPct: 5,
	LoadWarnPerCore: 1.5, LoadCritPerCore: 3,
	StaleAfterIntervals: 3,
}

// Result is the derived status with the human-readable reasons behind anything but OK.
type Result struct {
	Status  Status
	Reasons []string
}

// Evaluate derives the status of one report.
//
//	h         the latest report (nil: the worker never sent one, e.g. an older version)
//	sampledAt when the SERVER received it (the worker's clock is not trusted)
//	now       current time
//	interval  the status interval the server announced
//	online    false for a worker that is not connected: its last report is stale by definition
func (t Thresholds) Evaluate(h *pb.Health, receivedAt, now time.Time, interval time.Duration, online bool) Result {
	if h == nil {
		return Result{Unknown, []string{"no health report from this worker (older version?)"}}
	}
	if !online {
		return Result{Unknown, []string{"worker is offline: the last report is out of date"}}
	}
	if interval > 0 && t.StaleAfterIntervals > 0 {
		limit := time.Duration(float64(interval) * t.StaleAfterIntervals)
		if age := now.Sub(receivedAt); age > limit {
			return Result{Unknown, []string{fmt.Sprintf("no health report for %s (expected every %s)", age.Round(time.Second), interval.Round(time.Second))}}
		}
	}
	var r Result
	worst := OK
	bump := func(s Status, format string, a ...any) {
		if s > worst {
			worst = s
		}
		r.Reasons = append(r.Reasons, fmt.Sprintf(format, a...))
	}
	known := 0

	if h.DiskTotalBytes > 0 {
		known++
		free := pct(h.DiskFreeBytes, h.DiskTotalBytes)
		switch {
		case free < t.DiskFreeCritPct:
			bump(Critical, "disk %.1f%% free (%s of %s) < %.0f%%", free, bytesStr(h.DiskFreeBytes), bytesStr(h.DiskTotalBytes), t.DiskFreeCritPct)
		case free < t.DiskFreeWarnPct:
			bump(Warn, "disk %.1f%% free (%s of %s) < %.0f%%", free, bytesStr(h.DiskFreeBytes), bytesStr(h.DiskTotalBytes), t.DiskFreeWarnPct)
		}
	}
	if h.MemTotalBytes > 0 && h.MemAvailableBytes > 0 {
		known++
		avail := pct(h.MemAvailableBytes, h.MemTotalBytes)
		switch {
		case avail < t.MemAvailCritPct:
			bump(Critical, "memory %.1f%% available (%s of %s) < %.0f%%", avail, bytesStr(h.MemAvailableBytes), bytesStr(h.MemTotalBytes), t.MemAvailCritPct)
		case avail < t.MemAvailWarnPct:
			bump(Warn, "memory %.1f%% available (%s of %s) < %.0f%%", avail, bytesStr(h.MemAvailableBytes), bytesStr(h.MemTotalBytes), t.MemAvailWarnPct)
		}
	}
	if h.Load1 != nil && h.CpuCores > 0 {
		known++
		cores := float64(h.CpuCores)
		switch l := h.GetLoad1(); {
		case l > t.LoadCritPerCore*cores:
			bump(Critical, "load %.1f > %.1f (%.1fx %d cores)", l, t.LoadCritPerCore*cores, t.LoadCritPerCore, h.CpuCores)
		case l > t.LoadWarnPerCore*cores:
			bump(Warn, "load %.1f > %.1f (%.1fx %d cores)", l, t.LoadWarnPerCore*cores, t.LoadWarnPerCore, h.CpuCores)
		}
	}
	switch h.GpuDevice {
	case pb.GpuDeviceState_GPU_DEVICE_FAILED:
		known++
		why := "GPU device failed"
		if h.GpuDetail != "" {
			why += ": " + h.GpuDetail
		}
		bump(Critical, "%s", why)
	case pb.GpuDeviceState_GPU_DEVICE_OK:
		known++
	}
	if known == 0 {
		return Result{Unknown, []string{"the worker's platform reported no usable metrics"}}
	}
	r.Status = worst
	return r
}

func pct(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) / float64(whole) * 100
}

func bytesStr(n uint64) string {
	const unit = 1024.0
	v := float64(n)
	for _, s := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
		if v < unit || s == "TiB" {
			if s == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", v, s)
		}
		v /= unit
	}
	return fmt.Sprintf("%d B", n)
}
