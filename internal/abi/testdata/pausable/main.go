// Test guest for pause / control / checkpoint behavior. Built with GOOS=wasip1 GOARCH=wasm.
// Usage: pausable <count N | spin | ckpt N K | poll | errs>
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
	"unsafe"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

//go:wasmimport gpu control_poll
func controlPoll() uint32

//go:wasmimport gpu checkpoint_commit
func checkpointCommit(step int64, meta unsafe.Pointer, n uint32) uint32

//go:wasmimport gpu last_error
func lastError(ptr unsafe.Pointer, capacity uint32) uint32

func commit(step int64, meta string) uint32 {
	b := []byte(meta)
	var p unsafe.Pointer
	if len(b) > 0 {
		p = unsafe.Pointer(&b[0])
	}
	return checkpointCommit(step, p, uint32(len(b)))
}

func lastErr() string {
	buf := make([]byte, 256)
	n := lastError(unsafe.Pointer(&buf[0]), uint32(len(buf)))
	return string(buf[:n])
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func main() {
	mode := os.Args[1]
	switch mode {
	case "count": // N ticks, 20ms apart, each a heartbeat (a host call: a pause point)
		n := atoi(os.Args[2])
		for i := 0; i < n; i++ {
			heartbeat(int64(i), int64(n))
			fmt.Println("tick", i)
			time.Sleep(20 * time.Millisecond)
		}
		fmt.Println("done")
	case "spin": // never calls the host (after announcing itself)
		fmt.Println("spinning")
		x := 0
		for {
			x++
		}
	case "ckpt": // resumable counter: state in /ckpt/state, commit every K steps
		n, k := atoi(os.Args[2]), atoi(os.Args[3])
		start := 0
		if b, err := os.ReadFile("/ckpt/state"); err == nil {
			start = atoi(string(b))
			fmt.Println("resumed at", start)
		}
		for i := start; i < n; i++ {
			heartbeat(int64(i), int64(n))
			if i%k == 0 && i > start {
				os.WriteFile("/ckpt/state", []byte(strconv.Itoa(i)), 0o644)
				fmt.Println("commit", i, commit(int64(i), fmt.Sprintf(`{"i":%d}`, i)))
			}
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Println("done")
	case "poll": // print control flags as they change; exit 75 on STOP
		last := ^uint32(0)
		for i := 0; i < 1000; i++ {
			if f := controlPoll(); f != last {
				fmt.Println("flags", f)
				last = f
				if f&4 != 0 {
					os.Exit(75)
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	case "clock": // the monotonic clock must not include paused time (the test pauses 700ms after tick 0; the loop itself takes ~600ms)
		heartbeat(0, 0)
		fmt.Println("tick 0")
		t0 := time.Now()
		for i := 1; i < 30; i++ {
			heartbeat(int64(i), 0)
			time.Sleep(20 * time.Millisecond)
		}
		if el := time.Since(t0); el < time.Second {
			fmt.Println("monotonic-excludes-pause", el)
		} else {
			fmt.Println("monotonic-includes-pause", el)
		}
	case "errs": // checkpoint_commit error paths
		os.WriteFile("/ckpt/a", []byte("a"), 0o644)
		fmt.Println("badmeta", commit(1, "{not json"), lastErr())
		fmt.Println("ok", commit(2, `{"x":1}`))
		fmt.Println("nometa", commit(3, ""))
		big := make([]byte, 5000)
		os.WriteFile("/ckpt/big", big, 0o644)
		fmt.Println("toolarge", commit(4, ""), lastErr())
	}
}
