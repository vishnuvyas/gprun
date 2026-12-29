// MLP inference demo: 784 -> 512 -> 256 -> 10, batch 256, kernels chained on GPU
// with no intermediate readback.
package main

import (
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

func must[T any](v T, err error) T {
	if err != nil {
		fail("%v", err)
	}
	return v
}

func check(err error) {
	if err != nil {
		fail("%v", err)
	}
}

const batch = 256

var dimsList = []int{784, 512, 256, 10}

func cpuLinear(x, w, b []float32, B, I, O int, relu bool) []float32 {
	y := make([]float32, B*O)
	for r := 0; r < B; r++ {
		gpu.Heartbeat(int64(r), int64(B)) // CPU reference is slow in wasm; beat from the CPU side
		for c := 0; c < O; c++ {
			s := b[c]
			for k := 0; k < I; k++ {
				s += x[r*I+k] * w[k*O+c]
			}
			if relu && s < 0 {
				s = 0
			}
			y[r*O+c] = s
		}
	}
	return y
}

func cpuSoftmax(y []float32, B, O int) {
	for r := 0; r < B; r++ {
		row := y[r*O : (r+1)*O]
		m := row[0]
		for _, v := range row {
			if v > m {
				m = v
			}
		}
		var sum float64
		for i, v := range row {
			e := math.Exp(float64(v - m))
			row[i] = float32(e)
			sum += e
		}
		for i := range row {
			row[i] = float32(float64(row[i]) / sum)
		}
	}
}

func main() {
	rng := rand.New(rand.NewSource(42))
	randn := func(n int, scale float32) []float32 {
		s := make([]float32, n)
		for i := range s {
			s[i] = float32(rng.NormFloat64()) * scale
		}
		return s
	}
	nl := len(dimsList) - 1
	x := randn(batch*dimsList[0], 1)
	ws := make([][]float32, nl)
	bs := make([][]float32, nl)
	for l := 0; l < nl; l++ {
		I, O := dimsList[l], dimsList[l+1]
		ws[l] = randn(I*O, float32(math.Sqrt(2/float64(I))))
		bs[l] = randn(O, 0.1)
	}

	sh := must(gpu.LoadShader("mlp.wgsl"))
	pLin := must(gpu.NewPipeline(sh, "linear"))
	pSm := must(gpu.NewPipeline(sh, "softmax"))

	bX := must(gpu.NewBufferFrom(x, gpu.UsageStorage))
	acts := make([]*gpu.Buffer, nl+1)
	acts[0] = bX
	var wb, bb, ub []*gpu.Buffer
	for l := 0; l < nl; l++ {
		I, O := dimsList[l], dimsList[l+1]
		acts[l+1] = must(gpu.NewBufferN(batch * O))
		wb = append(wb, must(gpu.NewBufferFrom(ws[l], gpu.UsageStorage)))
		bb = append(bb, must(gpu.NewBufferFrom(bs[l], gpu.UsageStorage)))
		relu := uint32(1)
		if l == nl-1 {
			relu = 0
		}
		ub = append(ub, must(gpu.NewBufferFrom([]uint32{batch, uint32(I), uint32(O), relu}, gpu.UsageUniform)))
	}

	forward := func() {
		for l := 0; l < nl; l++ {
			O := uint32(dimsList[l+1])
			check(gpu.Dispatch(pLin, gpu.Binds(acts[l], wb[l], bb[l], acts[l+1], ub[l]),
				(O+15)/16, batch/16, 1))
		}
		last := nl - 1
		// auto layout: bind only the slots the entry point uses
		check(gpu.Dispatch(pSm, []gpu.Bind{{Slot: 3, Buffer: acts[nl]}, {Slot: 4, Buffer: ub[last]}},
			batch, 1, 1))
	}

	forward() // warmup
	check(gpu.Sync())
	const iters = 20
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		forward()
	}
	check(gpu.Sync())
	fmt.Printf("MLP %v batch=%d: %.3f ms/forward (GPU, %d chained dispatches, no intermediate readback)\n",
		dimsList, batch, time.Since(t0).Seconds()*1e3/iters, nl+1)

	got := must(gpu.ReadSlice[float32](acts[nl], batch*dimsList[nl]))

	t1 := time.Now()
	h := x
	for l := 0; l < nl; l++ {
		h = cpuLinear(h, ws[l], bs[l], batch, dimsList[l], dimsList[l+1], l < nl-1)
	}
	cpuSoftmax(h, batch, dimsList[nl])
	fmt.Printf("CPU reference: %v\n", time.Since(t1))

	maxErr := 0.0
	agree := 0
	O := dimsList[nl]
	for r := 0; r < batch; r++ {
		ga, ca := 0, 0
		for c := 0; c < O; c++ {
			if e := math.Abs(float64(got[r*O+c] - h[r*O+c])); e > maxErr {
				maxErr = e
			}
			if got[r*O+c] > got[r*O+ga] {
				ga = c
			}
			if h[r*O+c] > h[r*O+ca] {
				ca = c
			}
		}
		if ga == ca {
			agree++
		}
	}
	fmt.Printf("max abs prob err %.3g, argmax agreement %d/%d\n", maxErr, agree, batch)
	if maxErr > 1e-3 || agree < batch-2 {
		fail("verification failed")
	}
	fmt.Println("PASS")
}
