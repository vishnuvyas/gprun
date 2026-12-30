"""Functional byte-level GPT (SPEC.md) in MLX with optional mixed precision and custom Metal kernels.
fp32 master weights + fp32 AdamW state always; compute dtype selectable."""
import math
import mlx.core as mx
from mlx.utils import tree_map, tree_flatten

V, N_LAYER, D, N_HEAD, T, B = 256, 6, 256, 4, 256, 32
HD = D // N_HEAD
LR, WARMUP, B1, B2, EPS, WD, CLIP = 3e-4, 100, 0.9, 0.95, 1e-8, 0.1, 1.0


def init_params(seed=0):
    mx.random.seed(seed)
    n = lambda shape, std=0.02: mx.random.normal(shape) * std
    rs = 0.02 / math.sqrt(2 * N_LAYER)
    p = {"wte": n((V, D)), "wpe": n((T, D)), "lnf_w": mx.ones(D), "lnf_b": mx.zeros(D), "blocks": []}
    for _ in range(N_LAYER):
        p["blocks"].append({
            "ln1_w": mx.ones(D), "ln1_b": mx.zeros(D), "ln2_w": mx.ones(D), "ln2_b": mx.zeros(D),
            "qkv": n((3 * D, D)), "fc": n((4 * D, D)), "proj": n((D, D), rs), "out": n((D, 4 * D), rs)})
    mx.eval(p)
    return p


def gelu_tanh(x):
    # same as nn.gelu_approx: 0.5*x*(1+tanh(sqrt(2/pi)*(x+0.044715x^3)))
    return 0.5 * x * (1 + mx.tanh(0.7978845608028654 * (x + 0.044715 * x * x * x)))


def add_ln_stock(x, d, w, b):
    s = x + d
    return s, mx.fast.layer_norm(s, w, b, 1e-5)


def forward(p, idx, cdt=mx.float32, add_ln=None, gelu=None):
    """returns logits in compute dtype. p are fp32 master weights; cast to cdt here (inside the graph).
    add_ln(x, delta, w, b) -> (x+delta, LN(x+delta)) lets the residual add be fused into LayerNorm."""
    add_ln = add_ln or add_ln_stock
    gelu = gelu or gelu_tanh
    c = (lambda a: a) if cdt == mx.float32 else (lambda a: a.astype(cdt))
    b, t = idx.shape
    wte = c(p["wte"])
    x = wte[idx] + c(p["wpe"])[:t]
    h = None
    for i, blk in enumerate(p["blocks"]):
        if i == 0:
            h = mx.fast.layer_norm(x, c(blk["ln1_w"]), c(blk["ln1_b"]), 1e-5)
        else:
            x, h = add_ln(x, d, c(blk["ln1_w"]), c(blk["ln1_b"]))
        q, k, v = mx.split(h @ c(blk["qkv"]).T, 3, axis=-1)
        q, k, v = (a.reshape(b, t, N_HEAD, HD).transpose(0, 2, 1, 3) for a in (q, k, v))
        y = mx.fast.scaled_dot_product_attention(q, k, v, scale=HD ** -0.5, mask="causal")
        d = y.transpose(0, 2, 1, 3).reshape(b, t, D) @ c(blk["proj"]).T
        x, h = add_ln(x, d, c(blk["ln2_w"]), c(blk["ln2_b"]))
        d = gelu(h @ c(blk["fc"]).T) @ c(blk["out"]).T
    _, h = add_ln(x, d, c(p["lnf_w"]), c(p["lnf_b"]))
    return h @ wte.T


def ce_stock(logits, y):
    logits = logits.astype(mx.float32)
    return mx.mean(mx.logsumexp(logits, axis=-1) - mx.take_along_axis(logits, y[..., None], axis=-1).squeeze(-1))


def adamw_update(params, grads, m, v, t, scale=None, gn_extra=None):
    """global-norm clip + AdamW with bias correction. all fp32. returns new (params, m, v, t, gnorm)."""
    gn = mx.sqrt(sum(mx.sum(mx.square(g)) for _, g in tree_flatten(grads)))
    scale = mx.minimum(1.0, CLIP / (gn + 1e-6))
    s = t + 1
    lr = LR * mx.minimum(s / WARMUP, 1.0)
    bc1, bc2 = 1 - B1 ** s, 1 - B2 ** s

    def one(p, g, mm, vv):
        g = g * scale
        mm = B1 * mm + (1 - B1) * g
        vv = B2 * vv + (1 - B2) * g * g
        if p.ndim >= 2:
            p = p * (1 - lr * WD)
        return p - lr * (mm / bc1) / (mx.sqrt(vv / bc2) + EPS), mm, vv

    out = tree_map(one, params, grads, m, v)
    # out is a tree of tuples; split
    def pick(i):
        return tree_map(lambda o: o[i], out, is_leaf=lambda o: isinstance(o, tuple))
    return pick(0), pick(1), pick(2), s, gn
