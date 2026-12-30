package abi

import (
	"bytes"
	"encoding/json"
	"sync/atomic"
	"time"

	"gpurun/internal/ctl"
)

// Version is the guest ABI version this build implements (bump on any incompatible change to
// the imports in SPEC.md). Workers announce it; jobs may require a minimum.
const Version = 1

// Limits on guest-supplied log data.
const (
	MaxLogMsg    = 8 << 10  // bytes of message kept (rest truncated)
	MaxLogFields = 64 << 10 // fields larger than this are dropped (Truncated set)
)

// Level is a log severity. Values are the ABI's `level` argument; out-of-range values clamp.
type Level int

const (
	LevelDebug Level = 0
	LevelInfo  Level = 1
	LevelWarn  Level = 2
	LevelError Level = 3
)

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	}
	return "error"
}

// LogEntry is one structured log record from the guest.
type LogEntry struct {
	Level Level
	Msg   string
	// Fields is a valid JSON object, or nil. If the guest sent text that is not a JSON
	// object, FieldsInvalid is set and Fields holds that text as a JSON string.
	Fields        json.RawMessage
	FieldsInvalid bool
	// Truncated: the message was cut to MaxLogMsg, or the fields exceeded MaxLogFields and were dropped.
	Truncated bool
}

// Observer receives guest-originated telemetry. Calls arrive on the guest's goroutine and
// must be fast; implementations decide on buffering and rate limiting.
type Observer interface {
	Log(LogEntry)
	Heartbeat(step, total int64)
}

// Option configures Instantiate / InstantiateFailFast.
type Option func(*state)

// WithObserver delivers guest log and heartbeat calls to o. Without an observer the
// `log` and `heartbeat` imports exist but are no-ops (they still count in Stats).
func WithObserver(o Observer) Option { return func(s *state) { s.obs = o } }

// WithControl attaches the run's control plane: control_poll reports its flags, every import except
// control_poll and last_error blocks while it is paused, and checkpoint_commit calls its committer.
// Without it control_poll returns 0 and checkpoint_commit fails with ErrnoCkptDisabled.
func WithControl(c *ctl.Control) Option { return func(s *state) { s.ctl = c } }

// Host is the handle returned by InstantiateFailFast.
type Host struct{ s *state }

// Fatal returns the GPU error that terminated the guest, or nil.
// Call it after the guest has stopped.
func (h *Host) Fatal() *FatalError { return h.s.fatal }

// LastHeartbeat is when the guest last called heartbeat (zero time if it never has).
// Safe to call from another goroutine.
func (h *Host) LastHeartbeat() time.Time {
	if at := h.s.stats.beatAt.Load(); at > 0 {
		return monoTime(at)
	}
	return time.Time{}
}

// Stats returns a snapshot of call counters. It is safe to call from another goroutine
// while the guest runs.
func (h *Host) Stats() Stats { return h.s.stats.snapshot() }

// Liveness timestamps are kept as nanoseconds on Go's monotonic clock (offsets from a fixed
// process epoch), never as wall-clock time: wall-clock jumps (NTP steps, a laptop sleeping
// and waking) must not look like a stalled guest. Stored values are always > 0.
var epoch = time.Now() // carries a monotonic reading

func monoNow() int64 { return int64(time.Since(epoch)) + 1 }

func monoTime(n int64) time.Time { return epoch.Add(time.Duration(n - 1)) } // keeps the monotonic reading

// opNames are the ABI imports, in counter-index order.
var opNames = [...]string{
	"buffer_create", "buffer_write", "buffer_read", "buffer_destroy",
	"shader_create", "pipeline_create", "dispatch", "sync", "last_error",
	"log", "heartbeat", "control_poll", "checkpoint_commit",
}

func opIndex(name string) int {
	for i, n := range opNames {
		if n == name {
			return i
		}
	}
	panic("abi: unknown op " + name)
}

type opCounter struct{ calls, ns atomic.Uint64 }

// counters are updated by the guest goroutine and read by a monitor goroutine.
type counters struct {
	ops          [len(opNames)]opCounter
	bytesWritten atomic.Uint64
	bytesRead    atomic.Uint64
	errors       atomic.Uint64
	curOp        atomic.Int32 // opIndex+1 of the call in progress, 0 if none
	curSince     atomic.Int64 // monotonic nanos when it started
	beats        atomic.Uint64
	beatStep     atomic.Int64
	beatTotal    atomic.Int64
	beatAt       atomic.Int64 // monotonic nanos of the last guest heartbeat
}

func (c *counters) enter(i int) time.Time {
	now := time.Now()
	c.curSince.Store(monoNow())
	c.curOp.Store(int32(i + 1))
	return now
}

func (c *counters) leave(i int, start time.Time) {
	c.curOp.Store(0)
	c.ops[i].calls.Add(1)
	c.ops[i].ns.Add(uint64(time.Since(start)))
}

func (c *counters) beat(step, total int64) {
	c.beatStep.Store(step)
	c.beatTotal.Store(total)
	c.beatAt.Store(monoNow())
	c.beats.Add(1)
}

// OpStat aggregates one ABI import.
type OpStat struct {
	Calls   uint64  `json:"calls"`
	TotalMs float64 `json:"total_ms"`
}

// Stats is a snapshot of host-side counters.
type Stats struct {
	Ops          map[string]OpStat `json:"ops"` // only imports called at least once
	BytesWritten uint64            `json:"bytes_written"`
	BytesRead    uint64            `json:"bytes_read"`
	Errors       uint64            `json:"errors"`
	// InCall is the ABI import the guest is blocked in right now (e.g. "sync"), with how
	// long it has been there. A large InCallMs on sync/buffer_read means a slow or hung GPU.
	InCall   string  `json:"in_call,omitempty"`
	InCallMs float64 `json:"in_call_ms,omitempty"`
	// Guest heartbeat state.
	GuestHeartbeats uint64   `json:"guest_heartbeats"`
	LastStep        int64    `json:"last_step"`
	LastTotal       int64    `json:"last_total"`
	LastBeatAgeMs   *float64 `json:"last_beat_age_ms,omitempty"` // nil if the guest never sent one
}

func (c *counters) snapshot() Stats {
	s := Stats{
		Ops:             map[string]OpStat{},
		BytesWritten:    c.bytesWritten.Load(),
		BytesRead:       c.bytesRead.Load(),
		Errors:          c.errors.Load(),
		GuestHeartbeats: c.beats.Load(),
		LastStep:        c.beatStep.Load(),
		LastTotal:       c.beatTotal.Load(),
	}
	for i := range c.ops {
		if n := c.ops[i].calls.Load(); n > 0 {
			s.Ops[opNames[i]] = OpStat{Calls: n, TotalMs: float64(c.ops[i].ns.Load()) / 1e6}
		}
	}
	// Read curOp before curSince; a call finishing in between only makes InCall slightly stale.
	if op := c.curOp.Load(); op > 0 {
		s.InCall = opNames[op-1]
		s.InCallMs = float64(monoNow()-c.curSince.Load()) / 1e6
	}
	if at := c.beatAt.Load(); at > 0 {
		age := float64(monoNow()-at) / 1e6
		s.LastBeatAgeMs = &age
	}
	return s
}

// makeLogEntry builds a LogEntry from guest bytes (copying them).
func makeLogEntry(lvl int32, msg, fields []byte) LogEntry {
	e := LogEntry{Level: Level(lvl)}
	if lvl < 0 {
		e.Level = LevelDebug
	} else if lvl > 3 {
		e.Level = LevelError
	}
	if len(msg) > MaxLogMsg {
		msg = msg[:MaxLogMsg]
		e.Truncated = true
	}
	e.Msg = string(msg)
	switch {
	case len(fields) == 0:
	case len(fields) > MaxLogFields:
		e.Truncated = true
	default:
		trimmed := bytes.TrimSpace(fields)
		if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
			e.Fields = append(json.RawMessage(nil), trimmed...)
		} else {
			e.FieldsInvalid = true
			e.Fields, _ = json.Marshal(string(fields))
		}
	}
	return e
}
