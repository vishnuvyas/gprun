// hang: a GPU guest that never heartbeats and does no GPU work after start: the liveness watchdog must
// stop it (manifest heartbeat_timeout_seconds = 3). With -busy it spins on the CPU instead of sleeping.
package main

import (
	"flag"
	"fmt"
	"time"

	"gpurun/guest/gpu"
)

func main() {
	busy := flag.Bool("busy", false, "burn CPU instead of sleeping")
	flag.Parse()
	b, err := gpu.NewBuffer(1024, gpu.UsageStorage)
	if err != nil {
		panic(err)
	}
	_ = b
	if err := gpu.Sync(); err != nil {
		panic(err)
	}
	fmt.Println("hang: one sync done, now silent (no heartbeat, no GPU work)")
	if *busy {
		x := 0
		for {
			x++
			if x < 0 {
				fmt.Println(x)
			}
		}
	}
	for {
		time.Sleep(200 * time.Millisecond)
	}
}
