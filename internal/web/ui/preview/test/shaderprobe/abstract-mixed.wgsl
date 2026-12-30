// abstract numeric mixing and hex float literals
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main() { let x = 1 + 2.5; d[0] = x * 0x1p3 + 1e-2; }
