// Package gpu defines the host-side GPU device contract used by gpurun.
// The wasm ABI layer (internal/abi) calls a Device; the wgpu backend implements it.
package gpu

import "time"

// Handle identifies a GPU object. 0 is never valid.
type Handle uint32

// Errno is returned by Device operations. 0 means success. Values match SPEC.md.
type Errno int32

const (
	OK            Errno = 0
	ErrInvalid    Errno = 1 // invalid handle
	ErrRange      Errno = 2 // out of range / bad pointer
	ErrValidation Errno = 3 // validation or shader compile error
	ErrDevice     Errno = 4 // device / driver error
	ErrOther      Errno = 5
)

// Buffer usage flags (match the ABI `usage` argument).
const (
	UsageStorage uint32 = 0
	UsageUniform uint32 = 1
)

// Binding binds a buffer to a @binding slot in @group(0).
type Binding struct {
	Slot   uint32
	Buffer Handle
}

// Device is the GPU surface exposed to guests. Semantics are specified in SPEC.md:
//   - Dispatch only records work. Every other mutating call (BufferWrite, BufferRead,
//     BufferDestroy, Sync) first submits all pending dispatches, preserving call order.
//   - BufferRead and Sync block until complete.
//   - On failure, a method returns a non-zero Errno (or Handle 0) and records a
//     human-readable message retrievable with LastError.
//
// A Device is used from a single goroutine; implementations need not be thread-safe.
type Device interface {
	BufferCreate(size uint64, usage uint32) (Handle, Errno)
	BufferWrite(buf Handle, offset uint64, data []byte) Errno
	BufferRead(buf Handle, offset uint64, dst []byte) Errno
	BufferDestroy(buf Handle) Errno

	ShaderCreate(wgsl string) (Handle, Errno)
	PipelineCreate(shader Handle, entry string) (Handle, Errno)
	Dispatch(pipeline Handle, binds []Binding, x, y, z uint32) Errno
	Sync() Errno

	LastError() string
	Close()

	// LastProgress is when the GPU last completed submitted work (a chunk of dispatches,
	// a copy, ...); the zero time if none has completed yet. Unlike every other method it
	// MAY be called from another goroutine while the guest is blocked inside a Device call:
	// the run watchdog uses it as evidence that a long GPU wait is still making progress.
	LastProgress() time.Time

	// Info describes the adapter behind the device (for capability announcements).
	Info() DeviceInfo
}

// DeviceInfo describes a GPU adapter. Strings may be empty when the backend can't tell.
type DeviceInfo struct {
	Name, Vendor, Backend, DeviceType, Driver string
	MaxBufferSize                             uint64
	MaxStorageBindingSize                     uint64
	MaxInvocationsPerWorkgroup                uint32
}

// FailureReporter is optionally implemented by a Device that can say, from any goroutine, whether it
// has failed for good (an integrity-check failure: every later call returns ErrDevice). The worker's
// health telemetry (WEB.md section 4) reports it as `gpu_device_ok`. Devices that do not implement it
// are assumed healthy.
type FailureReporter interface {
	// Failed returns true and a short reason once the device is unusable. Safe for concurrent use.
	Failed() (bool, string)
}
