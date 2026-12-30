import time, sys, types
import mlx.core as mx, mlx.nn as nn
from train import *
def tm(f, n=15):
    for _ in range(3): f()
    t = time.perf_counter()
    for _ in range(n): f()
    return 1000 * (time.perf_counter() - t) / n
def fb(name, fn, params, *ins):
    g = mx.compile(lambda p, *a: mx.grad(lambda p: fn(p, *a))(p))
    f = mx.compile(lambda p, *a: fn(p, *a))
    mx.eval(params, ins); orig = params
    if hasattr(fn, "restore"): pass
    print(f"{name}: fwd {tm(lambda: mx.eval(f(params, *ins))):.2f}  fwd+bwd {tm(lambda: mx.eval(g(params, *ins))):.2f}", flush=True)
mx.random.seed(0)
h = mx.random.normal((B, T, D)); y = mx.random.randint(0, 256, (B, T))
W = mx.random.normal((V, D)) * 0.02
def head(p, h, y):
    lg = h @ p.T
    return nn.losses.cross_entropy(lg, y, reduction="mean")
fb("head+CE", head, W, h, y)
def head2(p, h, y):
    lg = h @ p.T
    return mx.mean(mx.logsumexp(lg, -1) - mx.take_along_axis(lg, y[..., None], -1).squeeze(-1))
fb("head+CE fused", head2, W, h, y)
for attn in ["sdpa", "manual"]:
    o = types.SimpleNamespace(ln="nn", attn=attn, mask=nn.MultiHeadAttention.create_additive_causal_mask(T))
    blk = Block(o); mx.eval(blk.parameters()); P0 = blk.parameters()
    fb(f"block {attn}", lambda p, h: (blk.update(p), blk(h).sum())[1], blk.parameters(), h)
    # mlp-only
    blk.update(P0); fb(f"  mlp only", lambda p, h: (blk.update(p), blk.out(nn.gelu_approx(blk.fc(blk.ln2(h)))).sum())[1], blk.parameters(), h)
    def attnonly(p, h):
        blk.update(p); b,t,_=h.shape
        q,k,v = mx.split(blk.qkv(blk.ln1(h)),3,axis=-1)
        q,k,v=(a.reshape(b,t,N_HEAD,HD).transpose(0,2,1,3) for a in (q,k,v))
        if attn=="sdpa": yy=mx.fast.scaled_dot_product_attention(q,k,v,scale=HD**-0.5,mask="causal")
        else: yy=mx.softmax((q@k.transpose(0,1,3,2))*HD**-0.5+o.mask,-1)@v
        return blk.proj(yy.transpose(0,2,1,3).reshape(b,t,D)).sum()
    blk.update(P0); fb(f"  attn only", attnonly, blk.parameters(), h)
