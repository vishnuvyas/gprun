// Package gpu (native shim): same API as gpurun/guest/gpu, but the "host imports" are direct
// in-process calls into internal/gpu's Device instead of wasm imports -> wazero -> internal/abi.
package gpu

import (
	"fmt"
	"os"
	"unsafe"

	igpu "gpurun/internal/gpu"
)

var shaderDir = func() string {
	if d := os.Getenv("OVH_SHADERS"); d != "" {
		return d + "/"
	}
	return "/pkg/shaders/"
}()

var dev igpu.Device

// SetDevice injects a Device (used by the recorder). If never called, the wgpu device is created lazily.
func SetDevice(d igpu.Device) { dev = d }

func device() igpu.Device {
	if dev == nil {
		d, err := igpu.NewWGPU()
		if err != nil {
			panic(fmt.Sprint("native shim: ", err))
		}
		dev = d
	}
	return dev
}

// HandleOf exposes a buffer's device handle (for the replay harness).
func HandleOf(b *Buffer) uint32 { return b.h }

func bytesAt(ptr unsafe.Pointer, n uint32) []byte {
	if n == 0 || ptr == nil {
		return nil
	}
	return unsafe.Slice((*byte)(ptr), n)
}

func bufferCreate(size uint64, usage uint32) uint32 {
	h, e := device().BufferCreate(size, usage)
	if e != igpu.OK {
		return 0
	}
	return uint32(h)
}
func bufferWrite(buf uint32, offset uint64, ptr unsafe.Pointer, n uint32) uint32 {
	return uint32(device().BufferWrite(igpu.Handle(buf), offset, bytesAt(ptr, n)))
}
func bufferRead(buf uint32, offset uint64, ptr unsafe.Pointer, n uint32) uint32 {
	return uint32(device().BufferRead(igpu.Handle(buf), offset, bytesAt(ptr, n)))
}
func bufferDestroy(buf uint32) uint32 { return uint32(device().BufferDestroy(igpu.Handle(buf))) }
func shaderCreate(src unsafe.Pointer, n uint32) uint32 {
	h, e := device().ShaderCreate(string(bytesAt(src, n)))
	if e != igpu.OK {
		return 0
	}
	return uint32(h)
}
func pipelineCreate(shader uint32, entry unsafe.Pointer, n uint32) uint32 {
	h, e := device().PipelineCreate(igpu.Handle(shader), string(bytesAt(entry, n)))
	if e != igpu.OK {
		return 0
	}
	return uint32(h)
}
func dispatch(pipeline uint32, binds unsafe.Pointer, nbinds uint32, x, y, z uint32) uint32 {
	// mirrors internal/abi: decode (slot, buffer) pairs into a fresh []Binding per call
	raw := unsafe.Slice((*uint32)(binds), int(nbinds)*2)
	bs := make([]igpu.Binding, nbinds)
	for i := range bs {
		bs[i] = igpu.Binding{Slot: raw[i*2], Buffer: igpu.Handle(raw[i*2+1])}
	}
	return uint32(device().Dispatch(igpu.Handle(pipeline), bs, x, y, z))
}
func syncGPU() uint32 { return uint32(device().Sync()) }
func lastError(ptr unsafe.Pointer, capacity uint32) uint32 {
	msg := device().LastError()
	if uint32(len(msg)) > capacity {
		msg = msg[:capacity]
	}
	return uint32(copy(unsafe.Slice((*byte)(ptr), capacity), msg))
}
func logImport(level int32, msg unsafe.Pointer, msgLen uint32, fields unsafe.Pointer, fieldsLen uint32) uint32 {
	return 0
}
func heartbeatImport(step, total int64) uint32 { return 0 }
