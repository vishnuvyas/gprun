import time, mlx.core as mx
def tm(f, n=50):
    for _ in range(5): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return (time.perf_counter()-t)/n
shapes = [(8192,256,768),(8192,256,256),(8192,256,1024),(8192,1024,256),(8192,256,256)]
for (M,K,N) in shapes:
    row=[]
    for dt in (mx.float32, mx.float16, mx.bfloat16):
        A=mx.random.normal((M,K)).astype(dt); W=mx.random.normal((N,K)).astype(dt)
        # chain 10 matmuls in one eval to amortize launch
        f=lambda: [A@W.T for _ in range(10)]
        d=tm(f)/10
        row.append(f"{str(dt)[-8:]:>8s} {d*1000:6.3f}ms {2*M*K*N/d/1e12:5.2f}TF")
    print((M,K,N), " | ".join(row), flush=True)
# backward-shaped: dW = dY^T X  (N x M)@(M x K): contraction over 8192
for (M,K,N) in [(8192,256,1024)]:
    row=[]
    for dt in (mx.float32, mx.float16, mx.bfloat16):
        dY=mx.random.normal((M,N)).astype(dt); X=mx.random.normal((M,K)).astype(dt)
        f=lambda: [dY.T@X for _ in range(10)]
        d=tm(f)/10
        row.append(f"{str(dt)[-8:]:>8s} {d*1000:6.3f}ms {2*M*K*N/d/1e12:5.2f}TF")
    print("dW", (M,K,N), " | ".join(row))
# elementwise bandwidth: x*2+1 on 8192x1024 fp32
X=mx.random.normal((8192,1024)); f=lambda: [X*2+1 for _ in range(10)]
d=tm(f)/10; print(f"elementwise 8192x1024 fp32 {d*1000:.3f} ms  {2*X.nbytes/d/1e9:.0f} GB/s")
