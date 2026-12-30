package runner

import (
	"time"

	"gpurun/internal/abi"
	"gpurun/internal/events"
)

const guestBeatEventInterval = 10 * time.Second

// guestObserver turns guest log/heartbeat calls into recorded events. It is called only
// from the guest's goroutine, so it needs no locking of its own.
type guestObserver struct {
	rec        *events.Recorder
	onProgress func(step, total int64) // Config.OnProgress: every heartbeat, not coalesced
	lastBeat   time.Time
	suppressed uint64
}

// Guest logs are bounded by the recorder's cap; errors always flush so they survive a crash.
func (o *guestObserver) Log(e abi.LogEntry) {
	f := map[string]any{"level": e.Level.String(), "msg": e.Msg}
	if e.Fields != nil {
		f["fields"] = e.Fields // json.RawMessage: embedded as-is
	}
	if e.FieldsInvalid {
		f["fields_invalid"] = true
	}
	if e.Truncated {
		f["truncated"] = true
	}
	o.rec.EmitBounded("guest_log", f)
	if e.Level >= abi.LevelError {
		o.rec.Flush()
	}
}

// Guest heartbeats are coalesced to at most one event per 10 s (runs last hours); the latest values are
// always visible in the host heartbeat via Stats.
func (o *guestObserver) Heartbeat(step, total int64) {
	if o.onProgress != nil {
		o.onProgress(step, total)
	}
	now := time.Now()
	if now.Sub(o.lastBeat) < guestBeatEventInterval {
		o.suppressed++
		return
	}
	o.lastBeat = now
	f := map[string]any{"step": step, "total": total}
	if o.suppressed > 0 {
		f["coalesced"] = o.suppressed
		o.suppressed = 0
	}
	o.rec.EmitBounded("guest_heartbeat", f)
}
