package server

import (
	"fmt"
	"sort"
	"strings"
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

// shareRoots are the logical shares a job's inputs use.
type shareRoots struct {
	need []string // roots whose files exist only on the share (no blob in the server's store): required
	want []string // every root used: preferred when choosing a worker
}

// sharesFor computes (once) which shares job j needs. A shared input whose blob the server holds
// can always be streamed, so its share is only a preference; one without a stored blob makes the
// share a hard requirement. Caller holds s.mu.
func (s *Server) sharesFor(j *job) *shareRoots {
	if j.roots != nil {
		return j.roots
	}
	need, want := map[string]bool{}, map[string]bool{}
	for _, in := range j.spec.GetInputs() {
		sh := in.GetShared()
		if sh == nil {
			continue
		}
		want[sh.Root] = true
		if in.Blob == nil {
			need[sh.Root] = true
			continue
		}
		if _, err := s.tstore.Store.Stat(in.Blob.Digest); err != nil {
			need[sh.Root] = true
		}
	}
	keys := func(m map[string]bool) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	j.roots = &shareRoots{need: keys(need), want: keys(want)}
	return j.roots
}

func hasShares(w *worker, roots []string) bool {
	for _, r := range roots {
		if _, ok := w.caps.GetShares()[r]; !ok {
			return false
		}
	}
	return true
}

func countShares(w *worker, roots []string) int {
	n := 0
	for _, r := range roots {
		if _, ok := w.caps.GetShares()[r]; ok {
			n++
		}
	}
	return n
}

// queueReasonLocked explains why a queued job has not been offered yet, when the cause is one a
// submitter cannot see from the worker list alone: a missing share, or slots (the job needs
// more cpu slots than any worker has, or every suitable worker's slots are taken).
func (s *Server) queueReasonLocked(j *job) string {
	reason := s.resourceReasonLocked(j)
	if reason == "" {
		reason = j.heldNote
	}
	pos := s.qposLocked(j)
	if pos <= 1 {
		return reason
	}
	// The queue is ordered by priority (higher first), then by submit time. Only a job behind
	// jobs of HIGHER priority is told so: waiting behind older jobs of equal priority is the
	// ordinary FIFO case, and the position says it.
	higher := 0
	for _, q := range s.queueOrderLocked()[:pos-1] {
		if q.priority > j.priority {
			higher++
		}
	}
	switch {
	case reason == "" && higher > 0:
		return fmt.Sprintf("%d higher-priority job(s) ahead of it in the queue (queue position %d, priority %d)", higher, pos, j.priority)
	case reason != "" && higher > 0:
		return fmt.Sprintf("%s; %d higher-priority job(s) ahead (queue position %d, priority %d)", reason, higher, pos, j.priority)
	case reason != "":
		return fmt.Sprintf("%s; queue position %d", reason, pos)
	}
	return ""
}

// resourceReasonLocked is the part of the reason that is about shares and slots.
func (s *Server) resourceReasonLocked(j *job) string {
	if need := s.sharesFor(j).need; len(need) > 0 {
		connected, ok := 0, 0
		for _, w := range s.workers {
			if w.sess == nil || w.caps == nil {
				continue
			}
			connected++
			if hasShares(w, need) {
				ok++
			}
		}
		list := strings.Join(need, ", ")
		switch {
		case connected == 0:
			return fmt.Sprintf("needs shared file share(s) %s; no worker is connected", list)
		case ok == 0:
			return fmt.Sprintf("needs shared file share(s) %s; none of the %d connected worker(s) advertise all of them", list, connected)
		}
	}
	return s.slotReasonLocked(j)
}

// canOffer reports whether worker w may be offered job j now (shares included). v is w's slot
// usage and res the slots held back on w for an older job (see scheduleLocked).
func (s *Server) canOffer(j *job, w *worker, now time.Time, v slotView, res slotRes) bool {
	if need := s.sharesFor(j).need; len(need) > 0 && (w.caps == nil || !hasShares(w, need)) {
		return false
	}
	return fitsRes(j, w, now, v, res)
}

// fits checks everything except shares.
func fits(j *job, w *worker, now time.Time) bool { return fitsRes(j, w, now, w.slotView(), slotRes{}) }

// fitsRes is fits with the worker's slot view and `res` slots held back for an older job.
func fitsRes(j *job, w *worker, now time.Time, v slotView, res slotRes) bool {
	if w.sess == nil || w.noNewWork() || w.caps == nil {
		return false
	}
	if until, ok := j.cooldown[w.id]; ok && now.Before(until) {
		return false
	}
	return matches(j, w) && slotsFree(j, w, v, res)
}

// matches checks every requirement that does not depend on what the worker is doing right now:
// capabilities, labels, pinning and the slot capacity the worker has at all.
func matches(j *job, w *worker) bool {
	return w.caps != nil && slotsCapable(j, w) && matchesIgnoringSlots(j, w)
}

// matchesIgnoringSlots is matches without the slot-capacity condition.
func matchesIgnoringSlots(j *job, w *worker) bool {
	if w.caps == nil {
		return false
	}
	if !migrationAllows(j, w) {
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
func (s *Server) better(j *job, a, b *worker) bool {
	// Workers that can read the job's shares in place avoid streaming multi-GB inputs.
	if want := s.sharesFor(j).want; len(want) > 0 {
		if na, nb := countShares(a, want), countShares(b, want); na != nb {
			return na > nb
		}
	}
	return better(j, a, b)
}

func better(j *job, a, b *worker) bool {
	needC, needG := jobNeed(j)
	if !needG {
		ag, bg := a.caps.Gpu != nil, b.caps.Gpu != nil
		if ag != bg {
			return !ag
		}
		// Among GPU workers, do not strand GPU slots: a CPU job that leaves fewer cores than
		// idle GPUs makes those GPUs unusable until it ends.
		if sa, sb := strandedGPU(a, needC), strandedGPU(b, needC); sa != sb {
			return sa < sb
		}
	}
	if ma, mb := workerMem(a), workerMem(b); ma != mb {
		return ma > mb
	}
	if fa, fb := a.slotView().freeCPU, b.slotView().freeCPU; fa != fb {
		return fa > fb
	}
	if a.name != b.name {
		return a.name < b.name
	}
	return a.id < b.id
}

// scheduleLocked offers queued jobs, FIFO among those that fit, as long as workers have free
// slots. A job that is blocked only because a worker lacks free CPU slots (a multi-core job
// waiting for cores) reserves the free slots of the worker closest to fitting it, so younger
// jobs cannot keep it waiting forever by always taking the slots that free up.
func (s *Server) scheduleLocked() {
	if len(s.queue) == 0 || s.closing {
		return
	}
	now := s.now()
	var live []*worker
	views := map[*worker]slotView{}
	for _, w := range s.workers {
		if w.sess != nil && !w.noNewWork() && w.caps != nil {
			if v := w.slotView(); v.freeCPU > 0 {
				live = append(live, w)
				views[w] = v
			}
		}
	}
	res := map[*worker]slotRes{}
	owner := map[*worker]*job{}   // the queued job that holds back each worker's free slots
	order := s.queueOrderLocked() // s.queue itself unless --sjf-tiebreak reorders equal priorities
	copied := s.cfg.SJFTiebreak && len(s.queue) > 1
	walk := func() []*job { // the live queue shrinks as jobs are offered; a reordered copy does not
		if copied {
			return order
		}
		return s.queue
	}
	for _, q := range s.queue {
		q.heldNote = ""
	}
	drop := func(w *worker) {
		for k, x := range live {
			if x == w {
				live = append(live[:k], live[k+1:]...)
				return
			}
		}
	}
	for i := 0; i < len(walk()) && len(live) > 0; {
		j := walk()[i]
		var best *worker
		for _, w := range live {
			if s.canOffer(j, w, now, views[w], res[w]) && (best == nil || s.better(j, w, best)) {
				best = w
			}
		}
		if best == nil {
			j.heldNote = s.heldNoteLocked(j, live, now, views, owner)
			s.reserveLocked(j, live, now, views, res, owner)
			i++
			continue
		}
		_, needG0 := jobNeed(j)
		if !s.send(best.sess, &pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{
			JobId: j.id, Attempt: j.attempt, Spec: j.spec, ResumeFrom: j.latestCkpt(),
			// the estimate for the hardware this job is about to run on
			EtaPrior: s.priorLocked(j, workerClassOf(best.caps, needG0))}}}) {
			drop(best)
			continue
		}
		j.workerID, j.workerName = best.id, best.name
		j.offered = true
		j.resumedAttempt = j.latestCkpt() != nil
		j.slots = nil
		best.running[j.id] = j
		s.setStatusLocked(j, pb.JobStatus_OFFERED, "offered to "+best.name, nil)
		// the job left the queue: index i now holds the next one (in a reordered copy it does not)
		if copied {
			i++
		}
		v := views[best]
		needC, needG := jobNeed(j)
		v.freeCPU -= needC
		if needG {
			v.freeGPU--
		}
		views[best] = v
		if v.freeCPU <= 0 {
			drop(best)
		}
	}
}

// reserveLocked holds back, for job j (which no worker could take), the free CPU slots of the
// suitable worker that has the most of them, when the CPU slots are what j is waiting for.
func (s *Server) reserveLocked(j *job, live []*worker, now time.Time, views map[*worker]slotView, res map[*worker]slotRes, owner map[*worker]*job) {
	needC, needG := jobNeed(j)
	var target *worker
	for _, w := range live {
		if until, ok := j.cooldown[w.id]; ok && now.Before(until) {
			continue
		}
		if need := s.sharesFor(j).need; len(need) > 0 && !hasShares(w, need) {
			continue
		}
		if !matches(j, w) || views[w].freeCPU-res[w].cpu >= needC {
			continue // cannot ever run it, or the cpu slots are not what blocks it
		}
		if target == nil || views[w].freeCPU-res[w].cpu > views[target].freeCPU-res[target].cpu ||
			(views[w].freeCPU-res[w].cpu == views[target].freeCPU-res[target].cpu && s.better(j, w, target)) {
			target = w
		}
	}
	if target == nil {
		return
	}
	r := res[target]
	if free := views[target].freeCPU - r.cpu; free > 0 {
		r.cpu += free
		owner[target] = j
	}
	if needG && views[target].freeGPU-r.gpu > 0 {
		r.gpu++
	}
	res[target] = r
}

// heldNoteLocked explains a job that could run right now on some worker if an earlier (higher
// priority or older) job that is waiting for cores were not holding that worker's free slots back.
func (s *Server) heldNoteLocked(j *job, live []*worker, now time.Time, views map[*worker]slotView, owner map[*worker]*job) string {
	for _, w := range live {
		h := owner[w]
		if h == nil || h == j {
			continue
		}
		if s.canOffer(j, w, now, views[w], slotRes{}) {
			needC, _ := jobNeed(h)
			return fmt.Sprintf("free slots on %s are held for job %s (priority %d), which is ahead of it in the queue and needs %d cpu slots", w.name, h.id, h.priority, needC)
		}
	}
	return ""
}
