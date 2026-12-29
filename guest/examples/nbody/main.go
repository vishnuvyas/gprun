// Gravitational N-body demo: leapfrog (KDK) integrator entirely on the GPU,
// one readback at the end. Verified against a float64 CPU reference at small N.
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

const (
	dt  = 0.005
	eps = 0.05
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

// initial conditions: random uniform sphere, unit total mass, small random velocities.
func initial(n int, seed int64) (pos, vel []float32) {
	rng := rand.New(rand.NewSource(seed))
	pos = make([]float32, 4*n)
	vel = make([]float32, 4*n)
	for i := 0; i < n; i++ {
		for {
			x, y, z := rng.Float64()*2-1, rng.Float64()*2-1, rng.Float64()*2-1
			if x*x+y*y+z*z <= 1 {
				pos[4*i], pos[4*i+1], pos[4*i+2] = float32(x), float32(y), float32(z)
				break
			}
		}
		pos[4*i+3] = float32(1.0 / float64(n))
		for c := 0; c < 3; c++ {
			vel[4*i+c] = float32(rng.NormFloat64() * 0.2)
		}
	}
	return
}

// runGPU integrates steps steps and returns final pos/vel.
func runGPU(sh *gpu.Shader, n, steps int, pos0, vel0 []float32) (pos, vel []float32, elapsed time.Duration) {
	pDrift := must(gpu.NewPipeline(sh, "drift"))
	pAccel := must(gpu.NewPipeline(sh, "accel"))
	bPos := must(gpu.NewBufferFrom(pos0, gpu.UsageStorage))
	bVel := must(gpu.NewBufferFrom(vel0, gpu.UsageStorage))
	bAcc := must(gpu.NewBufferN(4 * n))
	mk := func(kick float32) *gpu.Buffer {
		raw := []uint32{math.Float32bits(dt), math.Float32bits(eps * eps), uint32(n), math.Float32bits(kick)}
		return must(gpu.NewBufferFrom(raw, gpu.UsageUniform))
	}
	uInit, uRun := mk(0), mk(0.5)
	groups := uint32((n + 127) / 128)
	bind := func(u *gpu.Buffer) []gpu.Bind { return gpu.Binds(bPos, bVel, bAcc, u) }

	t0 := time.Now()
	check(gpu.Dispatch(pAccel, bind(uInit), groups, 1, 1)) // initial acceleration
	for s := 0; s < steps; s++ {
		check(gpu.Dispatch(pDrift, bind(uRun), groups, 1, 1))
		check(gpu.Dispatch(pAccel, bind(uRun), groups, 1, 1))
		gpu.Heartbeat(int64(s+1), int64(steps)) // progress of work *submitted*; GPU runs behind it
	}
	check(gpu.Sync())
	elapsed = time.Since(t0)
	pos = must(gpu.ReadSlice[float32](bPos, 4*n))
	vel = must(gpu.ReadSlice[float32](bVel, 4*n))
	for _, b := range []*gpu.Buffer{bPos, bVel, bAcc, uInit, uRun} {
		check(b.Destroy())
	}
	return
}

func cpuAccel(n int, p []float64, m []float64, a []float64) {
	e2 := eps * eps
	for i := 0; i < n; i++ {
		var ax, ay, az float64
		for j := 0; j < n; j++ {
			dx, dy, dz := p[3*j]-p[3*i], p[3*j+1]-p[3*i+1], p[3*j+2]-p[3*i+2]
			r2 := dx*dx + dy*dy + dz*dz + e2
			f := m[j] / (r2 * math.Sqrt(r2))
			ax += dx * f
			ay += dy * f
			az += dz * f
		}
		a[3*i], a[3*i+1], a[3*i+2] = ax, ay, az
	}
}

func runCPU(n, steps int, pos0, vel0 []float32) (pos []float64) {
	p := make([]float64, 3*n)
	v := make([]float64, 3*n)
	m := make([]float64, n)
	a := make([]float64, 3*n)
	for i := 0; i < n; i++ {
		m[i] = float64(pos0[4*i+3])
		for c := 0; c < 3; c++ {
			p[3*i+c] = float64(pos0[4*i+c])
			v[3*i+c] = float64(vel0[4*i+c])
		}
	}
	cpuAccel(n, p, m, a)
	for s := 0; s < steps; s++ {
		gpu.Heartbeat(int64(s+1), int64(steps)) // CPU reference phase
		for k := range p {
			v[k] += 0.5 * dt * a[k]
			p[k] += v[k] * dt
		}
		cpuAccel(n, p, m, a)
		for k := range v {
			v[k] += 0.5 * dt * a[k]
		}
	}
	return p
}

// energy returns kinetic + potential (softened, G=1) in float64.
func energy(n int, pos, vel []float32) float64 {
	var ke, pe float64
	e2 := eps * eps
	for i := 0; i < n; i++ {
		mi := float64(pos[4*i+3])
		vx, vy, vz := float64(vel[4*i]), float64(vel[4*i+1]), float64(vel[4*i+2])
		ke += 0.5 * mi * (vx*vx + vy*vy + vz*vz)
		for j := i + 1; j < n; j++ {
			dx := float64(pos[4*j] - pos[4*i])
			dy := float64(pos[4*j+1] - pos[4*i+1])
			dz := float64(pos[4*j+2] - pos[4*i+2])
			pe -= mi * float64(pos[4*j+3]) / math.Sqrt(dx*dx+dy*dy+dz*dz+e2)
		}
	}
	return ke + pe
}

func main() {
	n := flag.Int("n", 4096, "particles for the main run")
	steps := flag.Int("steps", 100, "steps for the main run")
	vn := flag.Int("verify-n", 256, "particles for CPU verification")
	vsteps := flag.Int("verify-steps", 50, "steps for CPU verification")
	flag.Parse()

	sh := must(gpu.LoadShader("nbody.wgsl"))
	gpu.Log(gpu.LevelInfo, "nbody start", map[string]any{"n": *n, "steps": *steps, "verify_n": *vn, "verify_steps": *vsteps})

	// 1. verify against CPU float64 reference
	p0, v0 := initial(*vn, 7)
	gp, _, _ := runGPU(sh, *vn, *vsteps, p0, v0)
	t := time.Now()
	cp := runCPU(*vn, *vsteps, p0, v0)
	var maxErr float64
	for i := 0; i < *vn; i++ {
		for c := 0; c < 3; c++ {
			if e := math.Abs(float64(gp[4*i+c]) - cp[3*i+c]); e > maxErr {
				maxErr = e
			}
		}
	}
	fmt.Printf("verify N=%d steps=%d: max |pos_gpu - pos_cpu64| = %.3g (cpu ref %v)\n", *vn, *vsteps, maxErr, time.Since(t))
	gpu.Log(gpu.LevelInfo, "verification done", map[string]any{"max_pos_err": maxErr, "cpu_ref_ms": time.Since(t).Milliseconds()})
	if maxErr > 1e-3 {
		gpu.Log(gpu.LevelError, "GPU/CPU position mismatch", map[string]any{"max_pos_err": maxErr})
		fail("GPU/CPU position mismatch")
	}

	// 2. main run
	N := *n
	pos, vel := initial(N, 1)
	e0 := energy(N, pos, vel)
	gpos, gvel, el := runGPU(sh, N, *steps, pos, vel)
	e1 := energy(N, gpos, gvel)
	inter := float64(N) * float64(N) * float64(*steps+1)
	fmt.Printf("nbody N=%d steps=%d: %v total (%.2f ms/step, %.1f G interactions/s), single readback\n",
		N, *steps, el, el.Seconds()*1e3/float64(*steps), inter/el.Seconds()/1e9)
	drift := math.Abs((e1 - e0) / e0)
	fmt.Printf("energy: E0=%.6f E1=%.6f relative drift=%.3g\n", e0, e1, drift)
	gpu.Log(gpu.LevelInfo, "main run done", map[string]any{"gpu_ms": el.Milliseconds(), "energy_drift": drift, "interactions_per_s": inter / el.Seconds()})
	for _, f := range gpos {
		if math.IsNaN(float64(f)) {
			fail("NaN in positions")
		}
	}
	if drift > 0.01 {
		fail("energy drift too large")
	}
	fmt.Println("PASS")
}
