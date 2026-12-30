//go:build wasip1

package gpu

import "unsafe"

//go:wasmimport gpu buffer_create
func bufferCreate(size uint64, usage uint32) uint32

//go:wasmimport gpu buffer_write
func bufferWrite(buf uint32, offset uint64, ptr unsafe.Pointer, n uint32) uint32

//go:wasmimport gpu buffer_read
func bufferRead(buf uint32, offset uint64, ptr unsafe.Pointer, n uint32) uint32

//go:wasmimport gpu buffer_destroy
func bufferDestroy(buf uint32) uint32

//go:wasmimport gpu shader_create
func shaderCreate(src unsafe.Pointer, n uint32) uint32

//go:wasmimport gpu pipeline_create
func pipelineCreate(shader uint32, entry unsafe.Pointer, n uint32) uint32

//go:wasmimport gpu dispatch
func dispatch(pipeline uint32, binds unsafe.Pointer, nbinds uint32, x, y, z uint32) uint32

//go:wasmimport gpu sync
func syncGPU() uint32

//go:wasmimport gpu last_error
func lastError(ptr unsafe.Pointer, capacity uint32) uint32

//go:wasmimport gpu log
func logImport(level int32, msg unsafe.Pointer, msgLen uint32, fields unsafe.Pointer, fieldsLen uint32) uint32

//go:wasmimport gpu heartbeat
func heartbeatImport(step, total int64) uint32

//go:wasmimport gpu control_poll
func controlPoll() uint32

//go:wasmimport gpu checkpoint_commit
func checkpointCommit(step int64, meta unsafe.Pointer, n uint32) uint32
