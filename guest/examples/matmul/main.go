// Tiled matmul demo with CPU verification and timing.
package main

import (
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"time"

	"gpurun/guest/gpu"
)

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+f+"\n", a...)
	os.Exit(1)
}

func main() {
	n := flag.Int("n", 512, "matrix dimension (multiple of 16)")
	iters := flag.Int("iters", 10, "timed iterations")
	flag.Parse()
	N := *n
	if N%16 != 0 {
		fail("n must be a multiple of 16")
	}
	rng := rand.New(rand.NewSource(1))
	A := make([]float32, N*N)
	B := make([]float32, N*N)
	for i := range A {
		A[i] = rng.Float32() - 0.5
		B[i] = rng.Float32() - 0.5
	}
	t0 := time.Now()
	sh, err := gpu.LoadShader("matmul.wgsl", "__N__", fmt.Sprint(N))
	if err != nil {
		fail("%v", err)
	}
	pl, err := gpu.NewPipeline(sh, "main")
	if err != nil {
		fail("%v", err)
	}
	bA, err := gpu.NewBufferFrom(A, gpu.UsageStorage)
	if err != nil {
		fail("%v", err)
	}
	bB, _ := gpu.NewBufferFrom(B, gpu.UsageStorage)
	bC, err := gpu.NewBufferN(N * N)
	if err != nil {
		fail("%v", err)
	}
	binds := gpu.Binds(bA, bB, bC)
	g := uint32(N / 16)
	// warmup + first result
	if err := gpu.Dispatch(pl, binds, g, g, 1); err != nil {
		fail("%v", err)
	}
	if err := gpu.Sync(); err != nil {
		fail("%v", err)
	}
	fmt.Printf("setup+first run: %v\n", time.Since(t0))

	t1 := time.Now()
	for i := 0; i < *iters; i++ {
		if err := gpu.Dispatch(pl, binds, g, g, 1); err != nil {
			fail("%v", err)
		}
	}
	if err := gpu.Sync(); err != nil {
		fail("%v", err)
	}
	el := time.Since(t1)
	per := el.Seconds() / float64(*iters)
	fmt.Printf("matmul N=%d: %.3f ms/iter, %.1f GFLOP/s\n", N, per*1e3, 2*math.Pow(float64(N), 3)/per/1e9)

	C, err := gpu.ReadSlice[float32](bC, N*N)
	if err != nil {
		fail("%v", err)
	}
	// CPU verify (all rows up to N<=512, otherwise every 17th row)
	step := 1
	if N > 512 {
		step = 17
	}
	maxErr := 0.0
	t2 := time.Now()
	for i := 0; i < N; i += step {
		gpu.Heartbeat(int64(i), int64(N)) // long CPU-only phase: keep the watchdog satisfied
		for j := 0; j < N; j++ {
			var s float32
			for k := 0; k < N; k++ {
				s += A[i*N+k] * B[k*N+j]
			}
			if e := math.Abs(float64(s - C[i*N+j])); e > maxErr {
				maxErr = e
			}
		}
	}
	fmt.Printf("cpu verify (%v): max abs err %.3g\n", time.Since(t2), maxErr)
	if maxErr > 1e-3*math.Sqrt(float64(N)) {
		fail("verification failed")
	}
	fmt.Println("PASS")
}
