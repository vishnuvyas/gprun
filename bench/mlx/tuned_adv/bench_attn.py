import time, mlx.core as mx, kernels
def tm(f, n=30):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return (time.perf_counter()-t)/n*1000
def sd(q,k,v): return mx.fast.scaled_dot_product_attention(q,k,v,scale=.125,mask="causal")
for dt in (mx.float32, mx.bfloat16):
    q,k,v=(mx.random.normal((32,4,256,64)).astype(dt) for _ in range(3))
    for name,fn in (("sdpa",sd),("custom bwd",kernels.fused_attn)):
        g=mx.compile(mx.grad(lambda q,k,v: fn(q,k,v).astype(mx.float32).sum(),argnums=(0,1,2)))
        print(str(dt)[-8:],name,f"fwd+bwd per layer {tm(lambda: g(q,k,v)):.2f} ms")
