package gpu

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/cogentcore/webgpu/wgpu"
)

// Chunked submission. The backend submits recorded dispatches in chunks instead of one
// batch at Sync, so that completion of each chunk is observable: a long wait on a big
// backlog then shows steady progress (used by the run watchdog as liveness) and a wait on a
// hung GPU shows none. The chunk size adapts so completions arrive at roughly human-visible
// intervals even when individual dispatches are very short or very long.
const (
	initialChunk = 16 // compute passes per submission to start with
	minChunk     = 1
	maxChunk     = 64
	slowChunk    = 2 * time.Second        // a chunk slower than this halves the chunk size
	fastChunk    = 100 * time.Millisecond // a chunk faster than this doubles it
)

// Progress stamps are monotonic offsets from a process epoch (see abi.epoch): a wall-clock
// jump must not look like the GPU going quiet. Stored values are always > 0.
var epoch = time.Now() // carries a monotonic reading

func monoNow() int64 { return int64(time.Since(epoch)) + 1 }

func monoTime(n int64) time.Time { return epoch.Add(time.Duration(n - 1)) }

type subJob struct {
	idx wgpu.SubmissionIndex
	at  time.Time
}

// progressMonitor waits for each submission on its own goroutine (a blocking wgpu
// Poll for that submission index) and timestamps its completion. It deliberately does not use
// wgpu completion callbacks: the Go binding hands C the address of a stack variable as callback
// userdata, which is unsafe for completions that arrive after the call has returned.
//
// While jobs are outstanding the monitor is the only goroutine polling the device, so Device
// methods that poll themselves (readRaw) must first drain it with waitIdle.
type progressMonitor struct {
	device *wgpu.Device
	queue  *wgpu.Queue

	mu        sync.Mutex
	cond      *sync.Cond
	jobs      []subJob
	submitted uint64
	completed uint64
	closed    bool
	done      chan struct{}
	lastDone  time.Time // monitor goroutine only

	last  atomic.Int64 // monotonic nanos of the last completion
	chunk atomic.Int32 // current passes-per-submission
}

func newProgressMonitor(dev *wgpu.Device, q *wgpu.Queue) *progressMonitor {
	m := &progressMonitor{device: dev, queue: q, done: make(chan struct{})}
	m.cond = sync.NewCond(&m.mu)
	m.chunk.Store(initialChunk)
	go m.run()
	return m
}

// submit sends cmd to the GPU and hands its submission index to the monitor.
func (m *progressMonitor) submit(cmd *wgpu.CommandBuffer) {
	idx := m.queue.Submit(cmd)
	m.mu.Lock()
	m.jobs = append(m.jobs, subJob{idx: idx, at: time.Now()})
	m.submitted++
	m.cond.Broadcast()
	m.mu.Unlock()
}

func (m *progressMonitor) run() {
	defer close(m.done)
	for {
		m.mu.Lock()
		for len(m.jobs) == 0 && !m.closed {
			m.cond.Wait()
		}
		if len(m.jobs) == 0 {
			m.mu.Unlock()
			return
		}
		j := m.jobs[0]
		m.jobs = m.jobs[1:]
		m.mu.Unlock()

		m.device.Poll(true, &wgpu.WrappedSubmissionIndex{Queue: m.queue, SubmissionIndex: j.idx})
		now := time.Now()

		// Time this chunk actually occupied the GPU: from when it could start (submitted, and
		// the previous chunk finished) to now.
		start := j.at
		if m.lastDone.After(start) {
			start = m.lastDone
		}
		m.lastDone = now
		switch dur, c := now.Sub(start), m.chunk.Load(); {
		case dur > slowChunk && c > minChunk:
			m.chunk.Store(max(minChunk, c/2))
		case dur < fastChunk && c < maxChunk:
			m.chunk.Store(min(maxChunk, c*2))
		}

		m.last.Store(monoNow())
		m.mu.Lock()
		m.completed++
		m.cond.Broadcast()
		m.mu.Unlock()
	}
}

// waitIdle blocks until every submission so far has completed.
func (m *progressMonitor) waitIdle() {
	m.mu.Lock()
	for m.completed < m.submitted {
		m.cond.Wait()
	}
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
