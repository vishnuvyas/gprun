package client

import (
	"bytes"
	"context"
	"sync"
)

// eventQueue is the bounded, non-blocking buffer between a job's run-log sink and the goroutine
// that forwards events to the server. push never blocks: when full it drops the newest
// non-lifecycle event (guest output/logs/heartbeats) and counts it.
type eventQueue struct {
	mu      sync.Mutex
	items   []qEvent
	head    int
	cap     int
	seq     uint64
	dropped uint64
	closed  bool
	wake    chan struct{}
}

type qEvent struct {
	seq  uint64
	json []byte
	bulk bool // droppable under pressure
}

func newEventQueue(capacity int) *eventQueue {
	return &eventQueue{cap: capacity, wake: make(chan struct{}, 1)}
}

// bulkTypes are the event types guests (or the clock) can produce in volume.
func isBulk(typ string) bool {
	switch typ {
	case "guest_output", "guest_log", "guest_heartbeat", "host_heartbeat":
		return true
	}
	return false
}

// eventType extracts the "type" value from an encoded run-log line without parsing it.
func eventType(line []byte) string {
	const key = `"type":"`
	i := bytes.Index(line, []byte(key))
	if i < 0 {
		return ""
	}
	rest := line[i+len(key):]
	j := bytes.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return string(rest[:j])
}

// push copies line (minus a trailing newline) into the queue. Safe to call under any lock.
func (q *eventQueue) push(line []byte) {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	typ := eventType(line)
	ev := qEvent{json: append([]byte(nil), line...), bulk: isBulk(typ)}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.seq++
	ev.seq = q.seq
	if len(q.items)-q.head >= q.cap {
		if ev.bulk {
			q.dropped++
			return
		}
		// A lifecycle event displaces the newest bulk event, if any.
		idx := -1
		for i := len(q.items) - 1; i >= q.head; i-- {
			if q.items[i].bulk {
				idx = i
				break
			}
		}
		if idx < 0 {
			q.dropped++
			return
		}
		q.items = append(q.items[:idx], q.items[idx+1:]...)
		q.dropped++
	}
	q.items = append(q.items, ev)
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// close marks the end of the stream; next drains what is left and then reports false.
func (q *eventQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *eventQueue) droppedCount() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// next blocks for the next event; false when the queue is closed and empty, or ctx is done.
func (q *eventQueue) next(ctx context.Context) (qEvent, bool) {
	for {
		q.mu.Lock()
		if q.head < len(q.items) {
			ev := q.items[q.head]
			q.items[q.head] = qEvent{}
			q.head++
			if q.head > 1024 && q.head*2 > len(q.items) {
				q.items = append([]qEvent(nil), q.items[q.head:]...)
				q.head = 0
			}
			q.mu.Unlock()
			return ev, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return qEvent{}, false
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			return qEvent{}, false
		}
	}
}
