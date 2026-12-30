// An override without a default value must be set at pipeline creation; the gpu ABI has no way to set it.
override scale: f32;
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main() { d[0] = scale; }
