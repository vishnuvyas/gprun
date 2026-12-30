import time, math, mlx.core as mx
def tm(f, n=30):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return 1000*(time.perf_counter()-t)/n
def r(*s): return mx.random.normal(s)
q,k,v=[r(32,4,256,64) for _ in range(3)]; go=r(32,4,256,64)
sc=0.125
mask=mx.tril(mx.ones((256,256),dtype=mx.bool_))
def sd(q,k,v): return mx.fast.scaled_dot_product_attention(q,k,v,scale=sc,mask="causal")

def attn_bwd(q,k,v,o,do,msk):
    s = (q @ k.transpose(0,1,3,2)) * sc
    s = mx.where(msk, s, -1e9)
    p = mx.softmax(s, axis=-1)
    dv = p.transpose(0,1,3,2) @ do
    dp = do @ v.transpose(0,1,3,2)
    delta = mx.sum(do * o, axis=-1, keepdims=True)
    ds = p * (dp - delta) * sc
    dq = ds @ k
    dk = ds.transpose(0,1,3,2) @ q
    return dq, dk, dv

@mx.custom_function
def attn_c(q,k,v): return sd(q,k,v)
@attn_c.vjp
def _v(primals, ct, out):
    q,k,v = primals
    return attn_bwd(q,k,v,out,ct,mask)

def chunked(q,k,v,nc):
    # causal-chunked forward+auto-diff using sdpa-free manual path
    T=q.shape[2]; c=T//nc; outs=[]
    for i in range(nc):
        qi=q[:,:,i*c:(i+1)*c]; kk=k[:,:,:(i+1)*c]; vv=v[:,:,:(i+1)*c]
        m = mx.arange(i*c,(i+1)*c)[:,None] >= mx.arange((i+1)*c)[None,:]
        s=(qi@kk.transpose(0,1,3,2))*sc; s=mx.where(m,s,-1e9)
        outs.append(mx.softmax(s,-1)@vv)
    return mx.concatenate(outs,axis=2)

@mx.custom_function
def attn_cc(q,k,v): return sd(q,k,v)
def make_chunk_vjp(nc):
    def vjp(primals, ct, out):
        q,k,v = primals
        T=q.shape[2]; c=T//nc
        dqs=[]; dk=mx.zeros_like(k); dv=mx.zeros_like(v)
        dks=[];dvs=[]
        for i in range(nc):
            e=(i+1)*c
            msk = mx.arange(i*c,e)[:,None] >= mx.arange(e)[None,:]
            dq_i,dk_i,dv_i = attn_bwd(q[:,:,i*c:e],k[:,:,:e],v[:,:,:e],out[:,:,i*c:e],ct[:,:,i*c:e],msk)
            dqs.append(dq_i); dks.append(mx.pad(dk_i,[(0,0),(0,0),(0,T-e),(0,0)])); dvs.append(mx.pad(dv_i,[(0,0),(0,0),(0,T-e),(0,0)]))
        return mx.concatenate(dqs,axis=2), sum(dks), sum(dvs)
    return vjp

cands = {"sdpa": sd, "custom bwd(full)": attn_c, "chunked autodiff 2": lambda q,k,v: chunked(q,k,v,2), "chunked autodiff 4": lambda q,k,v: chunked(q,k,v,4)}
for nc in (2,4):
    f = mx.custom_function(lambda q,k,v: sd(q,k,v)); f.vjp(make_chunk_vjp(nc)); cands[f"custom bwd chunk{nc}"]=f
ref = mx.vjp(sd,[q,k,v],[go])[1]
for name,f in cands.items():
    bw=mx.compile(lambda q,k,v: mx.vjp(f,[q,k,v],[go])[1])
    out=bw(q,k,v); err=max(float(mx.abs(a-b).max()) for a,b in zip(out,ref))
    fw=mx.compile(f)
    print(f"{name}: fwd {tm(lambda: fw(q,k,v)):.2f} fwd+bwd {tm(lambda: bw(q,k,v)):.2f} maxerr {err:.2e}",flush=True)
