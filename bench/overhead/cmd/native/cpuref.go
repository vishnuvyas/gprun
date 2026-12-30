package main

import "math"

// cpuLoss is a float64 forward-only reference of the model (mean cross-entropy over B*T positions).
// It is used for finite-difference checking of the GPU gradients.
func cpuLoss(c Cfg, lo *Layout, P []float32, tok []byte) float64 {
	B, T, D, H, V, FF := c.B, c.T, c.D, c.H, c.V, c.FF
	N := B * T
	p := func(off, n int) []float64 {
		o := make([]float64, n)
		for i := range o {
			o[i] = float64(P[off+i])
		}
		return o
	}
	x := make([]float64, N*D)
	wte, wpe := p(lo.wte, V*D), p(lo.wpe, T*D)
	for n := 0; n < N; n++ {
		b, t := n/T, n%T
		id := int(tok[b*(T+1)+t])
		for d := 0; d < D; d++ {
			x[n*D+d] = wte[id*D+d] + wpe[t*D+d]
		}
	}
	ln := func(in []float64, off int) []float64 {
		g, bt := p(off, D), p(off+D, D)
		out := make([]float64, len(in))
		for n := 0; n < N; n++ {
			var mean, vr float64
			for d := 0; d < D; d++ {
				mean += in[n*D+d]
			}
			mean /= float64(D)
			for d := 0; d < D; d++ {
				e := in[n*D+d] - mean
				vr += e * e
			}
			vr /= float64(D)
			rs := 1 / math.Sqrt(vr+1e-5)
			for d := 0; d < D; d++ {
				out[n*D+d] = (in[n*D+d]-mean)*rs*g[d] + bt[d]
			}
		}
		return out
	}
	matmul := func(a []float64, w []float64, M, K, Nn int) []float64 {
		out := make([]float64, M*Nn)
		for i := 0; i < M; i++ {
			for k := 0; k < K; k++ {
				av := a[i*K+k]
				for j := 0; j < Nn; j++ {
					out[i*Nn+j] += av * w[k*Nn+j]
				}
			}
		}
		return out
	}
	for l := 0; l < c.L; l++ {
		w := lo.lay[l]
		a := ln(x, w.ln1)
		qkv := matmul(a, p(w.wqkv, D*3*D), N, D, 3*D)
		att := make([]float64, N*D)
		for b := 0; b < B; b++ {
			for h := 0; h < H; h++ {
				for i := 0; i < T; i++ {
					sc := make([]float64, i+1)
					mx := math.Inf(-1)
					for j := 0; j <= i; j++ {
						var s float64
						for d := 0; d < 64; d++ {
							s += qkv[(b*T+i)*3*D+h*64+d] * qkv[(b*T+j)*3*D+D+h*64+d]
						}
						sc[j] = s * 0.125
						mx = math.Max(mx, sc[j])
					}
					var sum float64
					for j := range sc {
						sc[j] = math.Exp(sc[j] - mx)
						sum += sc[j]
					}
					for j := 0; j <= i; j++ {
						pr := sc[j] / sum
						for d := 0; d < 64; d++ {
							att[(b*T+i)*D+h*64+d] += pr * qkv[(b*T+j)*3*D+2*D+h*64+d]
						}
					}
				}
			}
		}
		o := matmul(att, p(w.wo, D*D), N, D, D)
		for i := range x {
			x[i] += o[i]
		}
		cc := ln(x, w.ln2)
		hh := matmul(cc, p(w.wfc, D*FF), N, D, FF)
		for i, v := range hh {
			u := 0.7978845608028654 * (v + 0.044715*v*v*v)
			hh[i] = 0.5 * v * (1 + math.Tanh(u))
		}
		o = matmul(hh, p(w.wproj, FF*D), N, FF, D)
		for i := range x {
			x[i] += o[i]
		}
	}
	xf := ln(x, lo.lnf)
	var loss float64
	for n := 0; n < N; n++ {
		b, t := n/T, n%T
		tgt := int(tok[b*(T+1)+t+1])
		lg := make([]float64, V)
		mx := math.Inf(-1)
		for v := 0; v < V; v++ {
			var s float64
			for d := 0; d < D; d++ {
				s += xf[n*D+d] * wte[v*D+d]
			}
			lg[v] = s
			mx = math.Max(mx, s)
		}
		var sum float64
		for _, v := range lg {
			sum += math.Exp(v - mx)
		}
		loss += mx + math.Log(sum) - lg[tgt]
	}
	return loss / float64(N)
}
