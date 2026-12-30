// Package slots is a worker's slot table (DIST.md section 10): one CPU slot per core the worker
// advertises and one GPU slot per GPU adapter. A job reserves its slots atomically when the
// worker accepts it and gives them back exactly once when it ends, whatever the outcome.
//
// CPU slots are accounting, not pinning: holding one does not bind the job to a core.
package slots

import (
	"fmt"
	"sync"
)

// Table is the slot table. All methods are safe for concurrent use.
type Table struct {
	mu   sync.Mutex
	cpu  []uint64 // owner of each CPU slot: an Alloc id, 0 = free
	gpu  []gpuSlot
	next uint64
	live map[uint64]*Alloc
}

type gpuSlot struct {
	adapter int // adapter index this slot stands for
	owner   uint64
}

// New builds a table with cpuSlots CPU slots and one GPU slot per entry of gpuAdapters (the
// adapter index each GPU slot stands for, in slot order).
func New(cpuSlots int, gpuAdapters []int) *Table {
	if cpuSlots < 0 {
		cpuSlots = 0
	}
	t := &Table{cpu: make([]uint64, cpuSlots), live: map[uint64]*Alloc{}}
	for _, a := range gpuAdapters {
		t.gpu = append(t.gpu, gpuSlot{adapter: a})
	}
	return t
}

// BusyError is returned by Acquire when the request does not fit right now.
type BusyError struct {
	NeedCPU, FreeCPU, TotalCPU int
	NeedGPU                    bool
	FreeGPU, TotalGPU          int
	// Never is true when the request could not fit even on an idle table (more CPU slots than the
	// worker has, or a GPU slot on a worker without any).
	Never bool
}

func (e *BusyError) Error() string {
	gpu := ""
	if e.NeedGPU {
		gpu = fmt.Sprintf(" and 1 gpu slot (%d/%d free)", e.FreeGPU, e.TotalGPU)
	}
	if e.Never {
		return fmt.Sprintf("job needs %d cpu slot(s)%s; this worker only has %d cpu / %d gpu slot(s)", e.NeedCPU, gpu, e.TotalCPU, e.TotalGPU)
	}
	return fmt.Sprintf("no free slots: job needs %d cpu slot(s) (%d/%d free)%s", e.NeedCPU, e.FreeCPU, e.TotalCPU, gpu)
}

// Acquire reserves cpu CPU slots (at least 1) and, if gpu is set, one GPU slot. It either takes
// everything or nothing. The lowest free slot ids are used.
func (t *Table) Acquire(cpu int, gpu bool) (*Alloc, error) { return t.AcquireFit(cpu, gpu, nil) }

// AcquireFit is Acquire with a filter on the GPU slot: only slots whose adapter index satisfies
// gpuOK (nil = any) can be given to the job (for example "at least this much buffer memory").
func (t *Table) AcquireFit(cpu int, gpu bool, gpuOK func(adapter int) bool) (*Alloc, error) {
	if cpu < 1 {
		cpu = 1
	}
	ok := func(g gpuSlot) bool { return gpuOK == nil || gpuOK(g.adapter) }
	t.mu.Lock()
	defer t.mu.Unlock()
	freeCPU, _ := t.freeLocked()
	freeGPU, fitGPU := 0, 0 // free slots that satisfy the filter; slots that do at all
	for _, g := range t.gpu {
		if ok(g) {
			fitGPU++
			if g.owner == 0 {
				freeGPU++
			}
		}
	}
	if cpu > freeCPU || (gpu && freeGPU == 0) {
		return nil, &BusyError{
			NeedCPU: cpu, FreeCPU: freeCPU, TotalCPU: len(t.cpu),
			NeedGPU: gpu, FreeGPU: freeGPU, TotalGPU: fitGPU,
			Never: cpu > len(t.cpu) || (gpu && fitGPU == 0),
		}
	}
	t.next++
	a := &Alloc{t: t, id: t.next, GPUIndex: -1, gpuPos: -1}
	for i := range t.cpu {
		if len(a.CPU) == cpu {
			break
		}
		if t.cpu[i] == 0 {
			t.cpu[i] = a.id
			a.CPU = append(a.CPU, i)
		}
	}
	if gpu {
		for i := range t.gpu {
			if t.gpu[i].owner == 0 && ok(t.gpu[i]) {
				t.gpu[i].owner = a.id
				a.gpuPos, a.GPUIndex = i, t.gpu[i].adapter
				break
			}
		}
	}
	t.live[a.id] = a
	return a, nil
}

func (t *Table) freeLocked() (cpu, gpu int) {
	for _, o := range t.cpu {
		if o == 0 {
			cpu++
		}
	}
	for _, g := range t.gpu {
		if g.owner == 0 {
			gpu++
		}
	}
	return
}

// Free returns the number of free CPU and GPU slots.
func (t *Table) Free() (cpu, gpu int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.freeLocked()
}

// Totals returns the number of CPU and GPU slots.
func (t *Table) Totals() (cpu, gpu int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.cpu), len(t.gpu)
}

// Held returns how many allocations are live (not yet released).
func (t *Table) Held() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.live)
}

// Alloc is what one job holds. Release is idempotent.
type Alloc struct {
	t  *Table
	id uint64

	CPU      []int // CPU slot ids held (0-based)
	GPUIndex int   // adapter index of the GPU slot held, -1 = none
	gpuPos   int   // position of that slot in the table
	released bool
}

// HasGPU reports whether the allocation holds a GPU slot.
func (a *Alloc) HasGPU() bool { return a.gpuPos >= 0 }

// GPUSlot is the position of the held GPU slot in the table (index into the worker's list of
// GPU slots, not the adapter index), or -1.
func (a *Alloc) GPUSlot() int { return a.gpuPos }

// Release gives every held slot back. Calling it again (or on nil) does nothing.
func (a *Alloc) Release() {
	if a == nil {
		return
	}
	t := a.t
	t.mu.Lock()
	defer t.mu.Unlock()
	if a.released {
		return
	}
	a.released = true
	for _, i := range a.CPU {
		if t.cpu[i] == a.id {
			t.cpu[i] = 0
		}
	}
	if a.gpuPos >= 0 && t.gpu[a.gpuPos].owner == a.id {
		t.gpu[a.gpuPos].owner = 0
	}
	delete(t.live, a.id)
}
