"""Isolated MLX op timings at the GPT-step shapes (B=32,T=256,D=256,H=4,FF=1024,V=256, fp32).
Each op: n independent evaluations (rotating over KS input sets) materialised by ONE mx.eval; per-op ms = wall/n.
Usage: .venv/bin/python bench/kernels/mlx_ops.py [--n 40] [--reps 5] [--json out.json]
"""
import argparse, json, time, statistics
import mlx.core as mx
import mlx.nn as nn
import numpy as np

ap = argparse.ArgumentParser()
ap.add_argument("--n", type=int, default=40)
ap.add_argument("--reps", type=int, default=5)
ap.add_argument("--json", default=None)
ap.add_argument("--only", default="")
o = ap.parse_args()

B, T, D, H, FF, V, L = 32, 256, 256, 4, 1024, 256, 6
N = B * T
HD = D // H
KS = 3
mx.random.seed(0)


def r(*s):
    return mx.random.normal(s) * 0.5


def sets(make):
    ss = [make() for _ in range(KS)]
    mx.eval([x for s in ss for x in (s if isinstance(s, (list, tuple)) else [s])])
    return ss


res = {}


def bench(key, make, f, flops=0.0, nbytes=0.0, n=None, desc=""):
    if o.only and o.only not in key:
        return
    n = n or o.n
    ss = sets(make)
    def call(s):
        return f(*s) if isinstance(s, (list, tuple)) else f(s)
    def batch(k):
        outs = [call(ss[i % KS]) for i in range(k)]
        t = time.perf_counter()
        mx.eval(outs)
        return (time.perf_counter() - t) * 1000 / k
    batch(6)
    rs = [batch(n) for _ in range(o.reps)]
    med = statistics.median(rs)
    res[key] = dict(ms=med, min=min(rs), max=max(rs), tflops=flops / med / 1e9 if flops else 0, gbps=nbytes / med / 1e6 if nbytes else 0, desc=desc)
    print(f"{key:34s} med {med:8.4f} ms (min {min(rs):8.4f} max {max(rs):8.4f}) {res[key]['tflops']:6.2f} TFLOP/s {res[key]['gbps']:7.1f} GB/s  {desc}", flush=True)


def mmflops(M, Nn, K):
    return 2.0 * M * Nn * K


# ---------- ceiling / reference ----------
bench("REF mm 4096^3 NN", lambda: (r(4096, 4096), r(4096, 4096)), lambda a, b: a @ b, mmflops(4096, 4096, 4096), n=10)
bench("REF mm 8192x1024x1024 NN", lambda: (r(8192, 1024), r(1024, 1024)), lambda a, b: a @ b, mmflops(8192, 1024, 1024), n=20)
bench("REF eltwise add 64M f32 (BW)", lambda: (r(64 << 20), r(64 << 20)), lambda a, b: a + b, 0, 3 * 4 * (64 << 20), n=10)
bench("REF tiny eltwise add 256 (floor)", lambda: (r(256), r(256)), lambda a, b: a + b, n=100)

# ---------- matmuls: stock nn.Linear layout (W stored (out,in)) and NN layout (W stored (in,out)) ----------
# (key, in_features, out_features)
lin = [("qkv", D, 3 * D), ("wo", D, D), ("fc", D, FF), ("proj", FF, D), ("head", D, V)]
for name, i, oo in lin:
    fl = mmflops(N, oo, i)
    bench(f"{name} fwd stock x@W.T", lambda i=i, oo=oo: (r(N, i), r(oo, i)), lambda x, w: x @ w.T, fl, desc=f"[{N}x{i}]x[{i}x{oo}]")
    bench(f"{name} fwd NN x@W", lambda i=i, oo=oo: (r(N, i), r(i, oo)), lambda x, w: x @ w, fl)
    bench(f"{name} dX stock g@W", lambda i=i, oo=oo: (r(N, oo), r(oo, i)), lambda g, w: g @ w, fl, desc=f"[{N}x{oo}]x[{oo}x{i}]")
    bench(f"{name} dX NN g@W.T", lambda i=i, oo=oo: (r(N, oo), r(i, oo)), lambda g, w: g @ w.T, fl)
    bench(f"{name} dW stock g.T@x", lambda i=i, oo=oo: (r(N, oo), r(N, i)), lambda g, x: g.T @ x, fl, desc=f"[{oo}x{N}]x[{N}x{i}]")
    bench(f"{name} dW NN x.T@g", lambda i=i, oo=oo: (r(N, i), r(N, oo)), lambda x, g: x.T @ g, fl)

# ---------- attention (per layer) ----------
mkqkv = lambda: (r(B, H, T, HD), r(B, H, T, HD), r(B, H, T, HD))
sdpa = lambda q, k, v: mx.fast.scaled_dot_product_attention(q, k, v, scale=HD ** -0.5, mask="causal")
afl = 2 * 2.0 * B * H * T * T * HD  # QK^T + PV (nominal, full)
bench("attn fwd sdpa", mkqkv, sdpa, afl, desc="mx.fast.sdpa causal [32,4,256,64]")
mkqkvc = lambda: (r(B, H, T, HD), r(B, H, T, HD), r(B, H, T, HD), r(B, H, T, HD))
def sdpa_fb(q, k, v, ct):
    out, g = mx.vjp(sdpa, [q, k, v], [ct])
    return out + g
bench("attn fwd+bwd sdpa", mkqkvc, sdpa_fb, afl * 3.5, desc="vjp wrt q,k,v (sdpa bwd = unfused fallback)")
def blk_layout(qkv):  # as in tuned_stock Block: split, reshape/transpose, sdpa, transpose back
    q, k, v = mx.split(qkv, 3, axis=-1)
    q, k, v = (a.reshape(B, T, H, HD).transpose(0, 2, 1, 3) for a in (q, k, v))
    return sdpa(q, k, v).transpose(0, 2, 1, 3).reshape(B, T, D)
bench("attn fwd incl layout ops", lambda: r(B, T, 3 * D), blk_layout, afl, desc="split/transpose + sdpa + transpose back")
def blk_layout_fb(qkv, ct):
    out, g = mx.vjp(blk_layout, [qkv], [ct])
    return out + g
bench("attn fwd+bwd incl layout ops", lambda: (r(B, T, 3 * D), r(B, T, D)), blk_layout_fb, afl * 3.5)

# ---------- layernorm ----------
ln = lambda x, w, b: mx.fast.layer_norm(x, w, b, 1e-5)
bench("ln fwd fast", lambda: (r(N, D), r(D), r(D)), ln, 0, 2 * 4 * N * D)
def ln_fb(x, w, b, ct):
    out, g = mx.vjp(ln, [x, w, b], [ct])
    return [out] + g
bench("ln fwd+bwd fast", lambda: (r(N, D), r(D), r(D), r(N, D)), ln_fb, 0, 6 * 4 * N * D)
def nnln_fb(x, w, b, ct):
    m = nn.LayerNorm(D)
    def f(x, w, b):
        mu = mx.mean(x, -1, keepdims=True); var = mx.var(x, -1, keepdims=True)
        return (x - mu) * mx.rsqrt(var + 1e-5) * w + b
    out, g = mx.vjp(f, [x, w, b], [ct])
    return [out] + g

# ---------- GELU (ours fuses into matmul epilogue) ----------
C = float(np.sqrt(2 / np.pi))
@mx.compile
def _gf(x):  # tuned_stock runs the whole step under mx.compile, so the fwd elementwise chain is fused
    return 0.5 * x * (1 + mx.tanh(C * (x + 0.044715 * x * x * x)))
@mx.custom_function
def gelu_custom(x):
    return _gf(x)
@mx.compile
def _gb(x, g):
    x2 = x * x
    th = mx.tanh(C * (x + 0.044715 * x2 * x))
    return g * (0.5 * (1 + th) + 0.5 * x * (1 - th * th) * C * (1 + 3 * 0.044715 * x2))
@gelu_custom.vjp
def _gv(primals, cot, out):
    x = primals[0] if isinstance(primals, (tuple, list)) else primals
    g = cot[0] if isinstance(cot, (tuple, list)) else cot
    return _gb(x, g)
bench("gelu fwd custom [N,1024]", lambda: r(N, FF), gelu_custom, 0, 2 * 4 * N * FF)
bench("gelu bwd compiled [N,1024]", lambda: (r(N, FF), r(N, FF)), _gb, 0, 3 * 4 * N * FF, desc="custom fused bwd (mx.vjp through custom_function outside a compiled step is 21 ms/unfused; not used)")
bench("residual add [N,256]", lambda: (r(N, D), r(N, D)), lambda a, b: a + b, 0, 3 * 4 * N * D)

# ---------- cross-entropy (tuned_stock default = nn.losses.cross_entropy, mean) ----------
def ce_fb(lg, y):
    f = lambda l: nn.losses.cross_entropy(l, y, reduction="mean")
    return mx.value_and_grad(f)(lg)
mkce = lambda: (r(N, V), mx.random.randint(0, V, (N,)))
bench("ce fwd+bwd nn.losses", mkce, ce_fb, 0, 2 * 4 * N * V)
def ce_fb2(lg, y):
    f = lambda l: mx.mean(mx.logsumexp(l, axis=-1) - mx.take_along_axis(l, y[..., None], axis=-1).squeeze(-1))
    return mx.value_and_grad(f)(lg)
bench("ce fwd+bwd logsumexp-fused", mkce, ce_fb2, 0, 2 * 4 * N * V)

# ---------- embedding ----------
mkemb = lambda: (r(V, D), r(T, D), mx.random.randint(0, V, (B, T)))
bench("emb fwd gather+wpe", mkemb, lambda wte, wpe, idx: wte[idx] + wpe[:T], 0, 4 * N * D)
def emb_fb(wte, wpe, idx, ct):
    out, g = mx.vjp(lambda a, b: a[idx] + b[:T], [wte, wpe], [ct])
    return [out] + g
bench("emb fwd+bwd", lambda: (r(V, D), r(T, D), mx.random.randint(0, V, (B, T)), r(B, T, D)), emb_fb)

# ---------- optimizer: grad-norm + clip + AdamW over the real param tree (compiled, as inside tuned_stock's step) ----------
shapes = [(V, D), (T, D)]
for _ in range(L):
    shapes += [(3 * D, D), (D, D), (FF, D), (D, FF), (D,), (D,), (D,), (D,)]
shapes += [(D,), (D,)]
nparams = sum(int(np.prod(s)) for s in shapes)
B1, B2, EPS, WD, LR = 0.9, 0.95, 1e-8, 0.1, 3e-4
def make_opt():
    P = [r(*s) * 0.1 for s in shapes]; G = [r(*s) for s in shapes]
    M = [mx.zeros(s) for s in shapes]; Vv = [mx.zeros(s) for s in shapes]
    return (P, G, M, Vv)
def opt_tree(P, G, M, Vv):
    gn = mx.sqrt(sum(mx.sum(mx.square(g)) for g in G))
    scale = mx.minimum(1.0, 1.0 / (gn + 1e-6))
    G = [g * scale for g in G]
    nm = [B1 * m + (1 - B1) * g for m, g in zip(M, G)]
    nv = [B2 * v + (1 - B2) * g * g for v, g in zip(Vv, G)]
    np_ = [(p * (1 - LR * WD) if p.ndim >= 2 else p) - LR * (m / (1 - B1)) / (mx.sqrt(v / (1 - B2)) + EPS) for p, m, v in zip(P, nm, nv)]
    return np_ + nm + nv
opt_c = mx.compile(opt_tree)
bench("adamw+clip tree compiled", make_opt, lambda P, G, M, Vv: opt_c(P, G, M, Vv), 0, 7 * 4 * nparams, n=20, desc=f"{nparams} params, {len(shapes)} tensors")
bench("adamw+clip tree uncompiled", make_opt, lambda P, G, M, Vv: opt_tree(P, G, M, Vv), 0, 7 * 4 * nparams, n=20)
def make_flat():
    return tuple(r(nparams) for _ in range(4))
def opt_flat(p, g, m, v):
    gn = mx.sqrt(mx.sum(g * g)); g = g * mx.minimum(1.0, 1.0 / (gn + 1e-6))
    nm = B1 * m + (1 - B1) * g; nv = B2 * v + (1 - B2) * g * g
    return [p * (1 - LR * WD) - LR * (nm / (1 - B1)) / (mx.sqrt(nv / (1 - B2)) + EPS), nm, nv]
opt_fc = mx.compile(opt_flat)
bench("adamw+clip flat compiled", make_flat, lambda p, g, m, v: opt_fc(p, g, m, v), 0, 7 * 4 * nparams, n=20, desc="single 4.86M vector, best case")

if o.json:
    json.dump(res, open(o.json, "w"), indent=1)
