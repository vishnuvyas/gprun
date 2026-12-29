package client

import (
	"sync"
	"time"

	"gpurun/internal/gpu"
)

// lockedDevice makes one gpu.Device usable by concurrent jobs (gpu.Device is single-goroutine):
// every call is serialised, except the ones the interface documents as goroutine-safe.
type lockedDevice struct {
	mu sync.Mutex
	d  gpu.Device
}

func (l *lockedDevice) BufferCreate(size uint64, usage uint32) (gpu.Handle, gpu.Errno) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.BufferCreate(size, usage)
}
func (l *lockedDevice) BufferWrite(buf gpu.Handle, offset uint64, data []byte) gpu.Errno {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.BufferWrite(buf, offset, data)
}
func (l *lockedDevice) BufferRead(buf gpu.Handle, offset uint64, dst []byte) gpu.Errno {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.BufferRead(buf, offset, dst)
}
func (l *lockedDevice) BufferDestroy(buf gpu.Handle) gpu.Errno {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.BufferDestroy(buf)
}
func (l *lockedDevice) ShaderCreate(wgsl string) (gpu.Handle, gpu.Errno) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.ShaderCreate(wgsl)
}
func (l *lockedDevice) PipelineCreate(shader gpu.Handle, entry string) (gpu.Handle, gpu.Errno) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.PipelineCreate(shader, entry)
}
func (l *lockedDevice) Dispatch(pipeline gpu.Handle, binds []gpu.Binding, x, y, z uint32) gpu.Errno {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.Dispatch(pipeline, binds, x, y, z)
}
func (l *lockedDevice) Sync() gpu.Errno {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.Sync()
}
func (l *lockedDevice) LastError() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.d.LastError()
}
func (l *lockedDevice) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.d.Close()
}

// LastProgress and Info are documented as safe to call from any goroutine at any time (the
// watchdog calls LastProgress while a guest is blocked inside a device call), so they bypass the lock.
func (l *lockedDevice) LastProgress() time.Time { return l.d.LastProgress() }
func (l *lockedDevice) Info() gpu.DeviceInfo    { return l.d.Info() }

var _ gpu.Device = (*lockedDevice)(nil)
