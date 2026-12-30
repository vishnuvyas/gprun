// Pointer parameters into storage buffers need the unrestricted_pointer_parameters language feature.
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
fn bump(p: ptr<storage, f32, read_write>) { *p = *p + 1.0; }
@compute @workgroup_size(1)
fn main() { bump(&d[0]); }
