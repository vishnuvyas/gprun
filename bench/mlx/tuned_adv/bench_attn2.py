import time, mlx.core as mx, kernels
def tm(f, n=30):
    for _ in range(3): mx.eval(f())
    t=time.perf_counter()
    for _ in range(n): mx.eval(f())
    return (time.perf_counter()-t)/n*1000
dt=mx.float32
q,k,v,do=(mx.random.normal((32,4,256,64)).astype(dt) for _ in range(4))
Dv=mx.random.normal((32,4,256)); L=mx.random.normal((32,4,256)); mx.eval(q,k,v,do,Dv,L)
grid=(1024,128,1)
a=lambda: kernels._att_dq(inputs=[q,k,v,do,Dv],template=[("T",dt)],grid=grid,threadgroup=(128,1,1),output_shapes=[q.shape,(32,4,256)],output_dtypes=[dt,mx.float32])
b=lambda: kernels._att_dkv(inputs=[q,k,v,do,Dv,L],template=[("T",dt)],grid=grid,threadgroup=(128,1,1),output_shapes=[q.shape,q.shape],output_dtypes=[dt,dt])
print("dq kernel",tm(a),"dkv kernel",tm(b))
