package main

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"

	"gpurun/bench/overhead/gpushim"
)

type Cfg struct{ B, T, D, H, L, V, FF int }

type LayerOff struct{ wqkv, wo, wfc, wproj, ln1, ln2 int } // ln* = gamma offset (beta at +D)

type Layout struct {
	wte, wpe int
	lay      []LayerOff
	lnf      int
	ndecay   int
	total    int
}

func newLayout(c Cfg) *Layout {
	lo := &Layout{}
	o := 0
	lo.wte = o
	o += c.V * c.D
	lo.wpe = o
	o += c.T * c.D
	lo.lay = make([]LayerOff, c.L)
	for l := 0; l < c.L; l++ {
		lo.lay[l].wqkv = o
		o += c.D * 3 * c.D
		lo.lay[l].wo = o
		o += c.D * c.D
		lo.lay[l].wfc = o
		o += c.D * c.FF
		lo.lay[l].wproj = o
		o += c.FF * c.D
	}
	lo.ndecay = o
	for l := 0; l < c.L; l++ {
		lo.lay[l].ln1 = o
		o += 2 * c.D
		lo.lay[l].ln2 = o
		o += 2 * c.D
	}
	lo.lnf = o
	o += 2 * c.D
	lo.total = o
	return lo
}

// initParams: N(0,std) for matrices/embeddings, residual-out projections scaled by 1/sqrt(2L); LN gamma=1, beta=0
// (lnJitter>0 randomises LN params, used by the gradient check).
func initParams(c Cfg, lo *Layout, rng *rand.Rand, std float64, lnJitter float64) []float32 {
	P := make([]float32, lo.total)
	fill := func(off, n int, s float64) {
		for i := 0; i < n; i++ {
			P[off+i] = float32(rng.NormFloat64() * s)
		}
	}
	fill(lo.wte, c.V*c.D, std)
	fill(lo.wpe, c.T*c.D, std)
	rs := std / math.Sqrt(2*float64(c.L))
	ln := func(off int) {
		for i := 0; i < c.D; i++ {
			P[off+i] = 1 + float32(rng.NormFloat64()*lnJitter)
			P[off+c.D+i] = float32(rng.NormFloat64() * lnJitter)
		}
	}
	for l := 0; l < c.L; l++ {
		x := lo.lay[l]
		fill(x.wqkv, c.D*3*c.D, std)
		fill(x.wo, c.D*c.D, rs)
		fill(x.wfc, c.D*c.FF, std)
		fill(x.wproj, c.FF*c.D, rs)
		ln(x.ln1)
		ln(x.ln2)
	}
	ln(lo.lnf)
	return P
}

type op struct {
	name    string
	p       *gpu.Pipeline
	binds   []gpu.Bind
	x, y, z uint32
	flops   float64
}

type Model struct {
	c          Cfg
	lo         *Layout
	N          int
	st         *gpu.Buffer // step header + packed tokens
	P, G, M, V *gpu.Buffer
	hist       *gpu.Buffer // loss history
	fwd, bwd   []op        // bwd includes optimizer
	pipes      map[string]*gpu.Pipeline
	dummy      *gpu.Buffer
	stepBytes  []byte
	histLen    int
	scal       *gpu.Buffer
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func uni(w ...int) *gpu.Buffer {
	u := make([]uint32, 12)
	for i, x := range w {
		u[i] = uint32(x)
	}
	return must(gpu.NewBufferFrom(u, gpu.UsageUniform))
}

func uni20(w ...int) *gpu.Buffer {
	u := make([]uint32, 20)
	for i, x := range w {
		u[i] = uint32(x)
	}
	return must(gpu.NewBufferFrom(u, gpu.UsageUniform))
}

func bnd(a ...any) []gpu.Bind {
	var out []gpu.Bind
	for i := 0; i < len(a); i += 2 {
		out = append(out, gpu.Bind{Slot: uint32(a[i].(int)), Buffer: a[i+1].(*gpu.Buffer)})
	}
	return out
}

func buildPipes(c Cfg, lo *Layout) map[string]*gpu.Pipeline {
	rep := []string{
		"__B__", strconv.Itoa(c.B), "__T__", strconv.Itoa(c.T), "__D__", strconv.Itoa(c.D),
		"__H__", strconv.Itoa(c.H), "__V__", strconv.Itoa(c.V), "__N__", strconv.Itoa(c.B * c.T),
		"__PN__", strconv.Itoa(lo.total), "__NDECAY__", strconv.Itoa(lo.ndecay),
		"__NROWS__", strconv.Itoa(c.B * c.H * c.T), "__WTE__", strconv.Itoa(lo.wte), "__WPE__", strconv.Itoa(lo.wpe),
	}
	pm := map[string]*gpu.Pipeline{}
	for file, entries := range map[string][]string{
		"matmul.wgsl": {"mm"},
		"elem.wgsl": {"emb_fwd", "emb_bwd_wte", "emb_bwd_wpe", "ln_fwd", "ln_bwd", "ln_gb_bwd", "ce", "loss_sum",
			"gn_partial", "gn_final", "adamw"},
		"attn.wgsl": {"sm_fwd", "sm_bwd"},
	} {
		sh := must(gpu.LoadShader(file, rep...))
		for _, e := range entries {
			pm[e] = must(gpu.NewPipeline(sh, e))
		}
	}
	return pm
}

func NewModel(c Cfg, histLen int, P0 []float32) *Model {
	lo := newLayout(c)
	m := &Model{c: c, lo: lo, N: c.B * c.T, histLen: histLen}
	m.pipes = buildPipes(c, lo)
	N, D, FF, V, T, B := m.N, c.D, c.FF, c.V, c.T, c.B
	if c.V != 256 || c.D%64 != 0 || N%64 != 0 || c.T%64 != 0 || (3*D)%64 != 0 || FF%64 != 0 || c.D != c.H*64 {
		panic("unsupported config")
	}
	f := func(n int) *gpu.Buffer { return must(gpu.NewBufferN(n)) }
	m.P = must(gpu.NewBufferFrom(P0, gpu.UsageStorage))
	m.G, m.M, m.V = f(lo.total), f(lo.total), f(lo.total)
	zero := make([]float32, lo.total)
	check(m.M.Write(gpu.Bytes(zero)))
	check(m.V.Write(gpu.Bytes(zero)))
	m.hist = f(histLen)
	m.dummy = f(4)
	m.scal = f(4)
	part := f(256)
	tokWords := (B*(T+1) + 3) / 4
	m.stepBytes = make([]byte, (8+tokWords)*4)
	m.st = must(gpu.NewBuffer(uint64(len(m.stepBytes)), gpu.UsageStorage))

	add := func(list *[]op, name string, x, y, z int, binds []gpu.Bind) {
		*list = append(*list, op{name, m.pipes[name], binds, uint32(x), uint32(y), uint32(z), 0})
	}
	mmx := func(list *[]op, tag string, a, b, cc, r *gpu.Buffer, M, Nn, K, aoff, asm, ask, boff, bsk, bsn, coff, cld, mode int, bt [6]int, causal, nb int) {
		if M%64 != 0 || Nn%64 != 0 || K%16 != 0 {
			panic(fmt.Sprintf("mm %s bad dims %d %d %d", tag, M, Nn, K))
		}
		if r == nil {
			r = m.dummy
		}
		u := uni20(M, Nn, K, mode, aoff, asm, ask, boff, bsk, bsn, coff, cld, bt[0], bt[1], bt[2], bt[3], bt[4], bt[5], causal)
		*list = append(*list, op{"mm:" + tag, m.pipes["mm"], bnd(0, a, 1, b, 2, cc, 3, r, 4, u), uint32(Nn / 64), uint32(M / 64), uint32(nb), 2 * float64(M) * float64(Nn) * float64(K) * float64(nb)})
	}
	mm := func(list *[]op, tag string, a, b, cc, r *gpu.Buffer, M, Nn, K, aoff, asm, ask, boff, bsk, bsn, coff, cld, mode int) {
		mmx(list, tag, a, b, cc, r, M, Nn, K, aoff, asm, ask, boff, bsk, bsn, coff, cld, mode, [6]int{}, 0, 1)
	}
	BH := B * c.H
	HTT := c.H * T * T

	// activations
	xs := make([]*gpu.Buffer, c.L+1)
	for i := range xs {
		xs[i] = f(N * D)
	}
	type lay struct{ ln1o, st1, qkv, P, atto, xmid, ln2o, st2, hpre, hact *gpu.Buffer }
	ls := make([]lay, c.L)
	for l := range ls {
		ls[l] = lay{f(N * D), f(2 * N), f(N * 3 * D), f(BH * T * T), f(N * D), f(N * D), f(N * D), f(2 * N), f(N * FF), f(N * FF)}
	}
	xf, stf, logits, rowloss := f(N*D), f(2*N), f(N*V), f(N)
	dxA, dxB, dtmp, datt, dh, dqkv, dS := f(N*D), f(N*D), f(N*D), f(N*D), f(N*FF), f(N*3*D), f(BH*T*T)

	// ---- forward ----
	fw := &m.fwd
	add(fw, "emb_fwd", N, 1, 1, bnd(0, m.st, 1, m.P, 2, xs[0]))
	for l := 0; l < c.L; l++ {
		w, a := lo.lay[l], ls[l]
		add(fw, "ln_fwd", N, 1, 1, bnd(1, xs[l], 2, m.P, 3, a.ln1o, 4, a.st1, 5, uni(w.ln1)))
		mm(fw, "qkv", a.ln1o, m.P, a.qkv, nil, N, 3*D, D, 0, D, 1, w.wqkv, 3*D, 1, 0, 3*D, 0)
		// S = 0.125 * Q K^T (causal tiles only), softmax in place, O = P V
		mmx(fw, "attn_S", a.qkv, a.qkv, a.P, nil, T, T, 64, 0, 3*D, 1, D, 1, 3*D, 0, T, 5, [6]int{T * 3 * D, 64, T * 3 * D, 64, HTT, T * T}, 1, BH)
		add(fw, "sm_fwd", BH*T, 1, 1, bnd(0, a.P))
		mmx(fw, "attn_PV", a.P, a.qkv, a.atto, nil, T, 64, T, 0, T, 1, 2*D, 3*D, 1, 0, D, 0, [6]int{HTT, T * T, T * 3 * D, 64, T * D, 64}, 2, BH)
		mm(fw, "wo", a.atto, m.P, a.xmid, xs[l], N, D, D, 0, D, 1, w.wo, D, 1, 0, D, 2)
		add(fw, "ln_fwd", N, 1, 1, bnd(1, a.xmid, 2, m.P, 3, a.ln2o, 4, a.st2, 5, uni(w.ln2)))
		mm(fw, "fc+gelu", a.ln2o, m.P, a.hpre, a.hact, N, FF, D, 0, D, 1, w.wfc, FF, 1, 0, FF, 3)
		mm(fw, "proj", a.hact, m.P, xs[l+1], a.xmid, N, D, FF, 0, FF, 1, w.wproj, D, 1, 0, D, 2)
	}
	add(fw, "ln_fwd", N, 1, 1, bnd(1, xs[c.L], 2, m.P, 3, xf, 4, stf, 5, uni(lo.lnf)))
	mm(fw, "head", xf, m.P, logits, nil, N, V, D, 0, D, 1, lo.wte, 1, D, 0, V, 0)
	add(fw, "ce", N, 1, 1, bnd(0, m.st, 1, logits, 2, rowloss))
	add(fw, "loss_sum", 1, 1, 1, bnd(0, m.st, 1, rowloss, 2, m.hist))

	// ---- backward + optimizer ----
	bw := &m.bwd
	mm(bw, "dxf", logits, m.P, dtmp, nil, N, D, V, 0, V, 1, lo.wte, D, 1, 0, D, 0)
	mm(bw, "dwte_head", logits, xf, m.G, nil, V, D, N, 0, 1, V, 0, D, 1, lo.wte, D, 0)
	add(bw, "ln_bwd", N, 1, 1, bnd(1, dtmp, 2, xs[c.L], 3, m.P, 4, stf, 5, m.dummy, 6, dxA, 7, uni(lo.lnf, 0)))
	add(bw, "ln_gb_bwd", D/16, 1, 1, bnd(1, dtmp, 2, xs[c.L], 3, stf, 4, m.G, 5, uni(lo.lnf)))
	for l := c.L - 1; l >= 0; l-- {
		w, a := lo.lay[l], ls[l]
		mm(bw, "dh+gelu'", dxA, m.P, dh, a.hpre, N, FF, D, 0, D, 1, w.wproj, 1, D, 0, FF, 4)
		mm(bw, "dWproj", a.hact, dxA, m.G, nil, FF, D, N, 0, 1, FF, 0, D, 1, w.wproj, D, 0)
		mm(bw, "dc", dh, m.P, dtmp, nil, N, D, FF, 0, FF, 1, w.wfc, 1, FF, 0, D, 0)
		mm(bw, "dWfc", a.ln2o, dh, m.G, nil, D, FF, N, 0, 1, D, 0, FF, 1, w.wfc, FF, 0)
		add(bw, "ln_bwd", N, 1, 1, bnd(1, dtmp, 2, a.xmid, 3, m.P, 4, a.st2, 5, dxA, 6, dxB, 7, uni(w.ln2, 1)))
		add(bw, "ln_gb_bwd", D/16, 1, 1, bnd(1, dtmp, 2, a.xmid, 3, a.st2, 4, m.G, 5, uni(w.ln2)))
		mm(bw, "datt", dxB, m.P, datt, nil, N, D, D, 0, D, 1, w.wo, 1, D, 0, D, 0)
		mm(bw, "dWo", a.atto, dxB, m.G, nil, D, D, N, 0, 1, D, 0, D, 1, w.wo, D, 0)
		bhd := [6]int{T * D, 64, T * 3 * D, 64, HTT, T * T}
		// dP = dO V^T
		mmx(bw, "attn_dP", datt, a.qkv, dS, nil, T, T, 64, 0, D, 1, 2*D, 1, 3*D, 0, T, 0, bhd, 1, BH)
		add(bw, "sm_bwd", BH*T, 1, 1, bnd(1, a.P, 2, dS))
		// dV = P^T dO ; dQ = dS K ; dK = dS^T Q
		mmx(bw, "attn_dV", a.P, datt, dqkv, nil, T, 64, T, 0, 1, T, 0, D, 1, 2*D, 3*D, 0, [6]int{HTT, T * T, T * D, 64, T * 3 * D, 64}, 3, BH)
		mmx(bw, "attn_dQ", dS, a.qkv, dqkv, nil, T, 64, T, 0, T, 1, D, 3*D, 1, 0, 3*D, 0, [6]int{HTT, T * T, T * 3 * D, 64, T * 3 * D, 64}, 2, BH)
		mmx(bw, "attn_dK", dS, a.qkv, dqkv, nil, T, 64, T, 0, 1, T, 0, 3*D, 1, D, 3*D, 0, [6]int{HTT, T * T, T * 3 * D, 64, T * 3 * D, 64}, 3, BH)
		mm(bw, "da", dqkv, m.P, dtmp, nil, N, D, 3*D, 0, 3*D, 1, w.wqkv, 1, 3*D, 0, D, 0)
		mm(bw, "dWqkv", a.ln1o, dqkv, m.G, nil, D, 3*D, N, 0, 1, D, 0, 3*D, 1, w.wqkv, 3*D, 0)
		add(bw, "ln_bwd", N, 1, 1, bnd(1, dtmp, 2, xs[l], 3, m.P, 4, a.st1, 5, dxB, 6, dxA, 7, uni(w.ln1, 1)))
		add(bw, "ln_gb_bwd", D/16, 1, 1, bnd(1, dtmp, 2, xs[l], 3, a.st1, 4, m.G, 5, uni(w.ln1)))
	}
	add(bw, "emb_bwd_wte", V, 1, 1, bnd(0, m.st, 1, dxA, 2, m.G))
	add(bw, "emb_bwd_wpe", T, 1, 1, bnd(1, dxA, 2, m.G))
	add(bw, "gn_partial", 256, 1, 1, bnd(1, m.G, 2, part))
	add(bw, "gn_final", 1, 1, 1, bnd(1, part, 2, m.scal))
	add(bw, "adamw", (lo.total+255)/256, 1, 1, bnd(0, m.st, 1, m.P, 2, m.G, 3, m.M, 4, m.V, 5, m.scal))
	return m
}

func (m *Model) NumOps() (int, int) { return len(m.fwd), len(m.bwd) }

func run(ops []op) {
	for i := range ops {
		o := &ops[i]
		check(gpu.Dispatch(o.p, o.binds, o.x, o.y, o.z))
	}
}

// SetStep uploads header + tokens (B*(T+1) bytes). slot = loss-history index for this pass.
func (m *Model) SetStep(lr float32, step int, slot int, tok []byte) {
	b := m.stepBytes
	put := func(i int, v uint32) {
		b[i*4], b[i*4+1], b[i*4+2], b[i*4+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
	}
	t := float64(step + 1)
	put(0, math.Float32bits(lr))
	put(1, math.Float32bits(float32(1/(1-math.Pow(0.9, t)))))
	put(2, math.Float32bits(float32(1/(1-math.Pow(0.95, t)))))
	put(3, uint32(slot))
	copy(b[32:], tok)
	check(m.st.Write(b))
}

func (m *Model) Forward()  { run(m.fwd) }
func (m *Model) Backward() { run(m.bwd) }
func (m *Model) ReadLoss(slot int) float32 {
	var v [1]float32
	check(m.hist.ReadAt(uint64(slot)*4, gpu.Bytes(v[:])))
	return v[0]
}
