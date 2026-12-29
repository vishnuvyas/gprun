// Test guest for internal/abi. Built with GOOS=wasip1 GOARCH=wasm.
package main

import (
	"encoding/binary"
	"fmt"
	"unsafe"
)

//go:wasmimport gpu buffer_create
func bufferCreate(size uint64, usage uint32) uint32

//go:wasmimport gpu buffer_write
func bufferWrite(buf uint32, off uint64, ptr, n uint32) uint32

//go:wasmimport gpu buffer_read
func bufferRead(buf uint32, off uint64, ptr, n uint32) uint32

//go:wasmimport gpu buffer_destroy
func bufferDestroy(buf uint32) uint32

//go:wasmimport gpu shader_create
func shaderCreate(ptr, n uint32) uint32

//go:wasmimport gpu pipeline_create
func pipelineCreate(sh, ptr, n uint32) uint32

//go:wasmimport gpu dispatch
func dispatch(pl, bptr, bn, x, y, z uint32) uint32

//go:wasmimport gpu sync
func sync() uint32

//go:wasmimport gpu last_error
func lastError(ptr, cap uint32) uint32

func p(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	return uint32(uintptr(unsafe.Pointer(&b[0])))
}

func lastErr() string {
	b := make([]byte, 256)
	n := lastError(p(b), uint32(len(b)))
	return string(b[:n])
}

const bad = 0xFFFFFFF0

func main() {
	buf := bufferCreate(16, 0)
	fmt.Println("buf_nonzero", buf != 0)
	in := []byte("0123456789abcdef")
	fmt.Println("write", bufferWrite(buf, 0, p(in), 16))
	out := make([]byte, 8)
	fmt.Println("read", bufferRead(buf, 4, p(out), 8), string(out))
	// device-side range error
	fmt.Println("read_range", bufferRead(buf, 12, p(out), 8))
	fmt.Println("read_range_msg", lastErr())
	// invalid handle
	fmt.Println("write_badhandle", bufferWrite(999, 0, p(in), 4))
	fmt.Println("badhandle_msg", lastErr())
	// bad pointers / overflow lengths
	fmt.Println("write_badptr", bufferWrite(buf, 0, bad, 16))
	fmt.Println("badptr_msg", lastErr())
	fmt.Println("read_badptr", bufferRead(buf, 0, bad, 16))
	fmt.Println("write_hugelen", bufferWrite(buf, 0, 16, 0xFFFFFFFF))
	fmt.Println("read_hugelen", bufferRead(buf, 0, 0xFFFFFFFF, 0xFFFFFFFF))
	fmt.Println("write_offoverflow", bufferWrite(buf, ^uint64(0), p(in), 4))

	src := []byte("@compute @workgroup_size(1) fn main() {}")
	sh := shaderCreate(p(src), uint32(len(src)))
	fmt.Println("shader_nonzero", sh != 0)
	fmt.Println("shader_empty", shaderCreate(0, 0))
	fmt.Println("shader_empty_msg", lastErr())
	fmt.Println("shader_badptr", shaderCreate(bad, 10))
	entry := []byte("main")
	pl := pipelineCreate(sh, p(entry), 4)
	fmt.Println("pipe_nonzero", pl != 0)
	fmt.Println("pipe_badshader", pipelineCreate(777, p(entry), 4))
	fmt.Println("pipe_badptr", pipelineCreate(sh, bad, 4))

	binds := make([]byte, 16)
	binary.LittleEndian.PutUint32(binds[0:], 0)
	binary.LittleEndian.PutUint32(binds[4:], buf)
	binary.LittleEndian.PutUint32(binds[8:], 3)
	binary.LittleEndian.PutUint32(binds[12:], buf)
	fmt.Println("dispatch", dispatch(pl, p(binds), 2, 4, 5, 6))
	fmt.Println("dispatch_badpipe", dispatch(555, p(binds), 2, 1, 1, 1))
	fmt.Println("dispatch_badbuf", dispatch(pl, p(make([]byte, 8)), 1, 1, 1, 1))
	fmt.Println("dispatch_badptr", dispatch(pl, bad, 2, 1, 1, 1))
	big := make([]byte, 65*8)
	for i := 0; i < 65; i++ {
		binary.LittleEndian.PutUint32(big[i*8+4:], buf)
	}
	fmt.Println("dispatch_64", dispatch(pl, p(big), 64, 1, 1, 1))
	fmt.Println("dispatch_65", dispatch(pl, p(big), 65, 1, 1, 1))
	fmt.Println("dispatch_65_msg", lastErr())
	fmt.Println("dispatch_hugen", dispatch(pl, p(big), 0xFFFFFFFF, 1, 1, 1))
	fmt.Println("sync", sync())
	// last_error truncation and bad pointer
	tiny := make([]byte, 4)
	fmt.Println("lasterr_trunc", lastError(p(tiny), 4))
	fmt.Println("lasterr_badptr", lastError(bad, 4))
	fmt.Println("destroy", bufferDestroy(buf))
	fmt.Println("destroy_again", bufferDestroy(buf))
	fmt.Println("create_zero", bufferCreate(0, 0))
}
