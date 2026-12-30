import time, sys
import numpy as np, mlx.core as mx
import gpt
from gpt import *
p = init_params(0)
rng = np.random.default_rng(0)
w = rng.integers(0,256,(B,T+1)).astype(np.int32)
x, y = mx.array(w[:,:-1]), mx.array(w[:,1:])
def tm(name, f, n=20):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    print(f"{name:45s} {(time.perf_counter()-t)/n*1000:8.2f} ms", flush=True)
def vg(fn): 
    return mx.compile(lambda p,x,y: mx.value_and_grad(fn)(p,x,y))
tm("full fwd+bwd stock", lambda: vg(lambda p,x,y: ce_stock(forward(p,x),y))(p,x,y)[0] if False else None) if False else None
f = vg(lambda p,x,y: ce_stock(forward(p,x),y)); tm("fwd+bwd stock sdpa", lambda: f(p,x,y))
# manual attention
import mlx.nn as nn
def fwd_manual(p, idx):
    b,t = idx.shape
    x = p["wte"][idx] + p["wpe"][:t]
    mask = nn.MultiHeadAttention.create_additive_causal_mask(t)
    for blk in p["blocks"]:
        h = mx.fast.layer_norm(x, blk["ln1_w"], blk["ln1_b"], 1e-5)
        q,k,v = mx.split(h @ blk["qkv"].T, 3, axis=-1)
        q,k,v = (a.reshape(b,t,N_HEAD,HD).transpose(0,2,1,3) for a in (q,k,v))
        s = (q @ k.transpose(0,1,3,2))*(HD**-.5)+mask
        yy = mx.softmax(s,axis=-1)@v
        x = x + yy.transpose(0,2,1,3).reshape(b,t,D) @ blk["proj"].T
        h = mx.fast.layer_norm(x, blk["ln2_w"], blk["ln2_b"], 1e-5)
        x = x + gelu_tanh(h@blk["fc"].T) @ blk["out"].T
    return mx.fast.layer_norm(x,p["lnf_w"],p["lnf_b"],1e-5) @ p["wte"].T
f = vg(lambda p,x,y: ce_stock(fwd_manual(p,x),y)); tm("fwd+bwd manual attn", lambda: f(p,x,y))
# no-attention (identity) to isolate
def fwd_noattn(p, idx):
    b,t = idx.shape
    x = p["wte"][idx] + p["wpe"][:t]
    for blk in p["blocks"]:
        h = mx.fast.layer_norm(x, blk["ln1_w"], blk["ln1_b"], 1e-5)
        q,k,v = mx.split(h @ blk["qkv"].T, 3, axis=-1)
        x = x + v @ blk["proj"].T
        h = mx.fast.layer_norm(x, blk["ln2_w"], blk["ln2_b"], 1e-5)
        x = x + gelu_tanh(h@blk["fc"].T) @ blk["out"].T
    return mx.fast.layer_norm(x,p["lnf_w"],p["lnf_b"],1e-5) @ p["wte"].T
f = vg(lambda p,x,y: ce_stock(fwd_noattn(p,x),y)); tm("fwd+bwd NO attention", lambda: f(p,x,y))
# no-attn with plain CE using one-hot-free logsumexp only (no gather)
f = vg(lambda p,x,y: mx.mean(mx.logsumexp(fwd_noattn(p,x),axis=-1))); tm("fwd+bwd noattn, lse only (no target gather)", lambda: f(p,x,y))
# noattn, bf16
for dt in (mx.bfloat16, mx.float16):
    f = vg(lambda p,x,y: ce_stock(forward(p,x,dt),y)); tm(f"fwd+bwd sdpa {dt}", lambda: f(p,x,y))
    f = vg(lambda p,x,y: ce_stock(fwd_manual(tree_map(lambda a:a.astype(dt),p),x),y)); tm(f"fwd+bwd manual {dt}", lambda: f(p,x,y))
