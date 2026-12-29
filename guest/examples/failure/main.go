// failure: a deliberately failing guest, used to check that gpurun is fail-fast.
// Usage: failure <shader|bindings|read|ok>
// After any GPU error the host stops the guest, so the "guest saw error" and
// "UNREACHABLE" lines below must never appear.
package main

import (
	"fmt"
	"os"

	"gpurun/guest/gpu"
)

func main() {
	mode := "shader"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	fmt.Println("start:", mode)

	src := "bad.wgsl"
	if mode != "shader" {
		src = "good.wgsl"
	}
	sh, err := gpu.LoadShader(src)
	if err != nil {
		fmt.Println("guest saw error:", err)
		return
	}
	pl, err := gpu.NewPipeline(sh, "main")
	if err != nil {
		fmt.Println("guest saw error:", err)
		return
	}
	buf, err := gpu.NewBufferN(64)
	if err != nil {
		fmt.Println("guest saw error:", err)
		return
	}

	switch mode {
	case "bindings": // shader needs binding 0; bind nothing
		err = gpu.Dispatch(pl, nil, 1, 1, 1)
	case "read": // read past the end of the buffer
		out := make([]byte, 512)
		err = buf.Read(out)
	default: // "ok"
		if err = gpu.Dispatch(pl, gpu.Binds(buf), 1, 1, 1); err == nil {
			err = gpu.Sync()
		}
	}
	if err != nil {
		fmt.Println("guest saw error:", err)
		return
	}
	fmt.Println("finished without errors")
	if mode != "ok" {
		fmt.Println("UNREACHABLE: the host should have stopped this guest")
	}
}
