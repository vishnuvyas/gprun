package gpu

import "time"

// NoDevice returns a Device for a run that has no GPU slot but still needs the `gpu` wasm module
// for its non-GPU imports (heartbeat, log, control_poll, checkpoint_commit): every GPU operation
// fails with ErrDevice and a message saying so. It is what lets a CPU-only checkpointable guest
// use the checkpoint ABI (DIST.md section 12).
func NoDevice() Device { return noDevice{} }

type noDevice struct{}

const noDeviceMsg = "this run has no GPU slot (submit it with --require-gpu to use GPU imports)"

func (noDevice) BufferCreate(uint64, uint32) (Handle, Errno)   { return 0, ErrDevice }
func (noDevice) BufferWrite(Handle, uint64, []byte) Errno      { return ErrDevice }
func (noDevice) BufferRead(Handle, uint64, []byte) Errno       { return ErrDevice }
func (noDevice) BufferDestroy(Handle) Errno                    { return ErrDevice }
func (noDevice) ShaderCreate(string) (Handle, Errno)           { return 0, ErrDevice }
func (noDevice) PipelineCreate(Handle, string) (Handle, Errno) { return 0, ErrDevice }
func (noDevice) Dispatch(Handle, []Binding, uint32, uint32, uint32) Errno {
	return ErrDevice
}
func (noDevice) Sync() Errno             { return ErrDevice }
func (noDevice) LastError() string       { return noDeviceMsg }
func (noDevice) Close()                  {}
func (noDevice) LastProgress() time.Time { return time.Time{} }
func (noDevice) Info() DeviceInfo        { return DeviceInfo{} }
