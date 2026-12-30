"""Advanced MLX variants. See RESULTS.md. Usage: python train.py --variant NAME [--steps N]"""
import time
T0 = time.perf_counter()
import argparse, json, sys
import numpy as np
import mlx.core as mx
from mlx.utils import tree_map, tree_flatten
import gpt
from gpt import *

ap = argparse.ArgumentParser()
ap.add_argument("--dtype", default="fp32", choices=["fp32", "bf16", "fp16"])
ap.add_argument("--kernels", default="", help="comma list: ce,gelu,ln,adam")
ap.add_argument("--async", dest="asyn", action="store_true", help="overlap host batch prep with GPU (async_eval)")
ap.add_argument("--steps", type=int, default=1000)
ap.add_argument("--data", default="../../data")
ap.add_argument("--seed", type=int, default=0)
ap.add_argument("--no-compile", action="store_true")
ap.add_argument("--profile", action="store_true")
ap.add_argument("--out", default=None)
ap.add_argument("--loss-scale", type=float, default=1024.0, help="fp16 static/initial loss scale (dynamic)")
a = ap.parse_args()
kern = set(filter(None, a.kernels.split(",")))
cdt = dict(fp32=mx.float32, bf16=mx.bfloat16, fp16=mx.float16)[a.dtype]

train = np.memmap(f"{a.data}/train.u8", dtype=np.uint8, mode="r")
val = np.memmap(f"{a.data}/val.u8", dtype=np.uint8, mode="r")
ar = np.arange(T + 1)
def batch(data, rng):
    i = rng.integers(0, len(data) - T - 1, size=B)
    w = data[i[:, None] + ar].astype(np.int32)
    return mx.array(w[:, :-1]), mx.array(w[:, 1:])

add_ln_fn = gelu_fn = ce_fn = None
if kern:
    import kernels
    if "ln" in kern: add_ln_fn = kernels.fused_add_ln
    if "gelu" in kern: gelu_fn = kernels.fused_gelu
    ce_fn = kernels.fused_ce if "ce" in kern else None
ce = ce_fn or ce_stock

params = init_params(a.seed)
nparams = sum(p.size for _, p in tree_flatten(params))
m = tree_map(mx.zeros_like, params); v = tree_map(mx.zeros_like, params)
state = {"p": params, "m": m, "v": v, "t": mx.array(0.0), "ls": mx.array(a.loss_scale), "good": mx.array(0)}
fp16 = a.dtype == "fp16"

def loss_fn(p, x, y):
    return ce(forward(p, x, cdt, add_ln_fn, gelu_fn), y)

def loss_scaled(p, x, y, ls):
    return loss_fn(p, x, y) * ls

def apply_update(p, g, st):
    if "adam" in kern:
        return kernels.fused_adamw(p, g, st["m"], st["v"], st["t"])
    return adamw_update(p, g, st["m"], st["v"], st["t"])

def step_fn(x, y):
    st = state
    if fp16:
        ls = st["ls"]
        loss_s, g = mx.value_and_grad(loss_scaled)(st["p"], x, y, ls)
        loss = loss_s / ls
        g = tree_map(lambda t: t / ls, g)
        finite = mx.all(mx.array([mx.all(mx.isfinite(t)) for _, t in tree_flatten(g)]))
        g = tree_map(lambda t: mx.where(finite, t, 0.0), g)
        np_, nm, nv, nt, gn = apply_update(st["p"], g, st)
        sel = lambda new, old: tree_map(lambda n_, o_: mx.where(finite, n_, o_), new, old)
        st["p"], st["m"], st["v"], st["t"] = sel(np_, st["p"]), sel(nm, st["m"]), sel(nv, st["v"]), mx.where(finite, nt, st["t"])
        good = mx.where(finite, st["good"] + 1, 0)
        grow = good >= 200
        st["ls"] = mx.where(finite, mx.where(grow, ls * 2, ls), ls * 0.5)
        st["good"] = mx.where(grow, 0, good)
        return loss
    loss, g = mx.value_and_grad(loss_fn)(st["p"], x, y)
    st["p"], st["m"], st["v"], st["t"], _ = apply_update(st["p"], g, st)
    return loss

cs = [state]
step = step_fn if a.no_compile else mx.compile(step_fn, inputs=cs, outputs=cs)
ev = lambda x, y: loss_fn(state["p"], x, y)
evc = ev if a.no_compile else mx.compile(ev, inputs=cs)

vrng = np.random.default_rng(1234)
vb = [batch(val, vrng) for _ in range(20)]
def val_loss():
    return float(mx.mean(mx.stack([evc(x, y) for x, y in vb])).item())

def run_profile():
    x, y = batch(train, np.random.default_rng(0))
    def tm(name, f, n=30):
        for _ in range(5): mx.eval(f())
        t = time.perf_counter()
        for _ in range(n): mx.eval(f())
        print(f"{name:40s} {(time.perf_counter()-t)/n*1000:8.2f} ms", flush=True)
    p = state["p"]
    fwd = mx.compile(lambda p, x, y: loss_fn(p, x, y))
    tm("forward only (compiled)", lambda: fwd(p, x, y))
    fb = mx.compile(lambda p, x, y: mx.value_and_grad(loss_fn)(p, x, y))
    tm("fwd+bwd (compiled)", lambda: fb(p, x, y))
    tm("fwd+bwd+update full step", lambda: (step(x, y), state["p"], state["m"], state["v"]))
    _, g = fb(p, x, y); mx.eval(g)
    upd = mx.compile(lambda p, g, m, v, t: adamw_update(p, g, m, v, t))
    tm("clip+AdamW only", lambda: upd(p, g, state["m"], state["v"], state["t"]))
    # host side
    rng = np.random.default_rng(0)
    t = time.perf_counter()
    for _ in range(200): batch(train, rng)
    print(f"{'host batch sample+upload':40s} {(time.perf_counter()-t)/200*1000:8.2f} ms")
    # matmul-only roofline-ish: fwd flops
    flops = 6 * 4.86e6 * B * T + 12 * N_LAYER * B * T * T * D / 1  # rough
    print(f"approx train flops/step {flops/1e9:.0f} GFLOP")
    mm = lambda dt: (lambda a_, b_: a_ @ b_)
    for dt in (mx.float32, mx.float16, mx.bfloat16):
        A = mx.random.normal((8192, 256)).astype(dt); W = mx.random.normal((256, 1024)).astype(dt)
        f = mx.compile(lambda A, W: A @ W)
        t = time.perf_counter()
        for _ in range(50): mx.eval(f(A, W))
        dtm = (time.perf_counter() - t) / 50
        print(f"matmul 8192x256x1024 {str(dt):16s} {dtm*1000:6.3f} ms  {2*8192*256*1024/dtm/1e12:.2f} TFLOPs")

if a.profile:
    run_profile(); sys.exit()

rng = np.random.default_rng(a.seed)
log = {"val": {}, "train": {}}
mx.reset_peak_memory()
print(f"mlx {mx.__version__} dtype={a.dtype} kernels={sorted(kern)} async={a.asyn} params={nparams/1e6:.2f}M", flush=True)
log["val"][0] = val_loss(); print(f"step 0 val {log['val'][0]:.4f}", flush=True)
times, startup = [], None
nxt = batch(train, rng)
for i in range(a.steps):
    x, y = nxt
    t0 = time.perf_counter()
    loss = step(x, y)
    if a.asyn:
        mx.async_eval(loss, state)
        nxt = batch(train, rng)
        mx.eval(loss, state)
    else:
        mx.eval(loss, state)
        nxt = batch(train, rng)
    dt = time.perf_counter() - t0
    if i == 0: startup = time.perf_counter() - T0
    times.append(dt)
    if i % 50 == 0 or i == a.steps - 1:
        log["train"][i] = float(loss.item())
        extra = f" ls={state['ls'].item():.0f}" if fp16 else ""
        print(f"step {i} train {log['train'][i]:.4f} ({dt*1000:.1f} ms){extra}", flush=True)
    if (i + 1) in (250, 500, 1000) and (i + 1) <= a.steps:
        log["val"][i + 1] = val_loss(); print(f"step {i+1} val {log['val'][i+1]:.4f}", flush=True)
# NOTE: in non-async mode batch prep is outside the timed window; in async it overlaps. Wall-clock total is reported too.
steady = times[30:]
ms = 1000 * sum(steady) / len(steady)
res = dict(dtype=a.dtype, kernels=sorted(kern), asyn=a.asyn, params=nparams, startup_s=startup, ms_per_step=ms,
           tokens_per_s=B * T / (ms / 1000), median_ms=1000 * float(np.median(steady)), steps=a.steps,
           total_wall_s=time.perf_counter() - T0, peak_mem_gb=mx.get_peak_memory() / 2**30, val=log["val"], train=log["train"])
print(json.dumps(res, indent=1))
if a.out: json.dump(res, open(a.out, "w"), indent=1)
