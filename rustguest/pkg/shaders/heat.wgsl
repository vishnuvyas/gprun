// One explicit step of 1-D heat diffusion on a periodic domain.
struct Params {
    n: u32,
    alpha: f32,
    pad0: u32,
    pad1: u32,
};

@group(0) @binding(0) var<uniform> p: Params;
@group(0) @binding(1) var<storage, read> src: array<f32>;
@group(0) @binding(2) var<storage, read_write> dst: array<f32>;

@compute @workgroup_size(256)
fn step(@builtin(global_invocation_id) gid: vec3<u32>) {
    let i = gid.x;
    if (i >= p.n) {
        return;
    }
    let l = select(i - 1u, p.n - 1u, i == 0u);
    let r = select(i + 1u, 0u, i + 1u == p.n);
    dst[i] = src[i] + p.alpha * (src[l] - 2.0 * src[i] + src[r]);
}
