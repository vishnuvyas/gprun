//go:build !cgo

package gpu

import "errors"

// NewWGPU is unavailable in builds without cgo (for example a static CGO_ENABLED=0 Linux build):
// the wgpu-native backend is a cgo library. Workers built this way run CPU-only jobs
// (`gpurun client --no-gpu`); guests that import the gpu module cannot run there.
func NewWGPU() (Device, error) {
	return nil, errors.New("gpu: this gpurun binary was built without cgo, so it has no GPU support")
}

// NewWGPUAt is unavailable without cgo (see NewWGPU).
func NewWGPUAt(index int) (Device, error) { return NewWGPU() }

// ListWGPUAdapters is unavailable without cgo: a static CPU-only build has no GPU slots.
func ListWGPUAdapters() ([]Adapter, error) {
	return nil, errors.New("gpu: this gpurun binary was built without cgo, so it has no GPU support")
}
