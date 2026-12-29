// Test guest for the log/heartbeat imports. Built with GOOS=wasip1 GOARCH=wasm.
package main

import (
	"fmt"
	"unsafe"
)

//go:wasmimport gpu log
func logImport(level int32, msg unsafe.Pointer, msgLen uint32, fields unsafe.Pointer, fieldsLen uint32) uint32

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

func p(b []byte) unsafe.Pointer {
	if len(b) == 0 {
		return nil
	}
	return unsafe.Pointer(&b[0])
}

func lg(level int32, msg, fields string) uint32 {
	m, f := []byte(msg), []byte(fields)
	return logImport(level, p(m), uint32(len(m)), p(f), uint32(len(f)))
}

func main() {
	fmt.Println("ok_fields", lg(1, "hello", `{"a":1,"b":"x"}`))
	fmt.Println("no_fields", lg(2, "plain", ""))
	fmt.Println("bad_fields", lg(1, "badfields", `not json {`))
	fmt.Println("array_fields", lg(1, "arrayfields", `[1,2]`))
	fmt.Println("level_low", lg(-5, "low", ""))
	fmt.Println("level_high", lg(99, "high", ""))
	big := make([]byte, 20000)
	for i := range big {
		big[i] = 'x'
	}
	fmt.Println("big_msg", lg(1, string(big), ""))
	fmt.Println("hb1", heartbeat(1, 10))
	fmt.Println("hb2", heartbeat(7, 10))
	fmt.Println("badptr", logImport(1, unsafe.Pointer(uintptr(0xFFFFFFF0)), 16, nil, 0))
}
