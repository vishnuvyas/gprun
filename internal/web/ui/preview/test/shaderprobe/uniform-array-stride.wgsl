// Arrays in uniform address space need a 16-byte stride: array<f32,4> is invalid there.
struct U { a: array<f32, 4> };
@group(0) @binding(0) var<uniform> u: U;
@group(0) @binding(1) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main() { d[0] = u.a[1]; }
