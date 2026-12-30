package server

import "fmt"

// Slot accounting (DIST.md section 10). The server never keeps a separate counter: a worker's slot
// usage is always derived from the jobs assigned to it (worker.running: OFFERED..UPLOADING,
// orphaned ones included), so it is rebuilt for free after a server restart or a worker
// reconnect and cannot drift. Assigning is adding to that map, finishing is deleting from it.

// slotView is a worker's slot capacity and current usage as the server sees it.
type slotView struct {
	totalCPU, totalGPU int
	freeCPU, freeGPU   int
	// sharedGPU marks a pre-slot worker: its one GPU is shared by all its jobs, so GPU slots never
	// limit what it takes.
	sharedGPU bool
}

// slotRes is a number of slots held back on a worker for an older, blocked job.
type slotRes struct{ cpu, gpu int }

// jobNeed is the slot demand of a job: requirements.cpu_slots (0 means 1) CPU slots, plus one GPU
// slot when it needs a GPU.
func jobNeed(j *job) (cpu int, gpu bool) {
	r := j.spec.GetRequirements()
	cpu = int(r.GetCpuSlots())
	if cpu < 1 {
		cpu = 1
	}
	return cpu, r.GetGpu()
}

// slotTotals is the number of CPU and GPU slots a worker has. A worker that predates slots
// (caps.cpu_slots == 0) has max_concurrent_jobs CPU slots and, if it has a GPU, enough GPU
// slots never to be the limit: the old model shared one GPU between all its jobs.
func (w *worker) slotTotals() (cpu, gpu int) {
	if w.caps == nil {
		return 0, 0
	}
	if w.caps.CpuSlots > 0 {
		cpu = int(w.caps.CpuSlots)
		gpu = len(w.caps.GpuSlots)
		if gpu == 0 && w.caps.Gpu != nil {
			gpu = 1
		}
		return
	}
	cpu = w.maxJobs()
	if w.caps.Gpu != nil {
		gpu = cpu
	}
	return
}

// gpuSlotsFitting is how many of the worker's GPU slots can satisfy a min_gpu_buffer_bytes
// requirement (all of them when there is none).
func (w *worker) gpuSlotsFitting(minBuffer uint64) int {
	_, total := w.slotTotals()
	if minBuffer == 0 || total == 0 {
		return total
	}
	if len(w.caps.GpuSlots) == 0 { // legacy: one GPU description
		if w.caps.Gpu != nil && w.caps.Gpu.MaxBufferSize >= minBuffer {
			return total
		}
		return 0
	}
	n := 0
	for _, g := range w.caps.GpuSlots {
		if g.GetInfo().GetMaxBufferSize() >= minBuffer {
			n++
		}
	}
	return n
}

// slotView computes the worker's capacity and what its assigned jobs hold.
func (w *worker) slotView() slotView {
	v := slotView{}
	v.totalCPU, v.totalGPU = w.slotTotals()
	usedC, usedG := 0, 0
	for _, j := range w.running {
		c, g := jobNeed(j)
		usedC += c
		if g {
			usedG++
		}
	}
	v.freeCPU, v.freeGPU = max(0, v.totalCPU-usedC), max(0, v.totalGPU-usedG)
	if w.caps != nil && w.caps.CpuSlots == 0 && v.totalGPU > 0 {
		v.sharedGPU, v.totalGPU, v.freeGPU = true, 1, 1
	}
	return v
}

// slotsCapable reports whether the worker has the slots a job needs at all (ignoring use):
// enough CPU slots, and for a GPU job (or one with a GPU buffer requirement) a suitable GPU slot.
func slotsCapable(j *job, w *worker) bool {
	needC, needG := jobNeed(j)
	totC, _ := w.slotTotals()
	if needC > totC {
		return false
	}
	r := j.spec.GetRequirements()
	if (needG || r.GetMinGpuBufferBytes() > 0) && w.gpuSlotsFitting(r.GetMinGpuBufferBytes()) == 0 {
		return false
	}
	return true
}

// slotsFree reports whether the job's slots are free on w, after holding back res.
func slotsFree(j *job, w *worker, v slotView, res slotRes) bool {
	needC, needG := jobNeed(j)
	if needC > v.freeCPU-res.cpu {
		return false
	}
	if needG && !v.sharedGPU {
		free := v.freeGPU - res.gpu
		// With a buffer requirement some GPU slots may be too small for the job. The server only
		// counts free slots, so it offers only when a suitable one is guaranteed to be free: more
		// free slots than there are unsuitable ones. (The worker still picks the slot and may
		// refuse as busy.)
		if min := j.spec.GetRequirements().GetMinGpuBufferBytes(); min > 0 {
			free -= v.totalGPU - w.gpuSlotsFitting(min)
		}
		if free < 1 {
			return false
		}
	}
	return true
}

// strandedGPU is how many idle GPU slots a worker would be unable to use if it took a CPU-only
// job of `cpu` slots: idle GPUs beyond the cores left over.
func strandedGPU(w *worker, cpu int) int {
	v := w.slotView()
	if v.sharedGPU {
		return 0
	}
	return max(0, v.freeGPU-(v.freeCPU-cpu))
}

// slotReasonLocked explains a queued job that is waiting for slots, or "" when it is not (it fits
// somewhere right now, no worker is connected, or the cause is something else).
func (s *Server) slotReasonLocked(j *job) string {
	needC, needG := jobNeed(j)
	var capable []*worker // connected workers that match everything but slot usage
	for _, w := range s.workers {
		if w.sess != nil && w.caps != nil && !w.noNewWork() && matchesIgnoringSlots(j, w) {
			capable = append(capable, w)
		}
	}
	if len(capable) == 0 {
		return ""
	}
	var fit []*worker // ... and have the slots at all
	maxCPU, maxName := 0, ""
	for _, w := range capable {
		if c, _ := w.slotTotals(); c > maxCPU || maxName == "" {
			maxCPU, maxName = c, w.name
		}
		if slotsCapable(j, w) {
			fit = append(fit, w)
		}
	}
	if len(fit) == 0 {
		if needC > maxCPU {
			return fmt.Sprintf("unschedulable: needs %d cpu slots but the largest suitable worker (%s) has %d; it stays queued until a bigger worker connects (or cancel it)", needC, maxName, maxCPU)
		}
		return "unschedulable: needs a gpu slot but no suitable connected worker has one (or none big enough for min_gpu_buffer_bytes); it stays queued until one connects (or cancel it)"
	}
	bestFreeCPU, bestName, anyGPUFree := -1, "", false
	for _, w := range fit {
		v := w.slotView()
		if slotsFree(j, w, v, slotRes{}) {
			return "" // there is room: the scheduler offers it momentarily
		}
		if v.freeCPU > bestFreeCPU {
			bestFreeCPU, bestName = v.freeCPU, w.name
		}
		if v.freeGPU > 0 || v.sharedGPU {
			anyGPUFree = true
		}
	}
	if needG && !anyGPUFree {
		return "no worker with a free GPU slot"
	}
	if needC > bestFreeCPU {
		return fmt.Sprintf("waiting for %d free cpu slots on any worker (the most free is %d on %s)", needC, bestFreeCPU, bestName)
	}
	return fmt.Sprintf("waiting for %d free cpu slots on any worker", needC)
}

// slotUsage is the CPU and GPU slots currently assigned on w.
func (w *worker) slotUsage() (cpu, gpu int) {
	v := w.slotView()
	return v.totalCPU - v.freeCPU, v.totalGPU - v.freeGPU
}
