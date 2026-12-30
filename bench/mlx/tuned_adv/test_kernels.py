import mlx.core as mx, kernels, gpt
mx.random.seed(0)
lg = mx.random.normal((8192,256))*3; y = mx.random.randint(0,256,(8192,))
for dt in (mx.float32, mx.bfloat16):
    l = lg.astype(dt)
    a, ga = mx.value_and_grad(lambda l: gpt.ce_stock(l,y))(l)
    b, gb = mx.value_and_grad(lambda l: kernels.fused_ce(l,y))(l)
    print(dt, a.item(), b.item(), mx.abs(ga.astype(mx.float32)-gb.astype(mx.float32)).max().item(), mx.abs(ga.astype(mx.float32)).max().item())
for dt in (mx.float32, mx.bfloat16):
    x = (mx.random.normal((32,256,256))*2).astype(dt); d = mx.random.normal((32,256,256)).astype(dt)
    w = (1+0.1*mx.random.normal((256,))).astype(dt); b = (0.1*mx.random.normal((256,))).astype(dt)
    c1 = mx.random.normal((32,256,256)); c2 = mx.random.normal((32,256,256))
    def mk(f):
        def L(x,d,w,b):
            s,y = f(x,d,w,b); return (s.astype(mx.float32)*c1 + y.astype(mx.float32)*c2).sum()
        return L
    ra = mx.grad(mk(gpt.add_ln_stock), argnums=(0,1,2,3))(x,d,w,b)
    rb = mx.grad(mk(kernels.fused_add_ln), argnums=(0,1,2,3))(x,d,w,b)
    print(dt, [ (mx.abs(p.astype(mx.float32)-q.astype(mx.float32)).max().item(), mx.abs(p.astype(mx.float32)).max().item()) for p,q in zip(ra,rb)])
    s1,y1 = gpt.add_ln_stock(x,d,w,b); s2,y2 = kernels.fused_add_ln(x,d,w,b)
    print(' fwd', mx.abs(y1.astype(mx.float32)-y2.astype(mx.float32)).max().item())
for dt in (mx.float32, mx.bfloat16):
    h = (mx.random.normal((32,256,1024))*2).astype(dt); c = mx.random.normal(h.shape)
    f=lambda g: (lambda h: (g(h).astype(mx.float32)*c).sum())
    a=mx.grad(f(gpt.gelu_tanh))(h); b=mx.grad(f(kernels.fused_gelu))(h)
    print('gelu', dt, mx.abs(a.astype(mx.float32)-b.astype(mx.float32)).max().item(), mx.abs(gpt.gelu_tanh(h).astype(mx.float32)-kernels.fused_gelu(h).astype(mx.float32)).max().item())
