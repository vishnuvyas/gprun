package slots

import (
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAcquireRelease(t *testing.T) {
	tb := New(4, []int{0, 2})
	if c, g := tb.Totals(); c != 4 || g != 2 {
		t.Fatalf("totals %d %d", c, g)
	}
	a, err := tb.Acquire(2, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.CPU) != 2 || a.CPU[0] != 0 || a.CPU[1] != 1 || !a.HasGPU() || a.GPUIndex != 0 || a.GPUSlot() != 0 {
		t.Fatalf("alloc %+v", a)
	}
	b, err := tb.Acquire(1, true)
	if err != nil || b.GPUIndex != 2 || b.GPUSlot() != 1 || b.CPU[0] != 2 {
		t.Fatalf("second alloc %+v err %v", b, err)
	}
	// GPU slots exhausted: a third GPU job is busy even though cpu slots remain.
	if _, err := tb.Acquire(1, true); err == nil {
		t.Fatal("third gpu job fit on 2 gpu slots")
	} else {
		var be *BusyError
		if !errors.As(err, &be) || be.Never || be.FreeCPU != 1 || be.FreeGPU != 0 {
			t.Fatalf("busy error %+v", err)
		}
	}
	// A cpu-only job still fits.
	c, err := tb.Acquire(1, false)
	if err != nil || c.HasGPU() || c.GPUIndex != -1 {
		t.Fatalf("cpu job %+v %v", c, err)
	}
	if cpu, gpu := tb.Free(); cpu != 0 || gpu != 0 {
		t.Fatalf("free %d %d", cpu, gpu)
	}
	a.Release()
	a.Release() // idempotent: must not free someone else's slots
	if cpu, gpu := tb.Free(); cpu != 2 || gpu != 1 {
		t.Fatalf("after release free %d %d", cpu, gpu)
	}
	d, err := tb.Acquire(2, true) // reuses a's slots
	if err != nil || d.GPUIndex != 0 {
		t.Fatalf("reuse %+v %v", d, err)
	}
	b.Release()
	c.Release()
	d.Release()
	if cpu, gpu := tb.Free(); cpu != 4 || gpu != 2 || tb.Held() != 0 {
		t.Fatalf("leak: free %d %d held %d", cpu, gpu, tb.Held())
	}
}

func TestNeverFits(t *testing.T) {
	tb := New(2, nil)
	for _, c := range []struct {
		cpu int
		gpu bool
	}{{3, false}, {1, true}} {
		_, err := tb.Acquire(c.cpu, c.gpu)
		var be *BusyError
		if !errors.As(err, &be) || !be.Never {
			t.Errorf("Acquire(%d,%v) = %v, want a Never error", c.cpu, c.gpu, err)
		}
	}
	if a, err := tb.Acquire(0, false); err != nil || len(a.CPU) != 1 {
		t.Errorf("cpu=0 must mean the minimum of 1 slot: %+v %v", a, err)
	}
}

// Many goroutines hammer the table: at no time may more than the total be held, every slot id is
// held by at most one allocation, and everything is free at the end.
func TestConcurrentNoOversubscription(t *testing.T) {
	const cpus, gpus = 8, 2
	tb := New(cpus, []int{0, 1})
	var inCPU, inGPU atomic.Int64
	owners := make([]atomic.Int64, cpus)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for i := 0; i < 400; i++ {
				need := 1 + r.Intn(3)
				wantGPU := r.Intn(3) == 0
				a, err := tb.Acquire(need, wantGPU)
				if err != nil {
					continue
				}
				if n := inCPU.Add(int64(len(a.CPU))); n > cpus {
					t.Errorf("%d cpu slots held, total %d", n, cpus)
				}
				if a.HasGPU() {
					if n := inGPU.Add(1); n > gpus {
						t.Errorf("%d gpu slots held, total %d", n, gpus)
					}
				}
				for _, id := range a.CPU {
					if owners[id].Add(1) != 1 {
						t.Errorf("cpu slot %d held twice", id)
					}
				}
				for _, id := range a.CPU {
					owners[id].Add(-1)
				}
				inCPU.Add(-int64(len(a.CPU)))
				if a.HasGPU() {
					inGPU.Add(-1)
				}
				a.Release()
				if r.Intn(4) == 0 {
					a.Release()
				}
			}
		}(int64(g))
	}
	wg.Wait()
	if cpu, gpu := tb.Free(); cpu != cpus || gpu != gpus || tb.Held() != 0 {
		t.Fatalf("slot leak: free %d/%d cpu %d/%d gpu, held %d", cpu, cpus, gpu, gpus, tb.Held())
	}
}

func TestAcquireFitFilter(t *testing.T) {
	tb := New(4, []int{0, 1}) // adapter 1 is the only "big" one
	big := func(a int) bool { return a == 1 }
	a, err := tb.AcquireFit(1, true, big)
	if err != nil || a.GPUIndex != 1 || a.GPUSlot() != 1 {
		t.Fatalf("got %+v %v", a, err)
	}
	// The small slot is free, but the filter excludes it: busy, not "never".
	_, err = tb.AcquireFit(1, true, big)
	var be *BusyError
	if !errors.As(err, &be) || be.Never || be.FreeGPU != 0 || be.TotalGPU != 1 {
		t.Fatalf("want busy, got %+v", err)
	}
	if _, err = tb.AcquireFit(1, true, func(int) bool { return false }); !errors.As(err, &be) || !be.Never {
		t.Fatalf("no slot can ever fit: %+v", err)
	}
	b, err := tb.Acquire(1, true) // unfiltered takes the small one
	if err != nil || b.GPUIndex != 0 {
		t.Fatalf("got %+v %v", b, err)
	}
	a.Release()
	b.Release()
}
