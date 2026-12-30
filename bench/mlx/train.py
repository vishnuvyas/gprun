"""Byte-level GPT benchmark in Apple MLX. See ../SPEC.md. float32 everywhere."""
import time
T0 = time.perf_counter()
import argparse, json, math
from functools import partial
import numpy as np
import mlx.core as mx
import mlx.nn as nn
from mlx.utils import tree_map, tree_flatten

V, N_LAYER, D, N_HEAD, T, B = 256, 6, 256, 4, 256, 32
HD = D // N_HEAD
LR, WARMUP, B1, B2, EPS, WD, CLIP = 3e-4, 100, 0.9, 0.95, 1e-8, 0.1, 1.0


class Block(nn.Module):
    def __init__(self, attn):
        super().__init__()
        self.attn_kind = attn
        self.ln1 = nn.LayerNorm(D)
        self.ln2 = nn.LayerNorm(D)
        self.qkv = nn.Linear(D, 3 * D, bias=False)
        self.proj = nn.Linear(D, D, bias=False)
        self.fc = nn.Linear(D, 4 * D, bias=False)
        self.out = nn.Linear(4 * D, D, bias=False)

    def __call__(self, x, mask):
        b, t, _ = x.shape
        q, k, v = mx.split(self.qkv(self.ln1(x)), 3, axis=-1)
        q, k, v = (a.reshape(b, t, N_HEAD, HD).transpose(0, 2, 1, 3) for a in (q, k, v))
        if self.attn_kind == "sdpa":
            y = mx.fast.scaled_dot_product_attention(q, k, v, scale=HD ** -0.5, mask="causal")
        else:
            s = (q @ k.transpose(0, 1, 3, 2)) * (HD ** -0.5) + mask
            y = mx.softmax(s, axis=-1) @ v
        x = x + self.proj(y.transpose(0, 2, 1, 3).reshape(b, t, D))
        return x + self.out(nn.gelu_approx(self.fc(self.ln2(x))))


class GPT(nn.Module):
    def __init__(self, attn):
        super().__init__()
        self.wte = nn.Embedding(V, D)
        self.wpe = nn.Embedding(T, D)
        self.blocks = [Block(attn) for _ in range(N_LAYER)]
        self.lnf = nn.LayerNorm(D)
        # init N(0, 0.02); residual-out projections scaled by 1/sqrt(2*N_LAYER)
        def n(shape, std=0.02):
            return mx.random.normal(shape) * std
        self.wte.weight = n((V, D))
        self.wpe.weight = n((T, D))
        for blk in self.blocks:
            blk.qkv.weight = n((3 * D, D))
            blk.fc.weight = n((4 * D, D))
            blk.proj.weight = n((D, D), 0.02 / math.sqrt(2 * N_LAYER))
            blk.out.weight = n((D, 4 * D), 0.02 / math.sqrt(2 * N_LAYER))

    def __call__(self, idx):
        t = idx.shape[1]
        x = self.wte(idx) + self.wpe.weight[:t]
        mask = nn.MultiHeadAttention.create_additive_causal_mask(t)  # float32 additive
        for blk in self.blocks:
            x = blk(x, mask)
        return self.lnf(x) @ self.wte.weight.T  # tied head


def loss_fn(model, x, y):
    return nn.losses.cross_entropy(model(x), y, reduction="mean")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--attn", choices=["sdpa", "manual"], default="sdpa")
    ap.add_argument("--steps", type=int, default=1000)
    ap.add_argument("--data", default="../data")
    ap.add_argument("--no-compile", action="store_true")
    ap.add_argument("--seed", type=int, default=0)
    ap.add_argument("--out", default=None, help="write json summary here")
    a = ap.parse_args()

    train = np.memmap(f"{a.data}/train.u8", dtype=np.uint8, mode="r")
    val = np.memmap(f"{a.data}/val.u8", dtype=np.uint8, mode="r")
    ar = np.arange(T + 1)

    def batch(data, rng):
        i = rng.integers(0, len(data) - T - 1, size=B)
        w = data[i[:, None] + ar].astype(np.int32)
        return mx.array(w[:, :-1]), mx.array(w[:, 1:])

    mx.random.seed(a.seed)
    model = GPT(a.attn)
    mx.eval(model.parameters())
    nparams = sum(p.size for _, p in tree_flatten(model.parameters()))
    # decay only matrices (ndim >= 2, includes embeddings); LayerNorm params excluded
    decay = tree_map(lambda p: p.ndim >= 2, model.parameters())

    m = tree_map(mx.zeros_like, model.parameters())
    v = tree_map(mx.zeros_like, model.parameters())
    step_arr = mx.array(0.0)
    vg = nn.value_and_grad(model, loss_fn)

    holder = {"m": m, "v": v, "t": step_arr}

    def pure_step(x, y):
        loss, g = vg(model, x, y)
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
        return loss

    cstate = [model.state, holder]
    step = pure_step if a.no_compile else mx.compile(pure_step, inputs=cstate, outputs=cstate)
    eval_loss = lambda x, y: loss_fn(model, x, y)
    eval_c = eval_loss if a.no_compile else mx.compile(eval_loss, inputs=[model.state])

    vrng = np.random.default_rng(1234)
    vbatches = [batch(val, vrng) for _ in range(20)]

    def val_loss():
        ls = [eval_c(x, y) for x, y in vbatches]
        return float(mx.mean(mx.stack(ls)).item())

    rng = np.random.default_rng(a.seed)
    log = {"val": {}, "train": {}}
    mx.reset_peak_memory()
    print(f"mlx {mx.__version__} attn={a.attn} params={nparams/1e6:.2f}M compile={not a.no_compile}", flush=True)
    log["val"][0] = val_loss()
    print(f"step 0 val {log['val'][0]:.4f}", flush=True)

    times, train_t0, startup = [], None, None
    for i in range(a.steps):
        x, y = batch(train, rng)
        t0 = time.perf_counter()
        loss = step(x, y)
        mx.eval(loss, model.state, holder["m"], holder["v"], holder["t"])
        dt = time.perf_counter() - t0
        if i == 0:
            startup = time.perf_counter() - T0
        times.append(dt)
        if i % 50 == 0 or i == a.steps - 1:
            log["train"][i] = float(loss.item())
            print(f"step {i} train {log['train'][i]:.4f} ({dt*1000:.1f} ms)", flush=True)
        if (i + 1) in (250, 500, 1000) and (i + 1) <= a.steps:
            log["val"][i + 1] = val_loss()
            print(f"step {i+1} val {log['val'][i+1]:.4f}", flush=True)

    steady = times[20:]
    ms = 1000 * sum(steady) / len(steady)
    res = dict(attn=a.attn, mlx=mx.__version__, params=nparams, startup_s=startup,
               ms_per_step=ms, tokens_per_s=B * T / (ms / 1000),
               median_ms=1000 * float(np.median(steady)), steps=a.steps,
               total_step_time_s=sum(times), total_wall_s=time.perf_counter() - T0,
               peak_mem_gb=mx.get_peak_memory() / 2**30, val=log["val"], train=log["train"])
    print(json.dumps(res, indent=1))
    if a.out:
        json.dump(res, open(a.out, "w"), indent=1)


if __name__ == "__main__":
    main()
