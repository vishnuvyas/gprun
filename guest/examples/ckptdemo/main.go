// ckptdemo: a deterministic job that shows cooperative checkpoints. It evolves a float32 vector for
// -steps steps (CPU variant, or with -gpu a compute shader on the GPU), saves its state into /ckpt
// every -every steps (and whenever the host asks), and on a restart continues from the newest
// checkpoint. The final output (/out/x.f32, /out/digest.txt, /out/result.json) is bit-identical
// whether the run was interrupted or not: the state is the vector, the step counter and the
// random-number generator, and nothing else feeds the result.
//
//	gpurun run ckptdemo.tar --ckpt-dir ck --out out -- -steps 400 -every 50
//	gpurun run ckptdemo.tar --ckpt-dir ck --resume --out out2 -- -steps 400 -every 50
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	"gpurun/guest/gpu"
)

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+f+"\n", a...)
	os.Exit(3)
}

// rng is xorshift64*: a tiny generator whose whole state is one uint64.
type rng uint64

func (r *rng) next() uint64 {
	x := uint64(*r)
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	*r = rng(x)
	return x * 0x2545F4914F6CDD1D
}

type state struct {
	Step uint64 `json:"step"`
	RNG  uint64 `json:"rng"`
}

func f32bytes(x []float32) []byte {
	b := make([]byte, 4*len(x))
	for i, v := range x {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(v))
	}
	return b
}

func bytesF32(b []byte) []float32 {
	x := make([]float32, len(b)/4)
	for i := range x {
		x[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return x
}

func main() {
	steps := flag.Int("steps", 200, "total steps")
	every := flag.Int("every", 20, "checkpoint every N steps (0: only when the host asks)")
	n := flag.Int("n", 4096, "vector length")
	useGPU := flag.Bool("gpu", false, "evolve the vector with a compute shader (needs a GPU job)")
	delay := flag.Duration("delay", 0, "sleep per step (to make pausing observable)")
	ignoreStop := flag.Bool("ignore-stop", false, "never look at STOP_REQUESTED (a guest that cannot be migrated cooperatively: for testing hosts)")
	crashAt := flag.Int("crash-at", 0, "exit(9) without a checkpoint when this step is reached on a FRESH start (simulates a crash)")
	flag.Parse()

	st := state{RNG: 0x9E3779B97F4A7C15}
	x := make([]float32, *n)
	for i := range x {
		x[i] = float32(i%17) * 0.25
	}
	var xbuf *gpu.Buffer
	var pipe *gpu.Pipeline
	var params *gpu.Buffer
	if *useGPU {
		sh, err := gpu.LoadShader("step.wgsl")
		if err != nil {
			fail("%v", err)
		}
		if pipe, err = gpu.NewPipeline(sh, "main"); err != nil {
			fail("%v", err)
		}
		if xbuf, err = gpu.NewBufferFrom(x, gpu.UsageStorage); err != nil {
			fail("%v", err)
		}
		if params, err = gpu.NewBuffer(16, gpu.UsageUniform); err != nil {
			fail("%v", err)
		}
	}

	// Restore, if this attempt starts from a checkpoint.
	if r, ok := gpu.Resume(); ok {
		b, err := os.ReadFile(gpu.CheckpointPath("state.json"))
		if err != nil {
			fail("resuming from checkpoint %d: %v", r.Seq, err)
		}
		if err := json.Unmarshal(b, &st); err != nil {
			fail("state.json: %v", err)
		}
		if st.Step != r.Step {
			fail("state.json says step %d but the checkpoint was committed at step %d", st.Step, r.Step)
		}
		if *useGPU {
			err = gpu.LoadBuffer("x.f32", xbuf)
		} else {
			var raw []byte
			if raw, err = os.ReadFile(gpu.CheckpointPath("x.f32")); err == nil {
				x = bytesF32(raw)
			}
		}
		if err != nil {
			fail("restoring the vector: %v", err)
		}
		fmt.Printf("resumed from checkpoint %d at step %d\n", r.Seq, st.Step)
		gpu.Log(gpu.LevelInfo, "resumed", map[string]any{"seq": r.Seq, "step": st.Step})
	} else {
		fmt.Println("starting from step 0")
	}

	save := func() {
		sj, _ := json.Marshal(st)
		if err := os.WriteFile(gpu.CheckpointPath("state.json"), sj, 0o644); err != nil {
			fail("%v", err)
		}
		var err error
		if *useGPU {
			err = gpu.SaveBuffer("x.f32", xbuf)
		} else {
			err = os.WriteFile(gpu.CheckpointPath("x.f32"), f32bytes(x), 0o644)
		}
		if err != nil {
			fail("saving the vector: %v", err)
		}
		if err := gpu.Checkpoint(st.Step, map[string]any{"step": st.Step, "variant": map[bool]string{false: "cpu", true: "gpu"}[*useGPU]}); err != nil {
			// A failed checkpoint is not fatal: the previous one is intact, try again later.
			fmt.Fprintf(os.Stderr, "checkpoint failed: %v\n", err)
			return
		}
		fmt.Printf("checkpoint at step %d\n", st.Step)
	}

	for st.Step < uint64(*steps) {
		r := rng(st.RNG)
		if *useGPU {
			a := float32(0.999)
			b := float32(r.next()>>40) * (1.0 / 16777216) * 0.001
			if err := params.Write(gpu.Bytes([]uint32{uint32(*n), math.Float32bits(a), math.Float32bits(b), 0})); err != nil {
				fail("%v", err)
			}
			if err := gpu.Dispatch(pipe, gpu.Binds(xbuf, params), uint32((*n+63)/64), 1, 1); err != nil {
				fail("%v", err)
			}
			if err := gpu.Sync(); err != nil {
				fail("%v", err)
			}
		} else {
			for i := range x {
				v := float32(r.next()>>40) * (1.0 / 16777216)
				x[i] = x[i]*0.999 + v*0.001 + float32(i%13)*1e-5
			}
		}
		st.RNG = uint64(r)
		st.Step++
		fmt.Println("step", st.Step)
		gpu.Heartbeat(int64(st.Step), int64(*steps)) // liveness, and the pause point
		if *delay > 0 {
			time.Sleep(*delay)
		}
		if *crashAt > 0 && st.Step == uint64(*crashAt) {
			if _, resumed := gpu.Resume(); !resumed {
				fmt.Println("crashing")
				os.Exit(9)
			}
		}
		stop := !*ignoreStop && gpu.ShouldStop()
		if (*every > 0 && st.Step%uint64(*every) == 0 && st.Step < uint64(*steps)) || gpu.ShouldCheckpoint() || stop {
			save()
		}
		if stop {
			fmt.Println("stopping at the host's request")
			gpu.ExitStopped()
		}
	}

	if *useGPU {
		out, err := gpu.ReadSlice[float32](xbuf, *n)
		if err != nil {
			fail("%v", err)
		}
		x = out
	}
	raw := f32bytes(x)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if err := os.WriteFile("/out/x.f32", raw, 0o644); err != nil {
		fail("%v", err)
	}
	os.WriteFile("/out/digest.txt", []byte(digest+"\n"), 0o644)
	res, _ := json.MarshalIndent(map[string]any{"steps": *steps, "n": *n, "gpu": *useGPU, "digest": digest, "rng": strconv.FormatUint(st.RNG, 16)}, "", "  ")
	os.WriteFile("/out/result.json", append(res, '\n'), 0o644)
	fmt.Println("done, digest", digest)
}
