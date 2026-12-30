// Per-kernel isolated benchmark of the bench/gpurun WGSL kernels at the exact shapes of the GPT step.
// Each kernel: N back-to-back dispatches (rotating over K buffer sets to avoid cache residency), one Sync at the end.
// Wall time of the amortized batch (internal/gpu has no timestamp-query API). Output: JSON lines + table.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpurun/internal/gpu"
)

const (
	B, T, D, H, L, V, FF = 32, 256, 256, 4, 6, 256, 1024
	N                    = B * T
	BH                   = B * H
	KSETS                = 3
)

var dev gpu.Device

func must[X any](v X, e gpu.Errno) X {
	if e != gpu.OK {
		panic(fmt.Sprintf("gpu errno %d: %s", e, dev.LastError()))
	}
	return v
}
func chk(e gpu.Errno) {
	if e != gpu.OK {
		panic(fmt.Sprintf("gpu errno %d: %s", e, dev.LastError()))
	}
}

var pool []byte

func fillRandom(h gpu.Handle, size uint64, positive bool) {
	const chunk = 8 << 20
	for off := uint64(0); off < size; off += chunk {
		n := uint64(chunk)
		if off+n > size {
			n = size - off
		}
		// rotate start in the pool for variety
		s := uint64(rand.Intn(len(pool) - chunk))
		chk(dev.BufferWrite(h, off, pool[s:s+n]))
	}
}

func buf(nfloat int) gpu.Handle {
	h := must(dev.BufferCreate(uint64(nfloat)*4, gpu.UsageStorage))
	fillRandom(h, uint64(nfloat)*4, false)
	return h
}

func uniBuf(w ...int) gpu.Handle {
	u := make([]byte, 80)
	for i, x := range w {
		v := uint32(x)
		u[i*4], u[i*4+1], u[i*4+2], u[i*4+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
	}
	h := must(dev.BufferCreate(80, gpu.UsageUniform))
	chk(dev.BufferWrite(h, 0, u))
	return h
}

type disp struct {
	pipe    gpu.Handle
	binds   []gpu.Binding
	x, y, z uint32
}

type kern struct {
	name  string
	group string  // grouping for comparison
	count int     // per training step
	sets  []disp  // rotating
	flops float64 // nominal per dispatch (full, un-masked)
	bytes float64 // nominal DRAM bytes per dispatch (unique read+write)
	note  string
}

var (
	pipes  = map[string]gpu.Handle{}
	layout struct{ wte, wpe, wqkv, wo, wfc, wproj, ln1, ln2, lnf, ndecay, total int }
)

func load(file string, rep []string) gpu.Handle {
	raw, err := os.ReadFile("bench/gpurun/shaders/" + file)
	if err != nil {
		panic(err)
	}
	s := string(raw)
	r := strings.NewReplacer(rep...)
	return must(dev.ShaderCreate(r.Replace(s)))
}

func main() {
	nIter := flag.Int("n", 100, "dispatches per timed batch")
	reps := flag.Int("reps", 5, "timed batches per kernel")
	only := flag.String("only", "", "substring filter")
	out := flag.String("json", "", "write json results to file")
	flag.Parse()

	rand.Seed(1)
	pool = make([]byte, 64<<20)
	for i := 0; i < len(pool)/4; i++ {
		v := float32(rand.NormFloat64() * 0.5)
		b := math.Float32bits(v)
		pool[i*4], pool[i*4+1], pool[i*4+2], pool[i*4+3] = byte(b), byte(b>>8), byte(b>>16), byte(b>>24)
	}
	var err error
	dev, err = gpu.NewWGPU()
	if err != nil {
		panic(err)
	}
	defer dev.Close()
	fmt.Fprintf(os.Stderr, "adapter: %+v\n", dev.Info())

	// layout (mirrors newLayout)
	o := 0
	layout.wte = o
	o += V * D
	layout.wpe = o
	o += T * D
	var lwqkv, lwo, lwfc, lwproj int
	lwqkv, lwo, lwfc, lwproj = o, 0, 0, 0
	for l := 0; l < L; l++ {
		if l == 0 {
			lwqkv = o
		}
		o += D * 3 * D
		if l == 0 {
			lwo = o
		}
		o += D * D
		if l == 0 {
			lwfc = o
		}
		o += D * FF
		if l == 0 {
			lwproj = o
		}
		o += FF * D
	}
	layout.ndecay = o
	layout.ln1 = o
	layout.ln2 = o + 2*D
	o += L * 4 * D
	layout.lnf = o
	o += 2 * D
	layout.total = o
	layout.wqkv, layout.wo, layout.wfc, layout.wproj = lwqkv, lwo, lwfc, lwproj

	rep := []string{
		"__B__", strconv.Itoa(B), "__T__", strconv.Itoa(T), "__D__", strconv.Itoa(D),
		"__H__", strconv.Itoa(H), "__V__", strconv.Itoa(V), "__N__", strconv.Itoa(N),
		"__PN__", strconv.Itoa(layout.total), "__NDECAY__", strconv.Itoa(layout.ndecay),
		"__NROWS__", strconv.Itoa(BH * T), "__WTE__", strconv.Itoa(layout.wte), "__WPE__", strconv.Itoa(layout.wpe),
	}
	shMM := load("matmul.wgsl", rep)
	shEl := load("elem.wgsl", rep)
	shAt := load("attn.wgsl", rep)
	mk := func(sh gpu.Handle, e string) { pipes[e] = must(dev.PipelineCreate(sh, e)) }
	mk(shMM, "mm")
	for _, e := range []string{"emb_fwd", "emb_bwd_wte", "emb_bwd_wpe", "ln_fwd", "ln_bwd", "ln_gb_bwd", "ce", "loss_sum", "gn_partial", "gn_final", "adamw"} {
		mk(shEl, e)
	}
	mk(shAt, "sm_fwd")
	mk(shAt, "sm_bwd")

	// ---- buffer sets ----
	type set struct {
		act       [4]gpu.Handle // N*D  (a0..a3)
		ff        [2]gpu.Handle // N*FF
		qkv, dqkv gpu.Handle    // N*3D
		P, dS     gpu.Handle    // BH*T*T
		logit     gpu.Handle    // N*V
		stats     gpu.Handle    // 2N
		rowl      gpu.Handle
	}
	sets := make([]set, KSETS)
	for i := range sets {
		s := &sets[i]
		for j := range s.act {
			s.act[j] = buf(N * D)
		}
		for j := range s.ff {
			s.ff[j] = buf(N * FF)
		}
		s.qkv = buf(N * 3 * D)
		s.dqkv = buf(N * 3 * D)
		s.P = buf(BH * T * T)
		s.dS = buf(BH * T * T)
		s.logit = buf(N * V)
		s.stats = buf(2 * N)
		s.rowl = buf(N)
	}
	Pbuf := buf(layout.total)
	Gbuf := buf(layout.total)
	Mbuf := buf(layout.total)
	Vbuf := buf(layout.total)
	part := buf(256)
	scal := buf(4)
	hist := buf(2000)
	dummy := buf(4)
	// step buffer: header + tokens
	stBytes := make([]byte, (8+(B*(T+1)+3)/4)*4)
	for i := 32; i < len(stBytes); i++ {
		stBytes[i] = byte(rand.Intn(256))
	}
	lr := math.Float32bits(3e-4)
	stBytes[0], stBytes[1], stBytes[2], stBytes[3] = byte(lr), byte(lr>>8), byte(lr>>16), byte(lr>>24)
	b1 := math.Float32bits(1.0)
	b2 := math.Float32bits(1.0)
	for i := 0; i < 4; i++ {
		stBytes[4+i] = byte(b1 >> (8 * i))
		stBytes[8+i] = byte(b2 >> (8 * i))
	}
	stBytes[12] = 0
	st := must(dev.BufferCreate(uint64(len(stBytes)), gpu.UsageStorage))
	chk(dev.BufferWrite(st, 0, stBytes))
	// scal must be ~1 for adamw clip; write 1.0, norm
	one := make([]byte, 16)
	f1 := math.Float32bits(1.0)
	one[0], one[1], one[2], one[3] = byte(f1), byte(f1>>8), byte(f1>>16), byte(f1>>24)
	chk(dev.BufferWrite(scal, 0, one))

	var ks []*kern
	bind := func(a ...any) []gpu.Binding {
		var o []gpu.Binding
		for i := 0; i < len(a); i += 2 {
			o = append(o, gpu.Binding{Slot: uint32(a[i].(int)), Buffer: a[i+1].(gpu.Handle)})
		}
		return o
	}
	// generic matmul. pick maps set -> (A,B,C,R) handles.
	type abcr struct{ a, b, c, r gpu.Handle }
	mmk := func(name, group string, count int, pick func(s *set) abcr, M, Nn, K, aoff, asm, ask, boff, bsk, bsn, coff, cld, mode int, bt [6]int, causal, nb int, bytes float64, note string) {
		u := uniBuf(M, Nn, K, mode, aoff, asm, ask, boff, bsk, bsn, coff, cld, bt[0], bt[1], bt[2], bt[3], bt[4], bt[5], causal)
		k := &kern{name: name, group: group, count: count, flops: 2 * float64(M) * float64(Nn) * float64(K) * float64(nb), bytes: bytes, note: note}
		for i := range sets {
			p := pick(&sets[i])
			if p.r == 0 {
				p.r = dummy
			}
			k.sets = append(k.sets, disp{pipes["mm"], bind(0, p.a, 1, p.b, 2, p.c, 3, p.r, 4, u), uint32(Nn / 64), uint32(M / 64), uint32(nb)})
		}
		ks = append(ks, k)
	}
	elem := func(name, group string, count int, pipe string, x int, bytes float64, mkb func(s *set) []gpu.Binding) {
		k := &kern{name: name, group: group, count: count, bytes: bytes}
		for i := range sets {
			k.sets = append(k.sets, disp{pipes[pipe], mkb(&sets[i]), uint32(x), 1, 1})
		}
		ks = append(ks, k)
	}
	f4 := func(n int) float64 { return float64(n) * 4 }
	W := layout
	HTT := H * T * T
	hd := [6]int{T * D, 64, T * 3 * D, 64, HTT, T * T}
	_ = hd
	// ---- forward matmuls ----
	// weights read from Pbuf (shared; small); activations rotate.
	mmk("qkv [8192x256]x[256x768]", "mm_fwd", 6, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.qkv, 0} }, N, 3*D, D, 0, D, 1, W.wqkv, 3*D, 1, 0, 3*D, 0, [6]int{}, 0, 1, f4(N*D+D*3*D+N*3*D), "")
	mmk("wo [8192x256]x[256x256] +resid", "mm_fwd", 6, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.act[1], s.act[2]} }, N, D, D, 0, D, 1, W.wo, D, 1, 0, D, 2, [6]int{}, 0, 1, f4(3*N*D+D*D), "")
	mmk("fc+gelu [8192x256]x[256x1024]", "mm_fwd", 6, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.ff[0], s.ff[1]} }, N, FF, D, 0, D, 1, W.wfc, FF, 1, 0, FF, 3, [6]int{}, 0, 1, f4(N*D+D*FF+2*N*FF), "")
	mmk("fc plain (no gelu epilogue) [8192x256]x[256x1024]", "mm_extra", 0, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.ff[0], 0} }, N, FF, D, 0, D, 1, W.wfc, FF, 1, 0, FF, 0, [6]int{}, 0, 1, f4(N*D+D*FF+N*FF), "")
	mmk("proj [8192x1024]x[1024x256] +resid", "mm_fwd", 6, func(s *set) abcr { return abcr{s.ff[0], Pbuf, s.act[1], s.act[2]} }, N, D, FF, 0, FF, 1, W.wproj, D, 1, 0, D, 2, [6]int{}, 0, 1, f4(N*FF+FF*D+2*N*D), "")
	mmk("head [8192x256]x[256x256v] (wte^T)", "mm_fwd", 1, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.logit, 0} }, N, V, D, 0, D, 1, W.wte, 1, D, 0, V, 0, [6]int{}, 0, 1, f4(N*D+V*D+N*V), "")
	// ---- attention fwd ----
	mmk("attn_S QK^T [128 x 256x256x64] causal-tiles", "attn_fwd", 6, func(s *set) abcr { return abcr{s.qkv, s.qkv, s.P, 0} }, T, T, 64, 0, 3*D, 1, D, 1, 3*D, 0, T, 5, [6]int{T * 3 * D, 64, T * 3 * D, 64, HTT, T * T}, 1, BH, f4(2*N*D+BH*T*T)/2, "flops nominal (full); causal skips ~44% of tiles")
	elem("sm_fwd [32768 rows x256]", "attn_fwd", 6, "sm_fwd", BH*T, f4(2*BH*T*T), func(s *set) []gpu.Binding { return bind(0, s.P) })
	mmk("attn_PV [128 x 256x64x256]", "attn_fwd", 6, func(s *set) abcr { return abcr{s.P, s.qkv, s.act[0], 0} }, T, 64, T, 0, T, 1, 2*D, 3*D, 1, 0, D, 0, [6]int{HTT, T * T, T * 3 * D, 64, T * D, 64}, 2, BH, f4(BH*T*T+N*D+N*D)/2, "")
	// ---- elementwise fwd ----
	elem("emb_fwd", "elem_fwd", 1, "emb_fwd", N, f4(N*D), func(s *set) []gpu.Binding { return bind(0, st, 1, Pbuf, 2, s.act[0]) })
	uln := uniBuf(W.ln1)
	elem("ln_fwd [8192x256]", "ln_fwd", 13, "ln_fwd", N, f4(2*N*D), func(s *set) []gpu.Binding {
		return bind(1, s.act[0], 2, Pbuf, 3, s.act[1], 4, s.stats, 5, uln)
	})
	elem("ce fwd+bwd fused [8192x256]", "ce", 1, "ce", N, f4(2*N*V), func(s *set) []gpu.Binding { return bind(0, st, 1, s.logit, 2, s.rowl) })
	elem("loss_sum", "ce", 1, "loss_sum", 1, f4(N), func(s *set) []gpu.Binding { return bind(0, st, 1, s.rowl, 2, hist) })
	// ---- backward matmuls ----
	mmk("dxf [8192x256v]x[256v x256]", "mm_bwd", 1, func(s *set) abcr { return abcr{s.logit, Pbuf, s.act[0], 0} }, N, D, V, 0, V, 1, W.wte, D, 1, 0, D, 0, [6]int{}, 0, 1, f4(N*V+V*D+N*D), "")
	mmk("dwte_head [256x8192]x[8192x256]", "mm_bwd", 1, func(s *set) abcr { return abcr{s.logit, s.act[0], Gbuf, 0} }, V, D, N, 0, 1, V, 0, D, 1, W.wte, D, 0, [6]int{}, 0, 1, f4(N*V+N*D+V*D), "")
	mmk("dh+gelu' [8192x256]x[256x1024]^T", "mm_bwd", 6, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.ff[0], s.ff[1]} }, N, FF, D, 0, D, 1, W.wproj, 1, D, 0, FF, 4, [6]int{}, 0, 1, f4(N*D+D*FF+2*N*FF), "")
	mmk("dh plain (no gelu' epilogue)", "mm_extra", 0, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.ff[0], 0} }, N, FF, D, 0, D, 1, W.wproj, 1, D, 0, FF, 0, [6]int{}, 0, 1, f4(N*D+D*FF+N*FF), "")
	mmk("dWproj [1024x8192]x[8192x256]", "mm_bwd", 6, func(s *set) abcr { return abcr{s.ff[0], s.act[0], Gbuf, 0} }, FF, D, N, 0, 1, FF, 0, D, 1, W.wproj, D, 0, [6]int{}, 0, 1, f4(N*FF+N*D+FF*D), "")
	mmk("dc [8192x1024]x[1024x256]^T", "mm_bwd", 6, func(s *set) abcr { return abcr{s.ff[0], Pbuf, s.act[0], 0} }, N, D, FF, 0, FF, 1, W.wfc, 1, FF, 0, D, 0, [6]int{}, 0, 1, f4(N*FF+FF*D+N*D), "")
	mmk("dWfc [256x8192]x[8192x1024]", "mm_bwd", 6, func(s *set) abcr { return abcr{s.act[0], s.ff[0], Gbuf, 0} }, D, FF, N, 0, 1, D, 0, FF, 1, W.wfc, FF, 0, [6]int{}, 0, 1, f4(N*D+N*FF+FF*D), "")
	mmk("datt (dWo-in) [8192x256]x[256x256]^T", "mm_bwd", 6, func(s *set) abcr { return abcr{s.act[0], Pbuf, s.act[1], 0} }, N, D, D, 0, D, 1, W.wo, 1, D, 0, D, 0, [6]int{}, 0, 1, f4(3*N*D), "")
	mmk("dWo [256x8192]x[8192x256]", "mm_bwd", 6, func(s *set) abcr { return abcr{s.act[0], s.act[1], Gbuf, 0} }, D, D, N, 0, 1, D, 0, D, 1, W.wo, D, 0, [6]int{}, 0, 1, f4(2*N*D), "")
	mmk("da [8192x768]x[768x256]^T", "mm_bwd", 6, func(s *set) abcr { return abcr{s.qkv, Pbuf, s.act[0], 0} }, N, D, 3*D, 0, 3*D, 1, W.wqkv, 1, 3*D, 0, D, 0, [6]int{}, 0, 1, f4(N*3*D+N*D), "")
	mmk("dWqkv [256x8192]x[8192x768]", "mm_bwd", 6, func(s *set) abcr { return abcr{s.act[0], s.qkv, Gbuf, 0} }, D, 3*D, N, 0, 1, D, 0, 3*D, 1, W.wqkv, 3*D, 0, [6]int{}, 0, 1, f4(N*D+N*3*D), "")
	// ---- attention bwd ----
	mmk("attn_dP dO V^T [128 x 256x256x64] causal-tiles", "attn_bwd", 6, func(s *set) abcr { return abcr{s.act[0], s.qkv, s.dS, 0} }, T, T, 64, 0, D, 1, 2*D, 1, 3*D, 0, T, 0, hd, 1, BH, f4(2*N*D+BH*T*T)/2, "")
	elem("sm_bwd [32768 rows x256]", "attn_bwd", 6, "sm_bwd", BH*T, f4(3*BH*T*T), func(s *set) []gpu.Binding { return bind(1, s.P, 2, s.dS) })
	mmk("attn_dV P^T dO [128 x 256x64x256]", "attn_bwd", 6, func(s *set) abcr { return abcr{s.P, s.act[0], s.qkv, 0} }, T, 64, T, 0, 1, T, 0, D, 1, 2*D, 3*D, 0, [6]int{HTT, T * T, T * D, 64, T * 3 * D, 64}, 3, BH, f4(BH*T*T+2*N*D)/2, "")
	mmk("attn_dQ dS K [128 x 256x64x256]", "attn_bwd", 6, func(s *set) abcr { return abcr{s.dS, s.qkv, s.dqkv, 0} }, T, 64, T, 0, T, 1, D, 3*D, 1, 0, 3*D, 0, [6]int{HTT, T * T, T * 3 * D, 64, T * 3 * D, 64}, 2, BH, f4(BH*T*T+2*N*D)/2, "")
	mmk("attn_dK dS^T Q [128 x 256x64x256]", "attn_bwd", 6, func(s *set) abcr { return abcr{s.dS, s.qkv, s.dqkv, 0} }, T, 64, T, 0, 1, T, 0, 3*D, 1, D, 3*D, 0, [6]int{HTT, T * T, T * 3 * D, 64, T * 3 * D, 64}, 3, BH, f4(BH*T*T+2*N*D)/2, "")
	// ---- LN bwd, emb bwd, opt ----
	ulb := uniBuf(W.ln1, 1)
	elem("ln_bwd [8192x256]", "ln_bwd", 13, "ln_bwd", N, f4(4*N*D), func(s *set) []gpu.Binding {
		return bind(1, s.act[0], 2, s.act[1], 3, Pbuf, 4, s.stats, 5, s.act[2], 6, s.act[3], 7, ulb)
	})
	ulg := uniBuf(W.ln1)
	elem("ln_gb_bwd (gamma/beta grads, 16 WGs)", "ln_bwd", 13, "ln_gb_bwd", D/16, f4(2*N*D), func(s *set) []gpu.Binding {
		return bind(1, s.act[0], 2, s.act[1], 3, s.stats, 4, Gbuf, 5, ulg)
	})
	elem("emb_bwd_wte (256 WGs scan 8192 tok)", "elem_bwd", 1, "emb_bwd_wte", V, f4(N*D), func(s *set) []gpu.Binding { return bind(0, st, 1, s.act[0], 2, Gbuf) })
	elem("emb_bwd_wpe", "elem_bwd", 1, "emb_bwd_wpe", T, f4(N*D), func(s *set) []gpu.Binding { return bind(1, s.act[0], 2, Gbuf) })
	elem("gn_partial (grad norm, 4.86M)", "opt", 1, "gn_partial", 256, f4(layout.total), func(s *set) []gpu.Binding { return bind(1, Gbuf, 2, part) })
	elem("gn_final", "opt", 1, "gn_final", 1, 1, func(s *set) []gpu.Binding { return bind(1, part, 2, scal) })
	elem("adamw (4.86M params)", "opt", 1, "adamw", (layout.total+255)/256, f4(7*layout.total), func(s *set) []gpu.Binding {
		return bind(0, st, 1, Pbuf, 2, Gbuf, 3, Mbuf, 4, Vbuf, 5, scal)
	})
	// ---- ceiling / reference ----
	{
		const S = 4096
		a, b, c := buf(S*S), buf(S*S), buf(S*S)
		u := uniBuf(S, S, S, 0, 0, S, 1, 0, S, 1, 0, S, 0, 0, 0, 0, 0, 0, 0)
		ks = append(ks, &kern{name: "REF our mm 4096^3 (NN)", group: "ref", count: 0, flops: 2 * S * S * S, bytes: f4(3 * S * S),
			sets: []disp{{pipes["mm"], bind(0, a, 1, b, 2, c, 3, dummy, 4, u), S / 64, S / 64, 1}}})
	}
	{
		// empty dispatch: host/encode floor
		u := uniBuf(64, 64, 16, 0, 0, 16, 1, 0, 64, 1, 0, 64, 0, 0, 0, 0, 0, 0, 0)
		ks = append(ks, &kern{name: "REF mm 64x64x16 single WG (dispatch floor)", group: "ref", count: 0,
			sets: []disp{{pipes["mm"], bind(0, dummy, 1, dummy, 2, buf(4096), 3, buf(4096), 4, u), 1, 1, 1}}})
	}

	type res struct {
		Name, Group  string
		Count        int
		MsMed, MsMin float64
		MsMax        float64
		Reps         []float64
		TFLOPS, GBps float64
		StepMs       float64
		Flops, Bytes float64
		Note         string
	}
	var results []res
	run := func(k *kern, n int) float64 {
		chk(dev.Sync())
		t0 := time.Now()
		for i := 0; i < n; i++ {
			d := k.sets[i%len(k.sets)]
			chk(dev.Dispatch(d.pipe, d.binds, d.x, d.y, d.z))
		}
		chk(dev.Sync())
		return time.Since(t0).Seconds() * 1000 / float64(n)
	}
	for _, k := range ks {
		if *only != "" && !strings.Contains(k.name, *only) {
			continue
		}
		n := *nIter
		if strings.HasPrefix(k.name, "REF our mm") {
			n = 10
		}
		run(k, 6) // warmup
		var rs []float64
		for r := 0; r < *reps; r++ {
			rs = append(rs, run(k, n))
		}
		sorted := append([]float64{}, rs...)
		sort.Float64s(sorted)
		med := sorted[len(sorted)/2]
		r := res{Name: k.name, Group: k.group, Count: k.count, MsMed: med, MsMin: sorted[0], MsMax: sorted[len(sorted)-1], Reps: rs,
			TFLOPS: k.flops / med / 1e9, GBps: k.bytes / med / 1e6, StepMs: med * float64(k.count), Flops: k.flops, Bytes: k.bytes, Note: k.note}
		results = append(results, r)
		fmt.Printf("%-52s n=%-3d med %8.4f ms (min %8.4f max %8.4f)  %6.2f TFLOP/s %7.1f GB/s  x%-2d = %7.2f ms/step\n",
			k.name, n, med, sorted[0], sorted[len(sorted)-1], r.TFLOPS, r.GBps, k.count, r.StepMs)
	}
	tot := 0.0
	for _, r := range results {
		tot += r.StepMs
	}
	fmt.Printf("SUM per-step (isolated, nominal counts): %.1f ms\n", tot)
	if *out != "" {
		bs, _ := json.MarshalIndent(results, "", " ")
		os.WriteFile(*out, bs, 0644)
	}
}
