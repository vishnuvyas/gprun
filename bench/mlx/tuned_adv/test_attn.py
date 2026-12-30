import time, mlx.core as mx, kernels
mx.random.seed(1)
def sd(q,k,v): return mx.fast.scaled_dot_product_attention(q,k,v,scale=.125,mask="causal")
for dt in (mx.float32, mx.bfloat16):
    q,k,v=(mx.random.normal((4,4,256,64)).astype(dt) for _ in range(3)); c=mx.random.normal((4,4,256,64))
    f=lambda g: (lambda q,k,v: (g(q,k,v).astype(mx.float32)*c).sum())
    a=mx.grad(f(sd),argnums=(0,1,2))(q,k,v); b=mx.grad(f(kernels.fused_attn),argnums=(0,1,2))(q,k,v)
    for n,x,y in zip("qkv",a,b): print(dt,n,mx.abs(x.astype(mx.float32)-y.astype(mx.float32)).max().item(), mx.abs(x.astype(mx.float32)).max().item())
