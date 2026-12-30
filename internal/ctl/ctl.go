// Package ctl is the host-to-guest control plane of one run (DIST.md section 14): the flags the guest
// polls (`control_poll`), the pause gate every host call passes through, and the hook that
// `checkpoint_commit` calls. One Control belongs to one run; everything is goroutine-safe because the
// signals come from other goroutines (worker message handlers, signal handlers) while the guest runs.
package ctl

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Flags returned by control_poll (a bitmask).
const (
	// FlagPauseRequested is set from the moment a pause is requested until it is lifted.
	FlagPauseRequested uint32 = 1 << 0
	// FlagCheckpointRequested is set from a checkpoint request until the next successful commit.
	FlagCheckpointRequested uint32 = 1 << 1
	// FlagStopRequested asks the guest to finish its current step, checkpoint and exit with ExitStopped.
	// A guest must treat it as never cleared; only the host may withdraw it (ClearStop, an aborted
	// migration) and only a guest that has not polled it yet is spared.
	FlagStopRequested uint32 = 1 << 2
)

// ExitStopped is the exit code a guest uses after FlagStopRequested (sysexits EX_TEMPFAIL).
const ExitStopped = 75

// Errors a Committer returns; the abi layer maps them to errno values.
var (
	// ErrDisabled: checkpointing is not available for this run.
	ErrDisabled = errors.New("checkpointing is not enabled for this run (the package manifest must declare checkpoint.supported)")
	// ErrTooLarge: the /ckpt directory exceeds the checkpoint size limit.
	ErrTooLarge = errors.New("checkpoint exceeds the size limit")
	// ErrBadMeta: the checkpoint meta is not valid JSON or is too large.
	ErrBadMeta = errors.New("checkpoint meta must be valid JSON of at most 64 KiB")
)

// State is the pause state as the host sees it.
type State int

const (
	Running State = iota
	Pausing       // pause requested, the guest has not reached a host call yet
	Paused        // the guest is blocked in a host call
)

func (s State) String() string {
	switch s {
	case Pausing:
		return "pausing"
	case Paused:
		return "paused"
	}
	return "running"
}

// EventKind identifies a Control event.
type EventKind int

const (
	EvPauseRequested EventKind = iota + 1
	EvPaused                   // the guest is now blocked
	EvResumed                  // the pause was lifted (the guest runs on or is released)
	EvPauseCanceled            // pause lifted before the guest ever blocked
	EvCheckpointRequested
	EvStopRequested
)

// Event is delivered to subscribers synchronously, outside the Control's lock, in order.
type Event struct {
	Kind      EventKind
	At        time.Time
	PausedFor time.Duration // EvResumed: how long the guest was blocked in this pause
}

// CommitFunc takes a checkpoint of the guest's /ckpt directory. It runs on the guest's goroutine
// (the guest is blocked in the host call), so the directory cannot change under it. It returns the
// sequence number it assigned.
type CommitFunc func(ctx context.Context, step uint64, meta []byte) (seq uint64, err error)

const maxIntervals = 1024

type interval struct{ start, end time.Time }

// Control is the per-run control plane. The zero value is not usable: call New.
type Control struct {
	pauseFlag atomic.Bool // fast path of Gate

	mu        sync.Mutex
	pauseReq  bool
	nblocked  int
	blockedAt time.Time
	resumeCh  chan struct{} // closed when the current pause is lifted
	ckptReq   bool
	stopReq   bool
	stopEver  bool       // a stop was requested at some point (even if withdrawn since)
	done      []interval // closed paused intervals, oldest first (bounded)
	collapsed time.Duration
	collUntil time.Time // intervals ending before this were collapsed into `collapsed`
	changed   chan struct{}
	subs      []func(Event)
	commit    CommitFunc
	lastResum time.Time
}

// New returns a Control with nothing requested.
func New() *Control {
	return &Control{changed: make(chan struct{})}
}

// Subscribe registers f for every later event. f must be quick and must not call back into the
// Control's Pause/Resume (it may call State and the read-only methods).
func (c *Control) Subscribe(f func(Event)) {
	c.mu.Lock()
	c.subs = append(c.subs, f)
	c.mu.Unlock()
}

func (c *Control) signalLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *Control) emit(evs ...Event) {
	if len(evs) == 0 {
		return
	}
	c.mu.Lock()
	subs := append([]func(Event){}, c.subs...)
	c.mu.Unlock()
	for _, e := range evs {
		for _, f := range subs {
			f(e)
		}
	}
}

// Changed returns a channel that is closed at the next state change (pause requested, guest
// blocked, resumed). Take it, read the state, then wait on it, to avoid missing a change.
func (c *Control) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// Pause requests a pause: from now on the guest blocks at its next host call. Idempotent.
func (c *Control) Pause() {
	c.mu.Lock()
	if c.pauseReq {
		c.mu.Unlock()
		return
	}
	c.pauseReq = true
	c.resumeCh = make(chan struct{})
	c.pauseFlag.Store(true)
	c.signalLocked()
	c.mu.Unlock()
	c.emit(Event{Kind: EvPauseRequested, At: time.Now()})
}

// Resume lifts a pause and releases a blocked guest. Idempotent.
func (c *Control) Resume() {
	now := time.Now()
	c.mu.Lock()
	if !c.pauseReq {
		c.mu.Unlock()
		return
	}
	c.pauseReq = false
	c.pauseFlag.Store(false)
	close(c.resumeCh)
	ev := Event{Kind: EvPauseCanceled, At: now}
	if c.nblocked > 0 {
		ev = Event{Kind: EvResumed, At: now, PausedFor: now.Sub(c.blockedAt)}
	}
	c.lastResum = now
	c.signalLocked()
	c.mu.Unlock()
	c.emit(ev)
}

// State is the current pause state.
func (c *Control) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case !c.pauseReq:
		return Running
	case c.nblocked > 0:
		return Paused
	}
	return Pausing
}

// WaitState blocks until the state is `want`, ctx is done, or d elapses (d <= 0: no limit).
func (c *Control) WaitState(ctx context.Context, want State, d time.Duration) bool {
	var timer <-chan time.Time
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		timer = t.C
	}
	for {
		ch := c.Changed()
		if c.State() == want {
			return true
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		case <-timer:
			return c.State() == want
		}
	}
}

// Gate is called by every gated host call. It returns at once unless a pause is requested; then
// it blocks until Resume (nil) or ctx is done (ctx.Err()). The time spent blocked is "paused time".
func (c *Control) Gate(ctx context.Context) error {
	if !c.pauseFlag.Load() {
		return nil
	}
	for {
		c.mu.Lock()
		if !c.pauseReq {
			c.mu.Unlock()
			return nil
		}
		ch := c.resumeCh
		first := c.nblocked == 0
		now := time.Now()
		if first {
			c.blockedAt = now
		}
		c.nblocked++
		c.signalLocked()
		c.mu.Unlock()
		if first {
			c.emit(Event{Kind: EvPaused, At: now})
		}
		var err error
		select {
		case <-ch:
		case <-ctx.Done():
			err = ctx.Err()
		}
		c.mu.Lock()
		c.nblocked--
		if c.nblocked == 0 {
			end := time.Now()
			c.done = append(c.done, interval{c.blockedAt, end})
			if len(c.done) > maxIntervals { // collapse the oldest half: accounting stays exact enough
				half := len(c.done) / 2
				for _, iv := range c.done[:half] {
					c.collapsed += iv.end.Sub(iv.start)
					c.collUntil = iv.end
				}
				c.done = append([]interval(nil), c.done[half:]...)
			}
			c.signalLocked()
		}
		c.mu.Unlock()
		if err != nil {
			return err
		}
		// Woken by Resume: loop only to re-check that a new pause did not start meanwhile.
	}
}

// PausedTotal is the total time the guest has been blocked in pauses up to now.
func (c *Control) PausedTotal() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pausedSinceLocked(time.Time{}, time.Now())
}

// PausedSince is the time the guest was blocked between ref and now. It never under-counts the
// paused time (intervals collapsed after 1024 pauses are counted whole), so a watchdog deadline
// can only be later than exact, never earlier.
func (c *Control) PausedSince(ref time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pausedSinceLocked(ref, time.Now())
}

func (c *Control) pausedSinceLocked(ref, now time.Time) time.Duration {
	var d time.Duration
	if !ref.IsZero() && ref.Before(c.collUntil) || ref.IsZero() {
		d += c.collapsed
	}
	for _, iv := range c.done {
		if ref.IsZero() || ref.Before(iv.start) {
			d += iv.end.Sub(iv.start)
		} else if ref.Before(iv.end) {
			d += iv.end.Sub(ref)
		}
	}
	if c.nblocked > 0 {
		start := c.blockedAt
		if !ref.IsZero() && ref.After(start) {
			start = ref
		}
		if now.After(start) {
			d += now.Sub(start)
		}
	}
	return d
}

// Blocked reports whether the guest is blocked in a pause right now.
func (c *Control) Blocked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nblocked > 0
}

// LastResume is when a pause was last lifted (zero if never).
func (c *Control) LastResume() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastResum
}

// RequestCheckpoint sets FlagCheckpointRequested (until the next successful commit).
func (c *Control) RequestCheckpoint() {
	c.mu.Lock()
	was := c.ckptReq
	c.ckptReq = true
	c.mu.Unlock()
	if !was {
		c.emit(Event{Kind: EvCheckpointRequested, At: time.Now()})
	}
}

// RequestStop sets FlagStopRequested for good.
func (c *Control) RequestStop() {
	c.mu.Lock()
	was := c.stopReq
	c.stopReq, c.stopEver = true, true
	c.mu.Unlock()
	if !was {
		c.emit(Event{Kind: EvStopRequested, At: time.Now()})
	}
}

// ClearStop withdraws a stop request (an aborted migration). A guest that has not polled the flag
// since the request never sees it; one that already did is committed to stopping, and the host
// handles its exit-75 result as an ordinary stop.
func (c *Control) ClearStop() bool {
	c.mu.Lock()
	was := c.stopReq
	c.stopReq = false
	c.mu.Unlock()
	return was
}

// StopEverRequested reports whether a stop was requested at any time, even if it was withdrawn since:
// a guest that exits 75 then has still stopped for the host's sake (a late stop after an aborted migration).
func (c *Control) StopEverRequested() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopEver
}

// StopRequested reports whether a stop is currently requested.
func (c *Control) StopRequested() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopReq
}

// Flags is what control_poll returns.
func (c *Control) Flags() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var f uint32
	if c.pauseReq {
		f |= FlagPauseRequested
	}
	if c.ckptReq {
		f |= FlagCheckpointRequested
	}
	if c.stopReq {
		f |= FlagStopRequested
	}
	return f
}

// SetCommitter installs the function checkpoint_commit calls. Without one, Commit fails with ErrDisabled.
func (c *Control) SetCommitter(f CommitFunc) {
	c.mu.Lock()
	c.commit = f
	c.mu.Unlock()
}

// Commit runs the committer and, on success, clears FlagCheckpointRequested.
func (c *Control) Commit(ctx context.Context, step uint64, meta []byte) (uint64, error) {
	c.mu.Lock()
	f := c.commit
	c.mu.Unlock()
	if f == nil {
		return 0, ErrDisabled
	}
	seq, err := f(ctx, step, meta)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	c.ckptReq = false
	c.mu.Unlock()
	return seq, nil
}
