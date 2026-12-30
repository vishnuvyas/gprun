// spin: a GPU guest for the preview tests. It runs a compute kernel in a loop until -seconds elapsed
// (0 = until stopped), optionally heartbeating. Used for: Stop mid-run, play/stop memory cycles, and the
// watchdog test "GPU progress alone is liveness" (-hb=false with a heartbeat limit shorter than the run).
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"gpurun/guest/gpu"
)

const shader = `
struct P { n: u32, work: u32, pad0: u32, pad1: u32 };
@group(0) @binding(0) var<storage, read_write> data: array<f32>;
@group(0) @binding(1) var<uniform> p: P;
@compute @workgroup_size(256)
fn main(@builtin(global_invocation_id) g: vec3<u32>) {
    if (g.x < p.n) {
        var x = data[g.x] + 1.0;
        for (var i = 0u; i < p.work; i++) { x = fma(x, 0.999, 0.001); }
        data[g.x] = x;
    }
}
`

func must[T any](v T, err error) T {
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(3)
	}
	return v
}

func main() {
	n := flag.Int("n", 1<<20, "elements")
	seconds := flag.Float64("seconds", 0, "stop after this many seconds (0 = run until stopped)")
	hb := flag.Bool("hb", true, "call heartbeat")
	iters := flag.Int("iters", 20, "dispatches per step")
	work := flag.Int("work", 200, "fma loop length per thread")
	flag.Parse()
	sh := must(gpu.NewShader(shader))
	pl := must(gpu.NewPipeline(sh, "main"))
	data := must(gpu.NewBuffer(uint64(*n)*4, gpu.UsageStorage))
	par := must(gpu.NewBufferFrom([]uint32{uint32(*n), uint32(*work), 0, 0}, gpu.UsageUniform))
	binds := gpu.Binds(data, par)
	groups := uint32((*n + 255) / 256)
	fmt.Printf("spin: n=%d iters=%d work=%d seconds=%g hb=%v\n", *n, *iters, *work, *seconds, *hb)
	start := time.Now()
	for step := 0; ; step++ {
		for i := 0; i < *iters; i++ {
			if err := gpu.Dispatch(pl, binds, groups, 1, 1); err != nil {
				fmt.Fprintln(os.Stderr, "FAIL:", err)
				os.Exit(3)
			}
		}
		if err := gpu.Sync(); err != nil {
			fmt.Fprintln(os.Stderr, "FAIL:", err)
			os.Exit(3)
		}
		el := time.Since(start).Seconds()
		if *hb {
			total := int64(0)
			if *seconds > 0 {
				total = int64(*seconds * 1000)
			}
			gpu.Heartbeat(int64(el*1000), total)
		}
		if step%25 == 0 {
			gpu.Log(gpu.LevelInfo, "step", map[string]any{"step": step, "elapsed_s": el})
		}
		if *seconds > 0 && el >= *seconds {
			break
		}
	}
	out := make([]float32, 4)
	if err := data.Read(gpu.Bytes(out)); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(3)
	}
	fmt.Printf("spin: done, data[0..3]=%v\n", out)
}
