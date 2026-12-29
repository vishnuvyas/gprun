package server

import (
	"time"

	"gpurun/internal/pb"
)

func (s *Server) wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Server) schedLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.wakeCh:
			s.mu.Lock()
			s.scheduleLocked()
			s.mu.Unlock()
		case <-s.closingCh:
			return
		}
	}
}

func workerMem(w *worker) uint64 {
	if w.avail != nil {
		return w.avail.MemoryBytes
	}
	if w.caps != nil && w.caps.Total != nil {
		return w.caps.Total.MemoryBytes
	}
	return 0
}

// fits reports whether worker w may be offered job j now.
func fits(j *job, w *worker, now time.Time) bool {
	if w.sess == nil || w.draining || w.caps == nil || len(w.running) >= w.maxJobs() {
		return false
	}
	if until, ok := j.cooldown[w.id]; ok && now.Before(until) {
		return false
	}
	r := j.spec.Requirements
	if r == nil {
		return true
	}
	c := w.caps
	if r.Gpu && c.Gpu == nil {
		return false
	}
	if r.MinMemoryBytes > workerMem(w) {
		return false
	}
	if r.MinCpuCores > 0 {
		cores := uint32(0)
		if w.avail != nil && w.avail.CpuCores > 0 {
			cores = w.avail.CpuCores
		} else if c.Total != nil {
			cores = c.Total.CpuCores
		}
		if r.MinCpuCores > cores {
			return false
		}
	}
	if r.MinGpuBufferBytes > 0 && (c.Gpu == nil || c.Gpu.MaxBufferSize < r.MinGpuBufferBytes) {
		return false
	}
	if r.MinAbiVersion > c.AbiVersion {
		return false
	}
	if r.Worker != "" && r.Worker != w.name && r.Worker != w.id {
		return false
	}
	for k, v := range r.Labels {
		if got, ok := c.Labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// better reports whether a is a better choice than b for job j: CPU-only workers first for
// non-GPU jobs, then most free memory, then least loaded, then name (deterministic).
func better(j *job, a, b *worker) bool {
	if !j.spec.GetRequirements().GetGpu() {
		ag, bg := a.caps.Gpu != nil, b.caps.Gpu != nil
		if ag != bg {
			return !ag
		}
	}
	if ma, mb := workerMem(a), workerMem(b); ma != mb {
		return ma > mb
	}
	if len(a.running) != len(b.running) {
		return len(a.running) < len(b.running)
	}
	if a.name != b.name {
		return a.name < b.name
	}
	return a.id < b.id
}

// scheduleLocked offers queued jobs, FIFO among those that fit, one offer per free worker slot.
func (s *Server) scheduleLocked() {
	if len(s.queue) == 0 || s.closing {
		return
	}
	now := s.now()
	var cands []*worker
	for _, w := range s.workers {
		if w.sess != nil && !w.draining && w.caps != nil && len(w.running) < w.maxJobs() {
			cands = append(cands, w)
		}
	}
	for i := 0; i < len(s.queue) && len(cands) > 0; {
		j := s.queue[i]
		var best *worker
		for _, w := range cands {
			if fits(j, w, now) && (best == nil || better(j, w, best)) {
				best = w
			}
		}
		if best == nil {
			i++
			continue
		}
		if !s.send(best.sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{
			JobId: j.id, Attempt: j.attempt, Spec: j.spec}}}) {
			for k, w := range cands {
				if w == best {
					cands = append(cands[:k], cands[k+1:]...)
					break
				}
			}
			continue
		}
		j.workerID, j.workerName = best.id, best.name
		j.offered = true
		best.running[j.id] = j
		s.setStatusLocked(j, pb.JobStatus_OFFERED, "offered to "+best.name, nil)
		// the job left the queue: index i now holds the next one
		if len(best.running) >= best.maxJobs() {
			for k, w := range cands {
				if w == best {
					cands = append(cands[:k], cands[k+1:]...)
					break
				}
			}
		}
	}
}
