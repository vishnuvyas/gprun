package server

import (
	"sort"
	"sync"
	"time"
)

// Change is a batch of state changes since the previous batch, for the web dashboard's live stream
// (internal/web). It names what changed; the subscriber asks the server for the current objects
// (Rows, WorkerViews), so a slow subscriber never sees stale data and the hub never copies state.
type Change struct {
	Jobs    []string // ids of jobs whose row changed
	Workers []string // ids of workers whose view changed
	Summary bool     // counts changed
	// Resync: changes were merged beyond what the batch can list (or the subscriber fell behind):
	// refetch everything you display.
	Resync bool
}

// changeInterval is how long marks are coalesced before they are delivered.
const changeInterval = 200 * time.Millisecond

// maxPendingIDs bounds the ids remembered for a subscriber that is not keeping up; beyond it the
// batch degrades to Resync.
const maxPendingIDs = 5000

// maxQueueMarks bounds how many queued jobs are marked when the queue order changes (their
// queue_position moved); beyond it the batch is a Resync.
const maxQueueMarks = 1000

type subscriber struct {
	ch      chan Change
	pending Change // merged batches that did not fit in ch
	has     bool
}

// Subscription delivers Changes until Cancel.
type Subscription struct {
	C      <-chan Change
	cancel func()
}

// Cancel unsubscribes; C is not closed (the hub goroutine owns it), so just stop reading.
func (s *Subscription) Cancel() { s.cancel() }

type hub struct {
	mu         sync.Mutex
	jobs       map[string]struct{}
	workers    map[string]struct{}
	allWorkers bool
	queue      bool // the queue order changed: queued jobs' positions moved
	summary    bool
	subs       map[*subscriber]struct{}
}

func newHub() *hub {
	return &hub{jobs: map[string]struct{}{}, workers: map[string]struct{}{}, subs: map[*subscriber]struct{}{}}
}

func (h *hub) markJob(id string) {
	h.mu.Lock()
	if len(h.subs) > 0 && len(h.jobs) < maxPendingIDs {
		h.jobs[id] = struct{}{}
	}
	h.mu.Unlock()
}

func (h *hub) markWorker(id string) {
	h.mu.Lock()
	if len(h.subs) > 0 {
		h.workers[id] = struct{}{}
	}
	h.mu.Unlock()
}

// markAll is a job state change: the job, the queue order, the summary counts and every worker's
// slots/current list may have changed.
func (h *hub) markAll(jobID string) {
	h.mu.Lock()
	if len(h.subs) > 0 {
		if len(h.jobs) < maxPendingIDs {
			h.jobs[jobID] = struct{}{}
		}
		h.allWorkers, h.queue, h.summary = true, true, true
	}
	h.mu.Unlock()
}

func (h *hub) markSummary() {
	h.mu.Lock()
	h.summary = true
	h.mu.Unlock()
}

// markWorkers marks every worker (a worker connected or disconnected: counts and slot totals).
func (h *hub) markWorkers() {
	h.mu.Lock()
	if len(h.subs) > 0 {
		h.allWorkers, h.summary = true, true
	}
	h.mu.Unlock()
}

func (m *Change) merge(c Change) {
	m.Jobs = unionIDs(m.Jobs, c.Jobs)
	m.Workers = unionIDs(m.Workers, c.Workers)
	m.Summary = m.Summary || c.Summary
	m.Resync = m.Resync || c.Resync
	if len(m.Jobs) > maxPendingIDs || len(m.Workers) > maxPendingIDs {
		*m = Change{Summary: true, Resync: true}
	}
}

func unionIDs(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, x := range a {
		seen[x] = struct{}{}
	}
	for _, x := range b {
		if _, ok := seen[x]; !ok {
			a = append(a, x)
			seen[x] = struct{}{}
		}
	}
	return a
}

// Subscribe registers for change batches. The returned channel has a small buffer; a subscriber that
// does not drain it never blocks the server: its batches are merged (and degrade to Resync).
func (s *Server) Subscribe() *Subscription {
	sub := &subscriber{ch: make(chan Change, 8)}
	h := s.hub
	h.mu.Lock()
	h.subs[sub] = struct{}{}
	h.mu.Unlock()
	return &Subscription{C: sub.ch, cancel: func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}}
}

// hubLoop turns marks into batches every changeInterval until the server closes.
func (s *Server) hubLoop() {
	defer s.wg.Done()
	t := time.NewTicker(changeInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.flushHub()
		case <-s.closingCh:
			return
		}
	}
}

func (s *Server) flushHub() {
	h := s.hub
	h.mu.Lock()
	if len(h.subs) == 0 {
		h.jobs, h.workers = map[string]struct{}{}, map[string]struct{}{}
		h.allWorkers, h.queue, h.summary = false, false, false
		h.mu.Unlock()
		return
	}
	if len(h.jobs) == 0 && len(h.workers) == 0 && !h.allWorkers && !h.queue && !h.summary {
		// Nothing new: still try to drain merged batches of subscribers that were full.
		s.deliverPendingLocked()
		h.mu.Unlock()
		return
	}
	c := Change{Summary: h.summary}
	for id := range h.jobs {
		c.Jobs = append(c.Jobs, id)
	}
	for id := range h.workers {
		c.Workers = append(c.Workers, id)
	}
	allWorkers, queue := h.allWorkers, h.queue
	h.jobs, h.workers = map[string]struct{}{}, map[string]struct{}{}
	h.allWorkers, h.queue, h.summary = false, false, false
	h.mu.Unlock()

	if allWorkers || queue {
		s.mu.Lock()
		if allWorkers {
			for id := range s.workers {
				c.Workers = append(c.Workers, id)
			}
		}
		if queue {
			if len(s.queue) > maxQueueMarks {
				c.Resync = true
			}
			for i, j := range s.queue {
				if i >= maxQueueMarks {
					break
				}
				c.Jobs = append(c.Jobs, j.id)
			}
		}
		s.mu.Unlock()
		c.Jobs, c.Workers = uniq(c.Jobs), uniq(c.Workers)
	}
	sort.Strings(c.Jobs)
	sort.Strings(c.Workers)

	h.mu.Lock()
	for sub := range h.subs {
		if sub.has {
			sub.pending.merge(c)
		} else {
			sub.pending, sub.has = c, true
		}
	}
	s.deliverPendingLocked()
	h.mu.Unlock()
}

func uniq(ids []string) []string {
	return unionIDs(nil, ids)
}

// deliverPendingLocked hands each subscriber its merged batch if its channel has room.
func (s *Server) deliverPendingLocked() {
	for sub := range s.hub.subs {
		if !sub.has {
			continue
		}
		select {
		case sub.ch <- sub.pending:
			sub.pending, sub.has = Change{}, false
		default: // full: keep merging; never block the hub or the server
		}
	}
}
