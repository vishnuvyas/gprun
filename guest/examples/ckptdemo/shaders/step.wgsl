struct P {
    n: u32,
    a: f32,
    b: f32,
    pad: u32,
};

@group(0) @binding(0) var<storage, read_write> x: array<f32>;
@group(0) @binding(1) var<uniform> p: P;

@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) g: vec3<u32>) {
    if (g.x < p.n) {
        x[g.x] = x[g.x] * p.a + p.b * f32(g.x % 13u);
    }
}
