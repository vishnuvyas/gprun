"""Tuned stock-MLX byte-level GPT benchmark (fp32). See ../../SPEC.md. Flags toggle each optimization."""
import time
T0 = time.perf_counter()
import argparse, json, math
import numpy as np
import mlx.core as mx
import mlx.nn as nn
from mlx.utils import tree_map, tree_flatten

V, N_LAYER, D, N_HEAD, T, B = 256, 6, 256, 4, 256, 32
HD = D // N_HEAD
LR, WARMUP, B1, B2, EPS, WD, CLIP = 3e-4, 100, 0.9, 0.95, 1e-8, 0.1, 1.0


_C = math.sqrt(2 / math.pi)

def gelu_plain(x):
    return 0.5 * x * (1 + mx.tanh(_C * (x + 0.044715 * x * x * x)))

@mx.custom_function
def gelu_custom(x):
    return gelu_plain(x)

@gelu_custom.vjp
def _gelu_vjp(primals, cotangent, output):
    x = primals[0] if isinstance(primals, (tuple, list)) else primals
    g = cotangent[0] if isinstance(cotangent, (tuple, list)) else cotangent
    return _gelu_bwd(x, g)

@mx.compile
def _gelu_bwd(x, g):
    x2 = x * x
    th = mx.tanh(_C * (x + 0.044715 * x2 * x))
    d = 0.5 * (1 + th) + 0.5 * x * (1 - th * th) * _C * (1 + 3 * 0.044715 * x2)
    return g * d

GELU = {"nn": nn.gelu_approx, "plain": gelu_plain, "custom": gelu_custom}


class TLinear(nn.Module):
    """Linear with weight stored as (in, out) so forward is x @ W (no transpose)."""
    def __init__(self, i, o):
        super().__init__()
        self.weight = mx.zeros((i, o))

    def __call__(self, x):
        return x @ self.weight


class Block(nn.Module):
    def __init__(self, o):
        super().__init__()
        self.o = o
        self.ln1 = nn.LayerNorm(D)
        self.ln2 = nn.LayerNorm(D)
        L = TLinear if o.wt else (lambda i, j: nn.Linear(i, j, bias=False))
        self.qkv = L(D, 3 * D)
        self.proj = L(D, D)
        self.fc = L(D, 4 * D)
        self.out = L(4 * D, D)

    def ln(self, l, x):
        if self.o.ln == "fast":
            return mx.fast.layer_norm(x, l.weight, l.bias, 1e-5)
        return l(x)

    def __call__(self, x):
        b, t, _ = x.shape
        q, k, v = mx.split(self.qkv(self.ln(self.ln1, x)), 3, axis=-1)
        q, k, v = (a.reshape(b, t, N_HEAD, HD).transpose(0, 2, 1, 3) for a in (q, k, v))
        if self.o.attn == "none":
            y = v
        elif self.o.attn == "sdpa":
            y = mx.fast.scaled_dot_product_attention(q, k, v, scale=HD ** -0.5, mask="causal")
        else:
            s = (q * (HD ** -0.5)) @ k.transpose(0, 1, 3, 2)
            s = mx.where(self.o.mask, s, -1e9) if self.o.attn == "where" else s + self.o.mask
            y = mx.softmax(s, axis=-1, precise=False) @ v
        x = x + self.proj(y.transpose(0, 2, 1, 3).reshape(b, t, D))
        return x + self.out(GELU[self.o.gelu](self.fc(self.ln(self.ln2, x))))


class GPT(nn.Module):
    def __init__(self, o):
        super().__init__()
        self.o = o
        self.wte = nn.Embedding(V, D)
        self.wpe = nn.Embedding(T, D)
        self.blocks = [Block(o) for _ in range(N_LAYER)]
        self.lnf = nn.LayerNorm(D)
        def n(shape, std=0.02):
            return mx.random.normal(shape) * std
        self.wte.weight = n((V, D))
        self.wpe.weight = n((T, D))
        for blk in self.blocks:
            sh = (lambda a, b: (b, a)) if o.wt else (lambda a, b: (a, b))
            blk.qkv.weight = n(sh(3 * D, D))
            blk.fc.weight = n(sh(4 * D, D))
            blk.proj.weight = n(sh(D, D), 0.02 / math.sqrt(2 * N_LAYER))
            blk.out.weight = n(sh(D, 4 * D), 0.02 / math.sqrt(2 * N_LAYER))

    def __call__(self, idx):
        t = idx.shape[1]
        if self.o.emb == "onehot":
            x = mx.eye(V)[idx] @ self.wte.weight + self.wpe.weight[:t]
        else:
            x = self.wte(idx) + self.wpe.weight[:t]
        for blk in self.blocks:
            x = blk(x)
        if self.o.ln == "fast":
            x = mx.fast.layer_norm(x, self.lnf.weight, self.lnf.bias, 1e-5)
        else:
            x = self.lnf(x)
        return x @ self.wte.weight.T


def make_loss(o):
    def loss_fn(model, x, y):
        logits = model(x)
        if o.ce == "fused":
            lse = mx.logsumexp(logits, axis=-1)
            tgt = mx.take_along_axis(logits, y[..., None], axis=-1).squeeze(-1)
            return mx.mean(lse - tgt)
        return nn.losses.cross_entropy(logits, y, reduction="mean")
    return loss_fn


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--steps", type=int, default=1000)
    ap.add_argument("--warm", type=int, default=30, help="steps excluded from steady state")
    ap.add_argument("--data", default="../../data")
    ap.add_argument("--seed", type=int, default=0)
    ap.add_argument("--out", default=None)
    ap.add_argument("--ln", choices=["nn", "fast"], default="nn")
    ap.add_argument("--ce", choices=["std", "fused"], default="std")
    ap.add_argument("--src", choices=["np", "dev"], default="np", help="batch sampling on host numpy or on device")
    ap.add_argument("--sync", choices=["full", "loss", "async"], default="full",
                    help="full: eval loss+state each step; loss: eval loss only; async: mx.async_eval pipelining")
    ap.add_argument("--wired", action="store_true")
    ap.add_argument("--profile", action="store_true", help="per-section timing (no compile, evals between sections)")
    ap.add_argument("--attn", choices=["sdpa", "manual", "where", "none"], default="sdpa")
    ap.add_argument("--emb", choices=["gather", "onehot"], default="gather")
    ap.add_argument("--opt", choices=["tree", "fold", "none"], default="tree")
    ap.add_argument("--wt", action="store_true", help="store linear weights as (in,out)")
    ap.add_argument("--gelu", choices=["nn", "plain", "custom"], default="custom")
    o = ap.parse_args()
    o.mask = nn.MultiHeadAttention.create_additive_causal_mask(T) if o.attn == "manual" else (mx.tril(mx.ones((T, T), dtype=mx.bool_)))

    if o.wired:
        try:
            mx.set_wired_limit(mx.device_info()["max_recommended_working_set_size"])
        except Exception as e:
            print("wired fail", e)

    train_np = np.memmap(f"{o.data}/train.u8", dtype=np.uint8, mode="r")
    val_np = np.memmap(f"{o.data}/val.u8", dtype=np.uint8, mode="r")
    ar = np.arange(T + 1)

    def np_batch(data, rng):
        i = rng.integers(0, len(data) - T - 1, size=B)
        w = data[i[:, None] + ar].astype(np.int32)
        return mx.array(w[:, :-1]), mx.array(w[:, 1:])

    if o.src == "dev":
        train_dev = mx.array(np.asarray(train_np))  # uint8 on device
        N = train_dev.shape[0]
        ar_d = mx.arange(T + 1)

        def dev_batch(key):
            i = mx.random.randint(0, N - T - 1, (B,), key=key)
            w = train_dev[i[:, None] + ar_d[None, :]].astype(mx.int32)
            return w[:, :-1], w[:, 1:]
        mx.eval(train_dev)

    mx.random.seed(o.seed)
    model = GPT(o)
    mx.eval(model.parameters())
    nparams = sum(p.size for _, p in tree_flatten(model.parameters()))
    decay = tree_map(lambda p: p.ndim >= 2, model.parameters())
    m = tree_map(mx.zeros_like, model.parameters())
    v = tree_map(mx.zeros_like, model.parameters())
    loss_fn = make_loss(o)
    vg = nn.value_and_grad(model, loss_fn)
    holder = {"m": m, "v": v, "t": mx.array(0.0), "key": mx.random.key(o.seed + 7)}

    def opt(g):
        if o.opt == "none":  # diagnostic only: skips update (loss won't move)
            holder["t"] = holder["t"] + 1
            return mx.eval if False else model.update(tree_map(lambda p, t: p - 0 * t, model.parameters(), g))
        if o.opt == "fold":
            return opt_fold(g)
        gn = mx.sqrt(sum(mx.sum(mx.square(t)) for _, t in tree_flatten(g)))
        scale = mx.minimum(1.0, CLIP / (gn + 1e-6))
        s = holder["t"] + 1
        lr = LR * mx.minimum(s / WARMUP, 1.0)
        bc1, bc2 = 1 - B1 ** s, 1 - B2 ** s
        g = tree_map(lambda t: t * scale, g)
        nm = tree_map(lambda mm, t: B1 * mm + (1 - B1) * t, holder["m"], g)
        nv = tree_map(lambda vv, t: B2 * vv + (1 - B2) * t * t, holder["v"], g)
        def upd(p, mm, vv, d):
            if d:
                p = p * (1 - lr * WD)
            return p - lr * (mm / bc1) / (mx.sqrt(vv / bc2) + EPS)
        model.update(tree_map(upd, model.parameters(), nm, nv, decay))
        holder["m"], holder["v"], holder["t"] = nm, nv, s

    def opt_fold(g):
        # same math; clip scale folded into moments, decay folded with lr, fewer temporaries
        gn = mx.sqrt(sum(mx.sum(mx.square(t)) for _, t in tree_flatten(g)))
        scale = mx.minimum(1.0, CLIP / (gn + 1e-6))
        s = holder["t"] + 1
        lr = LR * mx.minimum(s / WARMUP, 1.0)
        bc1, bc2 = 1 - B1 ** s, 1 - B2 ** s
        step_size = lr / bc1
        inv_bc2 = 1.0 / bc2
        wdf = 1 - lr * WD
        nm = tree_map(lambda mm, t: B1 * mm + (1 - B1) * scale * t, holder["m"], g)
        nv = tree_map(lambda vv, t: B2 * vv + (1 - B2) * (scale * t) * (scale * t), holder["v"], g)
        def upd(p, mm, vv, d):
            if d:
                p = p * wdf
            return p - step_size * mm / (mx.sqrt(vv * inv_bc2) + EPS)
        model.update(tree_map(upd, model.parameters(), nm, nv, decay))
        holder["m"], holder["v"], holder["t"] = nm, nv, s

    def step_core(x, y):
        loss, g = vg(model, x, y)
        opt(g)
        return loss

    def step_dev():
        k, sub = mx.random.split(holder["key"])
        holder["key"] = k
        x, y = dev_batch(sub)
        return step_core(x, y)

    cstate = [model.state, holder]
    if o.src == "dev":
        step = mx.compile(step_dev, inputs=cstate, outputs=cstate)
    else:
        step = mx.compile(step_core, inputs=cstate, outputs=cstate)
    eval_c = mx.compile(lambda x, y: loss_fn(model, x, y), inputs=[model.state])

    vrng = np.random.default_rng(1234)
    vbatches = [np_batch(val_np, vrng) for _ in range(20)]

    def val_loss():
        return float(mx.mean(mx.stack([eval_c(x, y) for x, y in vbatches])).item())

    if o.profile:
        profile(o, model, vg, loss_fn, np_batch, train_np)
        return

    rng = np.random.default_rng(o.seed)
    log = {"val": {}, "train": {}}
    mx.reset_peak_memory()
    print(f"mlx {mx.__version__} opts={ {k: v for k, v in vars(o).items() if k != 'mask'} } params={nparams/1e6:.2f}M", flush=True)
    log["val"][0] = val_loss()
    print(f"step 0 val {log['val'][0]:.4f}", flush=True)

    state_arrs = lambda: [model.state, holder["m"], holder["v"], holder["t"], holder["key"]]
    t_mark, t_steady, startup = None, None, None
    vals_time = 0.0
    its = []
    for i in range(o.steps):
        ti = time.perf_counter()
        if i == o.warm:
            mx.eval(state_arrs())
            t_steady = time.perf_counter(); vals_time = 0.0
        if o.src == "np":
            x, y = np_batch(train_np, rng)
            loss = step(x, y)
        else:
            loss = step()
        if o.sync == "full":
            mx.eval(loss, state_arrs())
        elif o.sync == "loss":
            mx.eval(loss)
        else:
            mx.async_eval(loss, state_arrs())
        its.append(time.perf_counter() - ti)
        if i == 0:
            mx.eval(loss)
            startup = time.perf_counter() - T0
        if i % 50 == 0 or i == o.steps - 1:
            log["train"][i] = float(loss.item())
            print(f"step {i} train {log['train'][i]:.4f}", flush=True)
        if (i + 1) in (250, 500, 1000) and (i + 1) <= o.steps:
            tv = time.perf_counter()
            mx.eval(state_arrs())
            log["val"][i + 1] = val_loss()
            if t_steady is not None:
                vals_time += time.perf_counter() - tv
            print(f"step {i+1} val {log['val'][i+1]:.4f}", flush=True)
    mx.eval(state_arrs())
    t_end = time.perf_counter()
    n = o.steps - o.warm
    ms = 1000 * (t_end - t_steady - vals_time) / n
    res = dict(opts={k: v for k, v in vars(o).items() if k != 'mask'}, mlx=mx.__version__, params=nparams, startup_s=startup, ms_per_step=ms,
               tokens_per_s=B * T / (ms / 1000), total_wall_s=time.perf_counter() - T0,
               peak_mem_gb=mx.get_peak_memory() / 2**30, val=log["val"], train=log["train"])
    med = 1000 * float(np.median(its[o.warm:]))
    p10 = 1000 * float(np.percentile(its[o.warm:], 10))
    res["median_iter_ms"] = med
    print(f"RESULT median_iter {med:.1f} p10 {p10:.1f} ms/step {ms:.1f} tok/s {B*T/(ms/1000):.0f} peak {res['peak_mem_gb']:.2f}GB")
    print(json.dumps(res, indent=1))
    if o.out:
        json.dump(res, open(o.out, "w"), indent=1)


def profile(o, model, vg, loss_fn, np_batch, train_np):
    rng = np.random.default_rng(0)
    def tm(f, n=20):
        for _ in range(3):
            f()
        t = time.perf_counter()
        for _ in range(n):
            f()
        return 1000 * (time.perf_counter() - t) / n
    def data():
        x, y = np_batch(train_np, rng); mx.eval(x, y)
    x, y = np_batch(train_np, rng); mx.eval(x, y)
    fwd = mx.compile(lambda x, y: loss_fn(model, x, y), inputs=[model.state])
    fb = mx.compile(lambda x, y: (lambda r: [r[0]] + [t for _, t in tree_flatten(r[1])])(vg(model, x, y)), inputs=[model.state], outputs=[model.state])
    print(f"data (np sample + h2d): {tm(data):.2f} ms")
    print(f"forward+loss compiled: {tm(lambda: mx.eval(fwd(x, y))):.2f} ms")
    def f2():
        mx.eval(fb(x, y))
    print(f"fwd+bwd compiled: {tm(f2):.2f} ms")
    # head only
    h = mx.random.normal((B, T, D)); W = model.wte.weight
    print(f"head matmul fwd: {tm(lambda: mx.eval(h @ W.T)):.2f} ms")


if __name__ == "__main__":
    main()
