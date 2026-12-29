// Test guest for the heartbeat watchdog. Built with GOOS=wasip1 GOARCH=wasm.
// Usage: beater <beat|silent|beat-then-spin|sync|cpu-beat|mixed|gpu-silent|gpu-busy>
package main

import (
	"fmt"
	"os"
	"time"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

//go:wasmimport gpu sync
func syncGPU() uint32

func spin() {
	x := 0
	for {
		x++
	}
}

// cpuFor burns CPU for d, calling heartbeat every 50ms (pure CPU work: no GPU calls).
func cpuFor(d time.Duration, beats *int64) {
	start, last := time.Now(), time.Now()
	x := 0
	for time.Since(start) < d {
		for i := 0; i < 20000; i++ {
			x += i ^ x
		}
		if time.Since(last) >= 50*time.Millisecond {
			*beats++
			heartbeat(*beats, 0)
			last = time.Now()
		}
	}
	sink = x
}

// gpuFor makes GPU (host) calls for d, calling heartbeat every 50ms.
func gpuFor(d time.Duration, beats *int64) {
	start, last := time.Now(), time.Now()
	for time.Since(start) < d {
		syncGPU()
		if time.Since(last) >= 50*time.Millisecond {
			*beats++
			heartbeat(*beats, 0)
			last = time.Now()
		}
	}
}

var sink int

func main() {
	mode := "beat"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	fmt.Println("start", mode)
	switch mode {
	case "beat": // heartbeats every 100ms for 1.2s, then exits normally
		for i := int64(1); i <= 12; i++ {
			heartbeat(i, 12)
			time.Sleep(100 * time.Millisecond)
		}
		fmt.Println("done")
	case "silent": // never heartbeats
		spin()
	case "beat-then-spin": // 3 heartbeats, then goes silent in wasm code
		for i := int64(1); i <= 3; i++ {
			heartbeat(i, 3)
			time.Sleep(100 * time.Millisecond)
		}
		spin()
	case "cpu-beat": // 1.5s of CPU-bound work whose only liveness signal is heartbeat calls
		var beats int64
		cpuFor(1500*time.Millisecond, &beats)
		fmt.Println("done beats", beats > 10)
	case "mixed": // CPU phase and GPU phase both beat; then silence in a CPU loop
		var beats int64
		cpuFor(500*time.Millisecond, &beats)
		fmt.Println("phase2 gpu")
		gpuFor(500*time.Millisecond, &beats)
		fmt.Println("phase3 silent")
		spin()
	case "gpu-busy": // 1.2s of GPU calls, never a heartbeat, then a normal exit
		for start := time.Now(); time.Since(start) < 1200*time.Millisecond; {
			syncGPU()
		}
		fmt.Println("done")
	case "gpu-silent": // endless GPU calls, never a heartbeat
		for {
			syncGPU()
		}
	case "sync": // blocks inside a host call
		fmt.Println("sync returned", syncGPU())
		fmt.Println("done")
	}
}
