//go:build !wasip1

package gpu

import "unsafe"

// Host stubs so `go vet ./...` works off-wasm. They always fail with errno 5.

func bufferCreate(size uint64, usage uint32) uint32                              { return 0 }
func bufferWrite(buf uint32, offset uint64, ptr unsafe.Pointer, n uint32) uint32 { return 5 }
func bufferRead(buf uint32, offset uint64, ptr unsafe.Pointer, n uint32) uint32  { return 5 }
func bufferDestroy(buf uint32) uint32                                            { return 5 }
func shaderCreate(src unsafe.Pointer, n uint32) uint32                           { return 0 }
func pipelineCreate(shader uint32, entry unsafe.Pointer, n uint32) uint32        { return 0 }
func dispatch(pipeline uint32, binds unsafe.Pointer, nbinds uint32, x, y, z uint32) uint32 {
	return 5
}
func syncGPU() uint32                                      { return 5 }
func lastError(ptr unsafe.Pointer, capacity uint32) uint32 { return 0 }

func logImport(level int32, msg unsafe.Pointer, msgLen uint32, fields unsafe.Pointer, fieldsLen uint32) uint32 {
	return 0
}
func heartbeatImport(step, total int64) uint32 { return 0 }

func controlPoll() uint32                                               { return 0 }
func checkpointCommit(step int64, meta unsafe.Pointer, n uint32) uint32 { return 6 }
