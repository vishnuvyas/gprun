// vecscale: a distributed-mode demo. Reads /in/vec.f32 (little-endian float32), multiplies it on the
// GPU by params["factor"] from /job/spec.json, writes /out/result.f32 and /out/summary.json.
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"

	"gpurun/guest/gpu"
)

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+f+"\n", a...)
	os.Exit(3)
}

func main() {
	var spec struct {
		JobID  string            `json:"job_id"`
		Name   string            `json:"name"`
		Params map[string]string `json:"params"`
		Inputs []string          `json:"inputs"`
	}
	var node struct {
		Name string `json:"name"`
		GPU  *struct {
			Name    string `json:"name"`
			Backend string `json:"backend"`
		} `json:"gpu"`
		CPUCores int `json:"cpu_cores"`
	}
	readJSON := func(path string, v any) {
		b, err := os.ReadFile(path)
		if err != nil {
			fail("%v", err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			fail("%s: %v", path, err)
		}
	}
	readJSON("/job/spec.json", &spec)
	readJSON("/node/info.json", &node)
	gpuName := "none"
	if node.GPU != nil {
		gpuName = node.GPU.Name + " (" + node.GPU.Backend + ")"
	}
	fmt.Printf("job %s on worker %q, gpu %s, %d cores; inputs %v\n", spec.JobID, node.Name, gpuName, node.CPUCores, spec.Inputs)

	factor := 2.0
	if s, ok := spec.Params["factor"]; ok {
		f, err := strconv.ParseFloat(s, 32)
		if err != nil {
			fail("bad factor %q", s)
		}
		factor = f
	}

	raw, err := os.ReadFile("/in/vec.f32")
	if err != nil {
		fail("%v", err)
	}
	n := len(raw) / 4
	in := make([]float32, n)
	for i := range in {
		in[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	gpu.Log(gpu.LevelInfo, "scaling", map[string]any{"n": n, "factor": factor})
	gpu.Heartbeat(0, 3)

	sh, err := gpu.LoadShader("scale.wgsl")
	if err != nil {
		fail("%v", err)
	}
	pl, err := gpu.NewPipeline(sh, "main")
	if err != nil {
		fail("%v", err)
	}
	src, _ := gpu.NewBufferFrom(in, gpu.UsageStorage)
	dst, _ := gpu.NewBufferN(n)
	params, _ := gpu.NewBufferFrom([]uint32{uint32(n), math.Float32bits(float32(factor)), 0, 0}, gpu.UsageUniform)
	if err := gpu.Dispatch(pl, gpu.Binds(src, dst, params), uint32((n+255)/256), 1, 1); err != nil {
		fail("%v", err)
	}
	if err := gpu.Sync(); err != nil {
		fail("%v", err)
	}
	gpu.Heartbeat(1, 3)
	out, err := gpu.ReadSlice[float32](dst, n)
	if err != nil {
		fail("%v", err)
	}

	// verify against the CPU and write results
	var maxErr float64
	res := make([]byte, 4*n)
	for i, v := range out {
		want := float64(float32(in[i]) * float32(factor))
		if e := math.Abs(float64(v) - want); e > maxErr {
			maxErr = e
		}
		binary.LittleEndian.PutUint32(res[4*i:], math.Float32bits(v))
	}
	if maxErr > 1e-5 {
		fail("GPU result differs from CPU: max error %g", maxErr)
	}
	if err := os.WriteFile("/out/result.f32", res, 0o644); err != nil {
		fail("%v", err)
	}
	var sum float64
	for _, v := range out {
		sum += float64(v)
	}
	summary, _ := json.MarshalIndent(map[string]any{"n": n, "factor": factor, "sum": sum, "max_err": maxErr, "gpu": gpuName}, "", "  ")
	if err := os.WriteFile("/out/summary.json", append(summary, '\n'), 0o644); err != nil {
		fail("%v", err)
	}
	gpu.Heartbeat(3, 3)
	fmt.Printf("scaled %d elements by %g, sum=%g, max err %g\n", n, factor, sum, maxErr)
}
