package health

import (
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
)

func f64(v float64) *float64 { return &v }

func base() *pb.Health {
	return &pb.Health{
		CpuCores: 8, Load1: f64(1),
		MemTotalBytes: 100 << 30, MemAvailableBytes: 50 << 30,
		DiskTotalBytes: 1000 << 30, DiskFreeBytes: 500 << 30,
		GpuDevice: pb.GpuDeviceState_GPU_DEVICE_OK,
	}
}

func TestEvaluateTable(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	iv := 15 * time.Second
	cases := []struct {
		name   string
		mut    func(h *pb.Health)
		age    time.Duration
		online bool
		want   Status
		reason string // substring of some reason
	}{
		{"all fine", func(h *pb.Health) {}, 0, true, OK, ""},
		{"disk 9% warn", func(h *pb.Health) { h.DiskFreeBytes = 90 << 30 }, 0, true, Warn, "disk 9.0% free"},
		{"disk exactly 10% ok", func(h *pb.Health) { h.DiskFreeBytes = 100 << 30 }, 0, true, OK, ""},
		{"disk 4% critical", func(h *pb.Health) { h.DiskFreeBytes = 40 << 30 }, 0, true, Critical, "disk 4.0% free"},
		{"mem 9% warn", func(h *pb.Health) { h.MemAvailableBytes = 9 << 30 }, 0, true, Warn, "memory 9.0% available"},
		{"mem 4% critical", func(h *pb.Health) { h.MemAvailableBytes = 4 << 30 }, 0, true, Critical, "memory 4.0% available"},
		{"load 1.6x warn", func(h *pb.Health) { h.Load1 = f64(12.8) }, 0, true, Warn, "load 12.8 > 12.0"},
		{"load exactly 1.5x ok", func(h *pb.Health) { h.Load1 = f64(12) }, 0, true, OK, ""},
		{"load 3.1x critical", func(h *pb.Health) { h.Load1 = f64(24.8) }, 0, true, Critical, "load 24.8 > 24.0"},
		{"gpu failed critical", func(h *pb.Health) { h.GpuDevice = pb.GpuDeviceState_GPU_DEVICE_FAILED; h.GpuDetail = "lost submission" }, 0, true, Critical, "GPU device failed: lost submission"},
		{"gpu unknown ignored", func(h *pb.Health) { h.GpuDevice = pb.GpuDeviceState_GPU_DEVICE_UNKNOWN }, 0, true, OK, ""},
		{"worst wins", func(h *pb.Health) { h.DiskFreeBytes = 90 << 30; h.MemAvailableBytes = 1 << 30 }, 0, true, Critical, "memory"},
		{"stale 46s", func(h *pb.Health) {}, 46 * time.Second, true, Unknown, "no health report for 46s"},
		{"fresh 44s", func(h *pb.Health) {}, 44 * time.Second, true, OK, ""},
		{"offline", func(h *pb.Health) {}, 0, false, Unknown, "offline"},
		{"nothing known", func(h *pb.Health) { *h = pb.Health{} }, 0, true, Unknown, "no usable metrics"},
		{"load unknown without cores", func(h *pb.Health) { h.CpuCores = 0; h.Load1 = f64(100) }, 0, true, OK, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := base()
			c.mut(h)
			got := Default.Evaluate(h, now.Add(-c.age), now, iv, c.online)
			if got.Status != c.want {
				t.Fatalf("status = %v (%v), want %v", got.Status, got.Reasons, c.want)
			}
			if c.want != OK && len(got.Reasons) == 0 {
				t.Fatal("no reasons")
			}
			if c.want == OK && len(got.Reasons) != 0 {
				t.Fatalf("unexpected reasons %v", got.Reasons)
			}
			if c.reason != "" && !strings.Contains(strings.Join(got.Reasons, "|"), c.reason) {
				t.Fatalf("reasons %q lack %q", got.Reasons, c.reason)
			}
		})
	}
	if r := Default.Evaluate(nil, now, now, iv, true); r.Status != Unknown {
		t.Fatalf("nil report: %v", r)
	}
}

func TestStatusString(t *testing.T) {
	for s, w := range map[Status]string{OK: "ok", Warn: "warn", Critical: "critical", Unknown: "unknown"} {
		if s.String() != w {
			t.Errorf("%d -> %s", s, s.String())
		}
	}
}
