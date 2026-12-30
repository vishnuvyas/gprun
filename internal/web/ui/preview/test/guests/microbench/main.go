// microbench: costs of the guest <-> GPU path: sync latency, small readback latency, dispatch throughput,
// bulk buffer_write / buffer_read bandwidth. Prints "BENCH <name> <value> <unit>" lines; the same guest runs
// natively (gpurun run) and in the browser preview for an informal comparison.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"gpurun/guest/gpu"
)

const shader = `
@group(0) @binding(0) var<storage, read_write> data: array<u32>;
@compute @workgroup_size(1)
fn main() { data[0] = data[0] + 1u; }
`

func must[T any](v T, err error) T {
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(3)
	}
	return v
}
func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(3)
	}
}

func bench(name string, value float64, unit string) {
	fmt.Printf("BENCH %s %.2f %s\n", name, value, unit)
}

func main() {
	nsync := flag.Int("sync", 2000, "sync round trips")
	ndisp := flag.Int("disp", 20000, "dispatches")
	mib := flag.Int("mib", 64, "bulk transfer size in MiB")
	flag.Parse()
	sh := must(gpu.NewShader(shader))
	pl := must(gpu.NewPipeline(sh, "main"))
	small := must(gpu.NewBuffer(64, gpu.UsageStorage))
	binds := gpu.Binds(small)
	check(gpu.Sync())

	t0 := time.Now()
	for i := 0; i < *nsync; i++ {
		check(gpu.Sync())
	}
	bench("sync_latency", time.Since(t0).Seconds()*1e6/float64(*nsync), "us")

	var four [4]byte
	t0 = time.Now()
	for i := 0; i < *nsync; i++ {
		check(small.Read(four[:]))
	}
	bench("read4_latency", time.Since(t0).Seconds()*1e6/float64(*nsync), "us")

	t0 = time.Now()
	for i := 0; i < *ndisp; i++ {
		check(gpu.Dispatch(pl, binds, 1, 1, 1))
	}
	tRec := time.Since(t0)
	check(gpu.Sync())
	tAll := time.Since(t0)
	bench("dispatch_record", tRec.Seconds()*1e6/float64(*ndisp), "us/dispatch")
	bench("dispatch_total", tAll.Seconds()*1e6/float64(*ndisp), "us/dispatch")
	check(small.Read(four[:]))
	got := uint32(four[0]) | uint32(four[1])<<8 | uint32(four[2])<<16 | uint32(four[3])<<24
	// shared counter: a lost or duplicated dispatch changes it
	fmt.Printf("counter after %d dispatches: %d\n", *ndisp, got)

	n := *mib << 20
	big := must(gpu.NewBuffer(uint64(n), gpu.UsageStorage))
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i * 31)
	}
	check(gpu.Sync())
	const reps = 4
	t0 = time.Now()
	for i := 0; i < reps; i++ {
		check(big.Write(data))
	}
	check(gpu.Sync())
	bench("write_bandwidth", float64(n*reps)/(1<<20)/time.Since(t0).Seconds(), "MiB/s")
	back := make([]byte, n)
	t0 = time.Now()
	for i := 0; i < reps; i++ {
		check(big.Read(back))
	}
	bench("read_bandwidth", float64(n*reps)/(1<<20)/time.Since(t0).Seconds(), "MiB/s")
	for i := range data {
		if back[i] != data[i] {
			fmt.Printf("MISMATCH at %d\n", i)
			os.Exit(1)
		}
	}
	fmt.Println("roundtrip data verified")
}
