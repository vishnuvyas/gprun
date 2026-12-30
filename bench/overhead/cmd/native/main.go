// Byte-level GPT training on the gpurun runtime: hand-written WGSL forward/backward/AdamW, everything resident on GPU.
package main

import (
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"time"

	"gpurun/bench/overhead/gpushim"
)

var (
	steps    = flag.Int("steps", 1000, "training steps")
	mode     = flag.String("mode", "train", "train | check | profile")
	tiny     = flag.Bool("tiny", false, "tiny config (used by check)")
	seed     = flag.Int64("seed", 1, "RNG seed")
	logEvery = flag.Int("log", 50, "log train loss every N steps")
	evalAt   = flag.String("eval", "0,250,500,1000", "comma list of steps for val loss")
	dataDir  = flag.String("data", "/in", "data dir")
)

var specCfg = Cfg{B: 32, T: 256, D: 256, H: 4, L: 6, V: 256, FF: 1024}
var tinyCfg = Cfg{B: 2, T: 128, D: 128, H: 2, L: 2, V: 256, FF: 512}

type sampler struct {
	f    *os.File
	size int64
	rng  *rand.Rand
	c    Cfg
}

func newSampler(path string, seed int64, c Cfg) *sampler {
	f := must(os.Open(path))
	st := must(f.Stat())
	return &sampler{f: f, size: st.Size(), rng: rand.New(rand.NewSource(seed)), c: c}
}

func (s *sampler) batch(dst []byte) {
	w := s.c.T + 1
	for b := 0; b < s.c.B; b++ {
		pos := s.rng.Int63n(s.size - int64(w))
		if _, err := s.f.ReadAt(dst[b*w:(b+1)*w], pos); err != nil {
			panic(err)
		}
	}
}

func lrAt(step int) float32 {
	w := float64(step+1) / 100
	if w > 1 {
		w = 1
	}
	return float32(3e-4 * w)
}

func parseSet(s string) map[int]bool {
	m := map[int]bool{}
	var cur, have = 0, false
	for _, ch := range s + "," {
		if ch == ',' {
			if have {
				m[cur] = true
			}
			cur, have = 0, false
		} else {
			cur = cur*10 + int(ch-'0')
			have = true
		}
	}
	return m
}

func main() {
	flag.Parse()
	switch *mode {
	case "check":
		runCheck()
	case "overhead":
		runOverhead()
	default:
		runTrain(*mode == "profile")
	}
}

func runCheck() {
	c := tinyCfg
	lo := newLayout(c)
	rng := rand.New(rand.NewSource(7))
	P := initParams(c, lo, rng, 0.1, 0.2)
	tok := make([]byte, c.B*(c.T+1))
	for i := range tok {
		tok[i] = byte(rng.Intn(256))
	}
	m := NewModel(c, 4, P)
	m.SetStep(0, 0, 0, tok)
	m.Forward()
	m.Backward() // also applies AdamW with lr=0: params unchanged except moments
	check(gpu.Sync())
	gl := m.ReadLoss(0)
	G := must(gpu.ReadSlice[float32](m.G, lo.total))
	P2 := must(gpu.ReadSlice[float32](m.P, lo.total))
	for i := range P {
		if P[i] != P2[i] {
			panic(fmt.Sprintf("lr=0 step changed param %d (decay): %g -> %g", i, P[i], P2[i]))
		}
	}
	cl := cpuLoss(c, lo, P, tok)
	fmt.Printf("loss GPU %.6f  CPU(f64) %.6f  diff %.2e\n", gl, cl, math.Abs(float64(gl)-cl))
	if math.Abs(float64(gl)-cl) > 1e-4 {
		fmt.Println("CHECK FAIL (loss)")
		os.Exit(1)
	}
	// finite differences on a sample of elements of every tensor kind
	type ten struct {
		name   string
		off, n int
	}
	ts := []ten{{"wte", lo.wte, c.V * c.D}, {"wpe", lo.wpe, c.T * c.D}, {"lnf.g", lo.lnf, c.D}, {"lnf.b", lo.lnf + c.D, c.D}}
	for l := 0; l < c.L; l++ {
		w := lo.lay[l]
		ts = append(ts, ten{fmt.Sprintf("L%d.wqkv", l), w.wqkv, c.D * 3 * c.D}, ten{fmt.Sprintf("L%d.wo", l), w.wo, c.D * c.D},
			ten{fmt.Sprintf("L%d.wfc", l), w.wfc, c.D * c.FF}, ten{fmt.Sprintf("L%d.wproj", l), w.wproj, c.FF * c.D},
			ten{fmt.Sprintf("L%d.ln1.g", l), w.ln1, c.D}, ten{fmt.Sprintf("L%d.ln1.b", l), w.ln1 + c.D, c.D},
			ten{fmt.Sprintf("L%d.ln2.g", l), w.ln2, c.D}, ten{fmt.Sprintf("L%d.ln2.b", l), w.ln2 + c.D, c.D})
	}
	worst := 0.0
	const eps = 1e-3
	pp := make([]float32, len(P))
	copy(pp, P)
	for _, t := range ts {
		tw := 0.0
		for k := 0; k < 2; k++ {
			gpu.Heartbeat(int64(k), 2)
			i := t.off + rng.Intn(t.n)
			if t.name == "wte" && k == 0 { // make sure a used token row is tested: first input token
				i = t.off + int(tok[0])*c.D + rng.Intn(c.D)
			}
			orig := pp[i]
			pp[i] = orig + eps
			lp := cpuLoss(c, lo, pp, tok)
			pp[i] = orig - eps
			lm := cpuLoss(c, lo, pp, tok)
			pp[i] = orig
			fd := (lp - lm) / (2 * eps)
			g := float64(G[i])
			rel := math.Abs(g-fd) / (math.Abs(fd) + math.Abs(g) + 1e-4)
			if rel > tw {
				tw = rel
			}
			fmt.Printf("  %-10s [%7d] gpu % .6e  fd % .6e  rel %.2e\n", t.name, i-t.off, g, fd, rel)
		}
		if tw > worst {
			worst = tw
		}
	}
	fmt.Printf("worst relative error %.3e\n", worst)
	if worst > 2e-2 {
		fmt.Println("CHECK FAIL (gradients)")
		os.Exit(1)
	}
	fmt.Println("CHECK PASS")
}

func runTrain(profile bool) {
	tStart := time.Now()
	c := specCfg
	if *tiny {
		c = tinyCfg
	}
	lo := newLayout(c)
	rng := rand.New(rand.NewSource(*seed))
	P := initParams(c, lo, rng, 0.02, 0)
	evals := parseSet(*evalAt)
	const nval = 20
	histLen := *steps + nval + 8
	m := NewModel(c, histLen, P)
	nf, nb := m.NumOps()
	fmt.Printf("config %+v params=%d dispatches/step=%d (fwd %d + bwd/opt %d)\n", c, lo.total, nf+nb, nf, nb)
	tr := newSampler(*dataDir+"/train.u8", *seed+100, c)
	va := newSampler(*dataDir+"/val.u8", 4242, c)
	w := c.B * (c.T + 1)
	valBatches := make([][]byte, nval)
	for i := range valBatches {
		valBatches[i] = make([]byte, w)
		va.batch(valBatches[i])
	}
	check(gpu.Sync())
	fmt.Printf("startup (guest start -> model resident, shaders compiled): %.2fs\n", time.Since(tStart).Seconds())

	evalVal := func(step int) {
		te := time.Now()
		for i, vb := range valBatches {
			m.SetStep(0, 0, *steps+i, vb)
			m.Forward()
		}
		check(gpu.Sync())
		var s float64
		for i := range valBatches {
			s += float64(m.ReadLoss(*steps + i))
		}
		fmt.Printf("EVAL step %d val_loss %.4f (%.2fs)\n", step, s/nval, time.Since(te).Seconds())
	}

	if profile {
		profileOps(m, tr, w)
		return
	}
	tok := make([]byte, w)
	var evalTime time.Duration
	var t20 time.Time
	var recTime time.Duration
	var recSteps int
	var sumEval20 time.Duration
	t0 := time.Now()
	if evals[0] {
		te := time.Now()
		evalVal(0)
		evalTime += time.Since(te)
	}
	trainStart := time.Now()
	intervalStart := time.Now()
	intervalEval := time.Duration(0)
	intervalFrom := 0
	for step := 0; step < *steps; step++ {
		gpu.Heartbeat(int64(step), int64(*steps))
		tr.batch(tok)
		tr0 := time.Now()
		m.SetStep(lrAt(step), step, step, tok)
		m.Forward()
		m.Backward()
		if step >= 20 {
			recTime += time.Since(tr0)
			recSteps++
		}
		if step == 19 {
			check(gpu.Sync())
			t20 = time.Now()
			sumEval20 = evalTime
		}
		done := step + 1
		if step%*logEvery == 0 || done == *steps {
			l := m.ReadLoss(step) // syncs
			now := time.Now()
			fmt.Printf("step %4d train_loss %.4f lr %.2e  (%.1f ms/step in last interval)\n", step, l, lrAt(step),
				(now.Sub(intervalStart)-intervalEval).Seconds()*1000/float64(done-intervalFrom))
			intervalStart, intervalEval, intervalFrom = now, 0, done
		}
		if evals[done] {
			te := time.Now()
			check(gpu.Sync())
			evalVal(done)
			d := time.Since(te)
			evalTime += d
			intervalEval += d
		}
	}
	check(gpu.Sync())
	total := time.Since(t0)
	_ = trainStart
	n := *steps - 20
	if n > 0 {
		dur := time.Since(t20) - (evalTime - sumEval20)
		per := dur.Seconds() / float64(n)
		fmt.Printf("STEADY (steps 20..%d, eval excluded): %.2f ms/step  %.0f tokens/s  (guest CPU time recording dispatches: %.2f ms/step)\n",
			*steps, per*1000, float64(c.B*c.T)/per, recTime.Seconds()*1000/float64(recSteps))
	}
	fmt.Printf("TOTAL train loop wall %.1fs (eval %.1fs); process wall incl. startup %.1fs\n", total.Seconds(), evalTime.Seconds(), time.Since(tStart).Seconds())
	// full train-loss curve every 50 steps for the record
	var curve []float32
	for s := 0; s < *steps; s += 50 {
		curve = append(curve, m.ReadLoss(s))
	}
	fmt.Printf("train_loss_every_50 %v\n", curve)
}

func profileOps(m *Model, tr *sampler, w int) {
	tok := make([]byte, w)
	tr.batch(tok)
	m.SetStep(3e-4, 5, 0, tok)
	m.Forward()
	m.Backward()
	check(gpu.Sync())
	const rep = 10
	agg := map[string]float64{}
	cnt := map[string]int{}
	fl := map[string]float64{} // MFLOP per step per name
	all := append(append([]op{}, m.fwd...), m.bwd...)
	var total float64
	for i := range all {
		o := all[i]
		t0 := time.Now()
		for r := 0; r < rep; r++ {
			check(gpu.Dispatch(o.p, o.binds, o.x, o.y, o.z))
		}
		check(gpu.Sync())
		ms := time.Since(t0).Seconds() * 1000 / rep
		agg[o.name] += ms
		cnt[o.name]++
		fl[o.name] += o.flops / 1e6
		total += ms
	}
	var names []string
	for k := range agg {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool { return agg[names[i]] > agg[names[j]] })
	fmt.Printf("PROFILE (each op replayed %dx then synced; ms per step, sum over %d ops = %.1f ms)\n", rep, len(all), total)
	for _, k := range names {
		extra := ""
		if fl[k] > 0 {
			extra = fmt.Sprintf("  %6.0f GFLOP/s", fl[k]/agg[k]) // flops in GFLOP / ms = TFLOP/s*1e3... see below
		}
		fmt.Printf("  %-14s x%-3d %8.2f ms  %5.1f%%%s\n", k, cnt[k], agg[k], 100*agg[k]/total, extra)
	}
}

// runOverhead replays the step's dispatch sequence with every grid forced to 1x1x1: what remains is the per-dispatch
// cost of guest -> wazero -> host -> Metal command recording and submission, with (almost) no GPU compute.
func runOverhead() {
	c := specCfg
	lo := newLayout(c)
	P := initParams(c, lo, rand.New(rand.NewSource(1)), 0.02, 0)
	m := NewModel(c, 64, P)
	all := append(append([]op{}, m.fwd...), m.bwd...)
	for i := range all {
		all[i].x, all[i].y, all[i].z = 1, 1, 1
	}
	check(gpu.Sync())
	for rep := 0; rep < 3; rep++ {
		t0 := time.Now()
		const iters = 50
		for it := 0; it < iters; it++ {
			run(all)
		}
		tRec := time.Since(t0)
		check(gpu.Sync())
		tAll := time.Since(t0)
		fmt.Printf("OVERHEAD %d dispatches/step: guest record %.3f ms/step (%.1f us/dispatch), record+GPU-drain %.3f ms/step\n",
			len(all), tRec.Seconds()*1000/iters, tRec.Seconds()*1e6/iters/float64(len(all)), tAll.Seconds()*1000/iters)
	}
}
