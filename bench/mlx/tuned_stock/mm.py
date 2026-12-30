import time, mlx.core as mx
def tm(f, n=30):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return 1000*(time.perf_counter()-t)/n
M=8192
def r(*s): return mx.random.normal(s)
cases = {
 "fwd fc  x[M,256]@W^T(1024,256)": (r(M,256), r(1024,256), lambda a,b: a@b.T, 2*M*256*1024),
 "fwd fc  x@Wt (256,1024) stored T": (r(M,256), r(256,1024), lambda a,b: a@b, 2*M*256*1024),
 "dX      g[M,1024]@W(1024,256)": (r(M,1024), r(1024,256), lambda a,b: a@b, 2*M*256*1024),
 "dW      g^T[1024,M]@x[M,256]": (r(M,1024), r(M,256), lambda a,b: a.T@b, 2*M*256*1024),
 "dW'     x^T[256,M]@g[M,1024]": (r(M,256), r(M,1024), lambda a,b: a.T@b, 2*M*256*1024),
 "dW contiguous pre-T: gT@x": (r(1024,M), r(M,256), lambda a,b: a@b, 2*M*256*1024),
 "dW x^T contig@g": (r(256,M), r(M,1024), lambda a,b: a@b, 2*M*256*1024),
 "dW (x^T g) as g^T-first nt: g[M,1024]^T @ x via (x^T@g)": (r(M,256), r(M,1024), lambda a,b: (a.T@b).T, 2*M*256*1024),
}
for k,(a,b,f,fl) in cases.items():
    mx.eval(a,b); t=tm(lambda: f(a,b)); print(f"{k}: {t:.2f} ms {fl/t/1e9:.0f} GFLOPs")
