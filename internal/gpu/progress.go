//go:build cgo

package gpu

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/cogentcore/webgpu/wgpu"
)

// Chunked submission, bounded in-flight work, and completion tracking.
//
// The backend submits recorded dispatches in chunks instead of one batch at Sync, so that
// completion of work is observable: a long wait on a big backlog then shows steady progress
// (used by the run watchdog as liveness) and a wait on a hung GPU shows none.
//
// DESIGN. Every wait on the GPU in this package is a NON-BLOCKING wgpu poll in a loop
// (device.Poll(false, nil) plus a short sleep), never device.Poll(true, ...). wgpu-native's
// blocking wait gives up after a fixed 5 s, returns "queue empty" although the GPU is still
// working, and from then on wgpu treats the submissions as finished: work that still depends
// on queue-write staging memory is silently lost (observed: 6800 of 10200 queued dispatches
// executed, no error, no log line). See DESIGN notes in wgpu.go and the tests. A polling wait
// has no such cap and is always correct.
//
// A non-blocking poll only says "the queue is empty", not "submission N is done", so completion is
// observed in batches: when the queue empties, everything submitted before the poll is done.
// To keep that observable at human timescales the host bounds the work it lets queue up: before
// a submission the host blocks until the queue has drained if
//   - the unfinished passes are estimated (from earlier completions) to hold queueAge of GPU
//     work, or the oldest unfinished submission is older than queueAge: progress at least
//     every ~queueAge,
//   - there are maxInflightSubs unfinished submissions, or
//   - unfinished submissions carry more than maxInflightBytes of queue writes (staging memory).
//
// The drain costs the GPU one small bubble (monitor wake-up + recording the next chunk) per
// queueAge of GPU time, well under 1%.
const (
	initialChunk = 8 // compute passes per submission until the first completion is measured
	minChunk     = 1
	maxChunk     = 64

	queueAge         = 250 * time.Millisecond
	maxInflightSubs  = 256
	maxInflightBytes = 256 << 20
	// pendingFlushBytes: queue writes not yet attached to a submission are pushed out with an
	// empty submission once they reach this size, so staging memory cannot pile up unsubmitted.
	pendingFlushBytes = 64 << 20

	pollMinSleep = 20 * time.Microsecond
	pollMaxSleep = 2 * time.Millisecond
)

// legacyBlockingWait switches every wait back to wgpu's blocking Poll(true, ...) and disables
// the in-flight bounds. It exists only so tests can demonstrate the failure the polling design
// prevents; it must never be set outside tests.
var legacyBlockingWait bool

// pollSleep is how long to sleep after `waited` of fruitless polling: a fraction of the wait
// so far, so short waits are answered quickly and long waits cost almost no CPU.
func pollSleep(waited time.Duration) time.Duration {
	return min(pollMaxSleep, max(pollMinSleep, waited/8))
}

// pollUntil polls the device (which runs wgpu callbacks) until done() reports true.
func pollUntil(dev *wgpu.Device, done func() bool) {
	start := time.Now()
	for {
		dev.Poll(false, nil)
		if done() {
			return
		}
		time.Sleep(pollSleep(time.Since(start)))
	}
}

type subJob struct {
	idx    wgpu.SubmissionIndex
	at     time.Time
	passes int
	bytes  uint64 // queue-write bytes that ride along with this submission
}

// progressMonitor tracks outstanding submissions on its own goroutine and timestamps their
// completion. It deliberately does not use wgpu completion callbacks: the Go binding hands C
// the address of a stack variable as callback userdata, which is unsafe for completions that
// arrive after the call has returned.
//
// While jobs are outstanding the monitor is the only goroutine polling the device, so Device
// methods that poll themselves (readRaw) must first drain it with waitIdle.
type progressMonitor struct {
	device *wgpu.Device
	queue  *wgpu.Queue
	legacy bool

	mu        sync.Mutex
	cond      *sync.Cond
	jobs      []subJob // unfinished submissions, oldest first
	submitted uint64
	completed uint64
	closed    bool
	done      chan struct{}
	lastDone  time.Time // guarded by mu
	perPass   time.Duration

	pendingBytes uint64 // queue writes issued since the last submission; host goroutine only

	last  atomic.Int64 // monotonic nanos of the last completion
	chunk atomic.Int32 // current passes-per-submission
}

func newProgressMonitor(dev *wgpu.Device, q *wgpu.Queue) *progressMonitor {
	m := &progressMonitor{device: dev, queue: q, legacy: legacyBlockingWait, done: make(chan struct{})}
	m.cond = sync.NewCond(&m.mu)
	m.chunk.Store(initialChunk)
	go m.run()
	return m
}

// overBudgetLocked reports whether the host should drain the queue before queueing more.
func (m *progressMonitor) overBudgetLocked(extraBytes uint64) bool {
	if m.legacy || len(m.jobs) == 0 {
		return false
	}
	if len(m.jobs) >= maxInflightSubs || time.Since(m.jobs[0].at) >= queueAge {
		return true
	}
	passes, bytes := 0, extraBytes
	for _, j := range m.jobs {
		passes += j.passes
		bytes += j.bytes
	}
	if bytes >= maxInflightBytes {
		return true
	}
	// Estimated GPU time still queued. The host records far faster than the GPU executes, so
	// the age of the oldest submission alone would let seconds of work pile up unobserved.
	if m.perPass == 0 {
		return passes >= 2*initialChunk // no measurement yet: stay shallow until one arrives
	}
	return time.Duration(passes)*m.perPass >= queueAge
}

// drainLocked blocks until every submission so far has completed.
func (m *progressMonitor) drainLocked() {
	for m.completed < m.submitted {
		m.cond.Wait()
	}
}

// throttle blocks (host goroutine) until the queue has drained, if too much work is in flight.
func (m *progressMonitor) throttle(extraBytes uint64) {
	m.mu.Lock()
	if m.overBudgetLocked(extraBytes) {
		m.drainLocked()
	}
	m.mu.Unlock()
}

// noteWrite accounts a queue write of n bytes about to be issued and bounds the staging
// memory it can pin. Host goroutine only.
func (m *progressMonitor) noteWrite(n uint64) {
	m.throttle(m.pendingBytes + n)
	if m.pendingBytes+n >= pendingFlushBytes {
		m.submit(nil, 0) // empty submission: flushes the pending writes (and counts them)
	}
	m.pendingBytes += n
}

// submit sends cmd (nil: just flush pending queue writes) to the GPU and hands it to the
// monitor. passes is the number of compute passes in cmd.
func (m *progressMonitor) submit(cmd *wgpu.CommandBuffer, passes int) {
	m.throttle(m.pendingBytes)
	var idx wgpu.SubmissionIndex
	if cmd != nil {
		idx = m.queue.Submit(cmd)
	} else {
		idx = m.queue.Submit()
	}
	m.mu.Lock()
	m.jobs = append(m.jobs, subJob{idx: idx, at: time.Now(), passes: passes, bytes: m.pendingBytes})
	m.pendingBytes = 0
	m.submitted++
	m.cond.Broadcast()
	m.mu.Unlock()
}

func (m *progressMonitor) run() {
	defer close(m.done)
	for {
		m.mu.Lock()
		for m.completed == m.submitted && !m.closed {
			m.cond.Wait()
		}
		if m.completed == m.submitted {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		if m.legacy {
			m.mu.Lock()
			j := m.jobs[0]
			m.mu.Unlock()
			m.device.Poll(true, &wgpu.WrappedSubmissionIndex{Queue: m.queue, SubmissionIndex: j.idx})
			m.complete(1)
			continue
		}
		start := time.Now()
		for {
			m.mu.Lock()
			snap := m.submitted // everything submitted before the poll is done once the queue is empty
			m.mu.Unlock()
			if m.device.Poll(false, nil) {
				m.complete(snap - m.completedNow())
				break
			}
			time.Sleep(pollSleep(time.Since(start)))
		}
	}
}

func (m *progressMonitor) completedNow() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.completed
}

// complete retires the n oldest outstanding submissions.
func (m *progressMonitor) complete(n uint64) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if n == 0 || int(n) > len(m.jobs) {
		n = uint64(len(m.jobs))
	}
	batch := m.jobs[:n]
	passes := 0
	for _, j := range batch {
		passes += j.passes
	}
	// Time this batch actually occupied the GPU: from when it could start (submitted, and the
	// previous batch finished) to now. An overestimate (host recording gaps count), which is
	// the safe direction for sizing chunks.
	start := batch[0].at
	if m.lastDone.After(start) {
		start = m.lastDone
	}
	m.lastDone = now
	if passes > 0 {
		sample := now.Sub(start) / time.Duration(passes)
		if m.perPass == 0 || sample < m.perPass {
			m.perPass = sample
		} else {
			m.perPass += (sample - m.perPass) / 4
		}
		c := int32(maxChunk)
		if m.perPass > 0 {
			c = int32(min(int64(maxChunk), max(int64(minChunk), int64(queueAge/4/m.perPass))))
		}
		m.chunk.Store(c)
	}
	m.jobs = append([]subJob(nil), m.jobs[n:]...)
	m.completed += n
	m.last.Store(monoNow())
	m.cond.Broadcast()
}

// waitIdle blocks until every submission so far has completed.
func (m *progressMonitor) waitIdle() {
	m.mu.Lock()
	m.drainLocked()
	m.mu.Unlock()
}

// markProgress records progress observed by the caller (e.g. a completed readback).
func (m *progressMonitor) markProgress() { m.last.Store(monoNow()) }

// close drains outstanding work and stops the goroutine.
func (m *progressMonitor) close() {
	m.waitIdle()
	m.mu.Lock()
	m.closed = true
	m.cond.Broadcast()
	m.mu.Unlock()
	<-m.done
}

func (m *progressMonitor) lastProgress() time.Time {
	if n := m.last.Load(); n > 0 {
		return monoTime(n)
	}
	return time.Time{}
}
