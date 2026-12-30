package runner

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/sys"

	"gpurun/internal/ctl"
	"gpurun/internal/events"
)

// timeoutLoop calls expire once the run has used `timeout` of unpaused time (counted from start).
// The clock stops while the guest is blocked in a pause and keeps running while a pause is only
// requested but not yet effective.
func timeoutLoop(ctx context.Context, c *ctl.Control, start time.Time, timeout time.Duration, stop <-chan struct{}, expire func()) {
	for {
		var changed <-chan struct{}
		var paused time.Duration
		blocked := false
		if c != nil {
			changed = c.Changed()
			paused = c.PausedTotal()
			blocked = c.Blocked()
		}
		rem := timeout - (time.Since(start) - paused)
		if rem <= 0 && !blocked {
			expire()
			return
		}
		var timer <-chan time.Time
		if !blocked {
			t := time.NewTimer(rem)
			defer t.Stop()
			timer = t.C
		}
		select {
		case <-timer:
		case <-changed:
		case <-ctx.Done():
			return
		case <-stop:
			return
		}
	}
}

// emitControlEvent records a pause/control event in the run log.
func emitControlEvent(rec *events.Recorder, e ctl.Event) {
	switch e.Kind {
	case ctl.EvPauseRequested:
		rec.Emit("pause_requested", nil)
	case ctl.EvPaused:
		rec.Emit("paused", nil)
	case ctl.EvResumed:
		rec.Emit("resumed", map[string]any{"paused_ms": e.PausedFor.Milliseconds()})
	case ctl.EvPauseCanceled:
		rec.Emit("pause_canceled", nil)
	case ctl.EvCheckpointRequested:
		rec.Emit("checkpoint_requested", nil)
	case ctl.EvStopRequested:
		rec.Emit("stop_requested", nil)
	}
}

// withPauseClocks gives the guest clocks that cooperate with pausing: each clock read or sleep is a
// pause point, and the monotonic clock excludes paused time, so the guest's own timers and
// elapsed-time measurements do not see a pause as a jump. The wall clock stays real.
func withPauseClocks(mc wazero.ModuleConfig, ctx context.Context, c *ctl.Control) wazero.ModuleConfig {
	base := time.Now()
	var last atomic.Int64
	nano := func() int64 {
		c.Gate(ctx) // a cancelled run just falls through; wazero closes the guest at its next safe point
		v := int64(time.Since(base)-c.PausedTotal()) + int64(time.Second)
		for {
			l := last.Load()
			if v <= l {
				return l // never go backwards (paused time is sampled after the elapsed time)
			}
			if last.CompareAndSwap(l, v) {
				return v
			}
		}
	}
	wall := func() (int64, int32) {
		c.Gate(ctx)
		now := time.Now()
		return now.Unix(), int32(now.Nanosecond())
	}
	sleep := func(ns int64) {
		c.Gate(ctx)
		if ns > 0 {
			time.Sleep(time.Duration(ns))
		}
	}
	return mc.WithNanotime(nano, sys.ClockResolution(1)).WithWalltime(wall, sys.ClockResolution(1000)).WithNanosleep(sleep)
}

// gatedWriter blocks writes while the run is paused.
type gatedWriter struct {
	ctx context.Context
	c   *ctl.Control
	w   io.Writer
}

func (g gatedWriter) Write(p []byte) (int, error) {
	g.c.Gate(g.ctx)
	return g.w.Write(p)
}
