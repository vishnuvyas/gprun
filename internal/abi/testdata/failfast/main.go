// Test guest for fail-fast mode. Built with GOOS=wasip1 GOARCH=wasm.
// Usage: guest <case>. Prints "before", triggers one GPU failure, then prints "after".
// Under fail-fast the guest must be stopped before "after" is printed.
package main

import (
	"fmt"
	"os"
	"unsafe"
)

//go:wasmimport gpu buffer_create
func bufferCreate(size uint64, usage uint32) uint32

//go:wasmimport gpu buffer_write
func bufferWrite(buf uint32, off uint64, ptr, n uint32) uint32

//go:wasmimport gpu buffer_read
func bufferRead(buf uint32, off uint64, ptr, n uint32) uint32

//go:wasmimport gpu shader_create
func shaderCreate(ptr, n uint32) uint32

//go:wasmimport gpu pipeline_create
func pipelineCreate(sh, ptr, n uint32) uint32

//go:wasmimport gpu dispatch
func dispatch(pl, bptr, bn, x, y, z uint32) uint32

func p(b []byte) uint32 { return uint32(uintptr(unsafe.Pointer(&b[0]))) }

func main() {
	kind := "ok"
	if len(os.Args) > 1 {
		kind = os.Args[1]
	}
	fmt.Println("before")
	buf := bufferCreate(16, 0)
	data := make([]byte, 16)
	switch kind {
	case "ok":
		bufferWrite(buf, 0, p(data), 16)
	case "badhandle":
		bufferWrite(999, 0, p(data), 4)
	case "badptr":
		bufferWrite(buf, 0, 0xFFFFFFF0, 16)
	case "range":
		bufferRead(buf, 12, p(data), 8)
	case "emptyshader":
		shaderCreate(0, 0)
	case "badpipeline":
		pipelineCreate(999, p([]byte("main")), 4)
	case "badbuffer":
		bufferCreate(1<<62, 0) // device must refuse; fake rejects > 2 GiB
	case "dispatch":
		dispatch(999, 0, 0, 1, 1, 1)
	}
	fmt.Println("after")
}
