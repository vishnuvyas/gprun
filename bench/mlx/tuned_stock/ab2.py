import time, mlx.core as mx, mlx.nn as nn
def tm(f, n=30):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return 1000*(time.perf_counter()-t)/n
def r(*s): return mx.random.normal(s)
x=r(32,256,256); w=mx.ones(256); b=mx.zeros(256); g=r(32,256,256)
h=r(32,256,1024); gh=r(32,256,1024)
def vjp(f, *a, ct):
    return mx.compile(lambda *a: mx.vjp(f, list(a), [ct])[1])
ln_nn=nn.LayerNorm(256)
for name,f,args,ct in [
 ("LN nn", lambda x,w,b: ((x-x.mean(-1,keepdims=True))*mx.rsqrt(x.var(-1,keepdims=True)+1e-5))*w+b, (x,w,b), g),
 ("LN fast", lambda x,w,b: mx.fast.layer_norm(x,w,b,1e-5), (x,w,b), g),
 ("gelu_approx [8192,1024]", lambda h: nn.gelu_approx(h), (h,), gh),
 ("gelu_fast_approx", lambda h: nn.gelu_fast_approx(h), (h,), gh),
]:
    mx.eval(args,ct)
    fw=mx.compile(f); bw=vjp(f,*args,ct=ct)
    print(f"{name}: fwd {tm(lambda: fw(*args)):.2f} fwd+bwd(vjp) {tm(lambda: bw(*args)):.2f}")
# sdpa
q,k,v=[r(32,4,256,64) for _ in range(3)]; go=r(32,4,256,64)
mask=mx.where(mx.tril(mx.ones((256,256),dtype=mx.bool_)),0.0,-1e9)
def sd(q,k,v): return mx.fast.scaled_dot_product_attention(q,k,v,scale=0.125,mask="causal")
def man(q,k,v): return mx.softmax((q@k.transpose(0,1,3,2))*0.125+mask,-1)@v
for name,f in [("sdpa",sd),("manual",man)]:
    fw=mx.compile(f); bw=vjp(f,q,k,v,ct=go)
    print(f"{name}: fwd {tm(lambda: fw(q,k,v)):.2f} fwd+bwd {tm(lambda: bw(q,k,v)):.2f}")
