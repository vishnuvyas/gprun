// Package abi implements the wasm host module "gpu" (see SPEC.md) on top of a gpu.Device.
package abi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/sys"

	"gpurun/internal/ctl"
	"gpurun/internal/gpu"
)

// ModuleName is the wasm import module name.
const ModuleName = "gpu"

// MaxBinds is the maximum accepted binds_len for dispatch.
const MaxBinds = 64

// ExitCodeGPUError is the exit code a guest is closed with when a GPU call fails in
// fail-fast mode (sysexits EX_SOFTWARE). A guest can also exit 70 on its own, so callers
// must use the FatalError captured by InstantiateFailFast, not the code, to tell them apart.
const ExitCodeGPUError = 70

// Errno values added for the checkpoint imports (SPEC.md "Control and checkpoints"). They never
// terminate the guest, not even under fail-fast: the guest decides what to do about a failed checkpoint.
const (
	ErrnoCkptDisabled = 6 // checkpointing is not enabled for this run
	ErrnoCkptLimit    = 7 // /ckpt is larger than the checkpoint size limit
	ErrnoCkptIO       = 8 // storing the checkpoint failed
)

const (
	i32 = api.ValueTypeI32
	i64 = api.ValueTypeI64
)

// FatalError describes the GPU call failure that terminated a guest in fail-fast mode.
type FatalError struct {
	Op    string    // ABI import that failed, e.g. "dispatch"
	Errno gpu.Errno // error class
	Msg   string    // message from the ABI layer or device (last_error text)
}

func (e *FatalError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("gpu %s failed (errno %d)", e.Op, e.Errno)
	}
	return fmt.Sprintf("gpu %s failed (errno %d): %s", e.Op, e.Errno, e.Msg)
}

// state holds per-instantiation data. Not goroutine safe (a Device isn't either).
type state struct {
	dev gpu.Device
	// abiErr is an error raised by the ABI layer itself (bad pointer etc.). It is
	// reported by last_error until the next call that reaches the Device.
	abiErr string

	// failFast: any failing call records fatal and closes the guest module, so the
	// guest never observes the error and never runs another instruction.
	failFast bool
	fatal    *FatalError

	obs   Observer // optional guest telemetry sink
	stats counters
	ctl   *ctl.Control // optional pause gate, control flags and checkpoint hook
}

// gated is the set of imports that block while the run is paused. control_poll and last_error
// never block (a guest must be able to see PAUSE_REQUESTED, and read an error, while pausing).
func gated(op string) bool { return op != "control_poll" && op != "last_error" }

// stopForContext ends the guest because ctx is done (it was blocked in a pause): like proc_exit,
// close the module with the exit code wazero would have used, then unwind with sys.ExitError.
func stopForContext(ctx context.Context, m api.Module) {
	code := uint32(sys.ExitCodeContextCanceled)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		code = sys.ExitCodeDeadlineExceeded
	}
	_ = m.CloseWithExitCode(ctx, code)
	panic(sys.NewExitError(code))
}

// abort records the first failure and stops the guest. No-op outside fail-fast mode.
// It does not return in fail-fast mode: like WASI proc_exit, it closes the module with
// an exit code and then panics with sys.ExitError, which wazero turns into the error
// returned from the guest call. Closing alone is not enough: the guest would keep
// executing (and touch the now-closed module) after the host function returned.
func (s *state) abort(ctx context.Context, m api.Module, op string, e gpu.Errno) {
	if !s.failFast {
		return
	}
	if s.fatal == nil { // keep the first error
		msg := s.abiErr
		if msg == "" {
			msg = s.dev.LastError()
		}
		s.fatal = &FatalError{Op: op, Errno: e, Msg: msg}
	}
	_ = m.CloseWithExitCode(ctx, ExitCodeGPUError)
	panic(sys.NewExitError(ExitCodeGPUError))
}

// bad records an ABI-layer error (bad guest pointer etc.) and returns errno 2.
func (s *state) bad(ctx context.Context, m api.Module, op, msg string) uint64 {
	s.stats.errors.Add(1)
	s.abiErr = msg
	s.abort(ctx, m, op, gpu.ErrRange)
	return uint64(gpu.ErrRange)
}

// touch marks that the device is about to be used, so its LastError takes over.
func (s *state) touch() { s.abiErr = "" }

// errnoRes converts a device errno into the wasm result, aborting on failure.
func (s *state) errnoRes(ctx context.Context, m api.Module, op string, e gpu.Errno) uint64 {
	if e != gpu.OK {
		s.stats.errors.Add(1)
		s.abort(ctx, m, op, e)
	}
	return uint64(uint32(e))
}

// handleRes converts a device (handle, errno) into the wasm result, aborting on failure.
// A failed call always yields handle 0.
func (s *state) handleRes(ctx context.Context, m api.Module, op string, h gpu.Handle, e gpu.Errno) uint64 {
	if e != gpu.OK || h == 0 {
		if e == gpu.OK {
			e = gpu.ErrOther
		}
		s.stats.errors.Add(1)
		s.abort(ctx, m, op, e)
		return 0
	}
	return uint64(uint32(h))
}

// mem returns a view into guest memory [ptr, ptr+n). The slice must not be retained
// past the current host call, since memory may grow and move.
func mem(m api.Module, ptr, n uint32) ([]byte, bool) {
	mm := m.Memory()
	if mm == nil {
		return nil, false
	}
	if uint64(ptr)+uint64(n) > uint64(mm.Size()) {
		return nil, false
	}
	return mm.Read(ptr, n)
}

// Instantiate registers the "gpu" host module on r, backed by dev. Failing calls return
// their errno (or handle 0) to the guest, which may inspect last_error and continue.
func Instantiate(ctx context.Context, r wazero.Runtime, dev gpu.Device, opts ...Option) error {
	_, err := instantiate(ctx, r, dev, false, opts)
	return err
}

// InstantiateFailFast registers the "gpu" host module in fail-fast mode: the first
// failing GPU call is captured and the guest is terminated immediately; it never sees
// the error. Consult Host.Fatal after the guest stops. Host.Stats is available at any time.
func InstantiateFailFast(ctx context.Context, r wazero.Runtime, dev gpu.Device, opts ...Option) (*Host, error) {
	s, err := instantiate(ctx, r, dev, true, opts)
	if err != nil {
		return nil, err
	}
	return &Host{s: s}, nil
}

func instantiate(ctx context.Context, r wazero.Runtime, dev gpu.Device, failFast bool, opts []Option) (*state, error) {
	s := &state{dev: dev, failFast: failFast}
	for _, o := range opts {
		o(s)
	}
	b := r.NewHostModuleBuilder(ModuleName)
	fn := func(name string, params, results []api.ValueType, f func(ctx context.Context, m api.Module, st []uint64)) {
		idx := opIndex(name)
		wrapped := func(ctx context.Context, m api.Module, st []uint64) {
			if s.ctl != nil && gated(name) {
				// Pause: block here (not counted as "in call") until resumed or the run ends.
				if err := s.ctl.Gate(ctx); err != nil {
					stopForContext(ctx, m)
				}
			}
			start := s.stats.enter(idx)
			defer s.stats.leave(idx, start) // also runs when abort panics
			f(ctx, m, st)
		}
		b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(wrapped), params, results).Export(name)
	}

	fn("buffer_create", []api.ValueType{i64, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			s.touch()
			h, e := dev.BufferCreate(st[0], api.DecodeU32(st[1]))
			st[0] = s.handleRes(ctx, m, "buffer_create", h, e)
		})

	fn("buffer_write", []api.ValueType{i32, i64, i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			buf, off, ptr, n := gpu.Handle(api.DecodeU32(st[0])), st[1], api.DecodeU32(st[2]), api.DecodeU32(st[3])
			data, ok := mem(m, ptr, n)
			if !ok {
				st[0] = s.bad(ctx, m, "buffer_write", "buffer_write: guest pointer/length out of range")
				return
			}
			s.touch()
			e := dev.BufferWrite(buf, off, data)
			if e == gpu.OK {
				s.stats.bytesWritten.Add(uint64(n))
			}
			st[0] = s.errnoRes(ctx, m, "buffer_write", e)
		})

	fn("buffer_read", []api.ValueType{i32, i64, i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			buf, off, ptr, n := gpu.Handle(api.DecodeU32(st[0])), st[1], api.DecodeU32(st[2]), api.DecodeU32(st[3])
			dst, ok := mem(m, ptr, n)
			if !ok {
				st[0] = s.bad(ctx, m, "buffer_read", "buffer_read: guest pointer/length out of range")
				return
			}
			s.touch()
			e := dev.BufferRead(buf, off, dst)
			if e == gpu.OK {
				s.stats.bytesRead.Add(uint64(n))
			}
			st[0] = s.errnoRes(ctx, m, "buffer_read", e)
		})

	fn("buffer_destroy", []api.ValueType{i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			s.touch()
			st[0] = s.errnoRes(ctx, m, "buffer_destroy", dev.BufferDestroy(gpu.Handle(api.DecodeU32(st[0]))))
		})

	fn("shader_create", []api.ValueType{i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			src, ok := mem(m, api.DecodeU32(st[0]), api.DecodeU32(st[1]))
			if !ok {
				s.bad(ctx, m, "shader_create", "shader_create: guest pointer/length out of range")
				st[0] = 0
				return
			}
			s.touch()
			h, e := dev.ShaderCreate(string(src)) // string() copies
			st[0] = s.handleRes(ctx, m, "shader_create", h, e)
		})

	fn("pipeline_create", []api.ValueType{i32, i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			sh := gpu.Handle(api.DecodeU32(st[0]))
			entry, ok := mem(m, api.DecodeU32(st[1]), api.DecodeU32(st[2]))
			if !ok {
				s.bad(ctx, m, "pipeline_create", "pipeline_create: guest pointer/length out of range")
				st[0] = 0
				return
			}
			s.touch()
			h, e := dev.PipelineCreate(sh, string(entry))
			st[0] = s.handleRes(ctx, m, "pipeline_create", h, e)
		})

	fn("dispatch", []api.ValueType{i32, i32, i32, i32, i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			pl := gpu.Handle(api.DecodeU32(st[0]))
			bptr, bn := api.DecodeU32(st[1]), api.DecodeU32(st[2])
			x, y, z := api.DecodeU32(st[3]), api.DecodeU32(st[4]), api.DecodeU32(st[5])
			if bn > MaxBinds {
				st[0] = s.bad(ctx, m, "dispatch", "dispatch: too many binds (max 64)")
				return
			}
			raw, ok := mem(m, bptr, bn*8)
			if !ok {
				st[0] = s.bad(ctx, m, "dispatch", "dispatch: binds pointer out of range")
				return
			}
			binds := make([]gpu.Binding, bn)
			for i := range binds {
				binds[i] = gpu.Binding{
					Slot:   binary.LittleEndian.Uint32(raw[i*8:]),
					Buffer: gpu.Handle(binary.LittleEndian.Uint32(raw[i*8+4:])),
				}
			}
			s.touch()
			st[0] = s.errnoRes(ctx, m, "dispatch", dev.Dispatch(pl, binds, x, y, z))
		})

	fn("sync", nil, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			s.touch()
			st[0] = s.errnoRes(ctx, m, "sync", dev.Sync())
		})

	fn("last_error", []api.ValueType{i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			ptr, c := api.DecodeU32(st[0]), api.DecodeU32(st[1])
			msg := s.abiErr
			if msg == "" {
				msg = dev.LastError()
			}
			if uint32(len(msg)) > c {
				msg = msg[:c]
			}
			dst, ok := mem(m, ptr, uint32(len(msg)))
			if !ok {
				if s.failFast {
					s.bad(ctx, m, "last_error", "last_error: guest pointer/length out of range")
				}
				st[0] = 0
				return
			}
			st[0] = uint64(copy(dst, msg))
		})

	// log(level, msg_ptr, msg_len, fields_ptr, fields_len) -> errno
	fn("log", []api.ValueType{i32, i32, i32, i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			lvl := api.DecodeI32(st[0])
			mptr, mlen := api.DecodeU32(st[1]), api.DecodeU32(st[2])
			fptr, flen := api.DecodeU32(st[3]), api.DecodeU32(st[4])
			msg, ok := mem(m, mptr, mlen)
			if !ok {
				st[0] = s.bad(ctx, m, "log", "log: message pointer/length out of range")
				return
			}
			var fields []byte
			if flen > 0 {
				if fields, ok = mem(m, fptr, flen); !ok {
					st[0] = s.bad(ctx, m, "log", "log: fields pointer/length out of range")
					return
				}
			}
			if s.obs != nil {
				s.obs.Log(makeLogEntry(lvl, msg, fields)) // copies out of guest memory
			}
			st[0] = 0
		})

	// heartbeat(step i64, total i64) -> errno
	fn("heartbeat", []api.ValueType{i64, i64}, []api.ValueType{i32},
		func(_ context.Context, _ api.Module, st []uint64) {
			step, total := int64(st[0]), int64(st[1])
			s.stats.beat(step, total)
			if s.obs != nil {
				s.obs.Heartbeat(step, total)
			}
			st[0] = 0
		})

	// control_poll() -> flags: host-to-guest signals (ctl.Flag*). Never blocks, never fails.
	fn("control_poll", nil, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			var f uint32
			if s.ctl != nil {
				f = s.ctl.Flags()
			}
			st[0] = uint64(f)
		})

	// checkpoint_commit(step i64, meta_ptr i32, meta_len i32) -> errno. Snapshots /ckpt (see
	// internal/ckpt). Failures return an errno and set last_error but never stop the guest.
	fn("checkpoint_commit", []api.ValueType{i64, i32, i32}, []api.ValueType{i32},
		func(ctx context.Context, m api.Module, st []uint64) {
			step, mptr, mlen := st[0], api.DecodeU32(st[1]), api.DecodeU32(st[2])
			var meta []byte
			if mlen > 0 {
				raw, ok := mem(m, mptr, mlen)
				if !ok {
					st[0] = s.bad(ctx, m, "checkpoint_commit", "checkpoint_commit: meta pointer/length out of range")
					return
				}
				meta = append([]byte(nil), raw...) // never keep guest memory past the call
			}
			s.abiErr = ""
			if s.ctl == nil {
				s.abiErr = ctl.ErrDisabled.Error()
				st[0] = ErrnoCkptDisabled
				return
			}
			_, err := s.ctl.Commit(ctx, step, meta)
			if err == nil {
				st[0] = 0
				return
			}
			s.stats.errors.Add(1)
			s.abiErr = err.Error()
			switch {
			case errors.Is(err, ctl.ErrDisabled):
				st[0] = ErrnoCkptDisabled
			case errors.Is(err, ctl.ErrTooLarge):
				st[0] = ErrnoCkptLimit
			case errors.Is(err, ctl.ErrBadMeta):
				st[0] = uint64(gpu.ErrValidation)
			default:
				st[0] = ErrnoCkptIO
			}
		})

	if _, err := b.Instantiate(ctx); err != nil {
		return nil, err
	}
	return s, nil
}
