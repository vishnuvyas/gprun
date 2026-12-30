package node

import "testing"

func TestParseMeminfo(t *testing.T) {
	in := []byte("MemTotal:       16000000 kB\nMemFree:          100000 kB\nMemAvailable:    8000000 kB\nBuffers: 1 kB\n")
	total, avail := parseMeminfo(in)
	if total != 16000000*1024 || avail != 8000000*1024 {
		t.Errorf("total=%d avail=%d", total, avail)
	}
	old := []byte("MemTotal: 1000 kB\nMemFree: 100 kB\nBuffers: 50 kB\nCached: 150 kB\n")
	total, avail = parseMeminfo(old)
	if total != 1000*1024 || avail != 300*1024 {
		t.Errorf("old kernel: total=%d avail=%d", total, avail)
	}
}

func TestParseLoadavg(t *testing.T) {
	l1, l5, l15, ok := parseLoadavg("0.52 1.25 2.50 1/312 9999\n")
	if !ok || l1 != 0.52 || l5 != 1.25 || l15 != 2.5 {
		t.Errorf("%v %v %v %v", l1, l5, l15, ok)
	}
	if _, _, _, ok := parseLoadavg("garbage"); ok {
		t.Error("garbage accepted")
	}
}
