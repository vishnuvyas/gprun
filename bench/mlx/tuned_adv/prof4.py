import time, mlx.core as mx, math
def tm(f, n=20):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return (time.perf_counter()-t)/n*1000
B,H,T,HD=32,4,256,64
mask=mx.where(mx.arange(T)[:,None]>=mx.arange(T)[None,:],0.0,-1e9)
def sdpa(q,k,v): return mx.fast.scaled_dot_product_attention(q,k,v,scale=HD**-.5,mask="causal")
def manual(q,k,v):
    s=(q@k.transpose(0,1,3,2))*(HD**-.5)+mask.astype(q.dtype)
    return mx.softmax(s,axis=-1,precise=True)@v
def chunked(n):
    c=T//n
    def f(q,k,v):
        outs=[]
        for i in range(n):
            qi=q[:,:,i*c:(i+1)*c]; kk=k[:,:,:(i+1)*c]; vv=v[:,:,:(i+1)*c]
            s=(qi@kk.transpose(0,1,3,2))*(HD**-.5)+mask[i*c:(i+1)*c,:(i+1)*c].astype(q.dtype)
            outs.append(mx.softmax(s,axis=-1,precise=True)@vv)
        return mx.concatenate(outs,axis=2)
    return f
def chunked_sdpa(n):
    c=T//n
    def f(q,k,v):
        outs=[]
        for i in range(n):
            outs.append(mx.fast.scaled_dot_product_attention(q[:,:,i*c:(i+1)*c],k[:,:,:(i+1)*c],v[:,:,:(i+1)*c],scale=HD**-.5,mask="causal"))
        return mx.concatenate(outs,axis=2)
    return f
for dt in (mx.float32, mx.bfloat16):
    q,k,v=(mx.random.normal((B,H,T,HD)).astype(dt) for _ in range(3))
    for name,fn in [("sdpa",sdpa),("manual",manual),("chunk2",chunked(2)),("chunk4",chunked(4)),("sdpa_chunk2",chunked_sdpa(2)),("sdpa_chunk4",chunked_sdpa(4))]:
        # 6 layers worth
        def fwd(): 
            return [fn(q,k,v) for _ in range(6)]
        g=mx.grad(lambda q,k,v: sum(fn(q,k,v).astype(mx.float32).sum() for _ in range(1)),argnums=(0,1,2))
        gc=mx.compile(g)
        print(str(dt)[-8:],f"{name:12s} fwd {tm(fwd):6.2f}ms (6 layers)  fwd+bwd per layer {tm(lambda: gc(q,k,v)):6.2f}ms")
# correctness
q,k,v=(mx.random.normal((2,H,T,HD)) for _ in range(3))
for n in (2,4):
    print(n, mx.abs(chunked(n)(q,k,v)-sdpa(q,k,v)).max().item(), mx.abs(chunked_sdpa(n)(q,k,v)-sdpa(q,k,v)).max().item())
