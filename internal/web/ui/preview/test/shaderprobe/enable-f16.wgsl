// f16 needs the shader-f16 device feature (not requested by the runtime, as the native host does not either).
enable f16;
@group(0) @binding(0) var<storage, read_write> d: array<f16>;
@compute @workgroup_size(1)
fn main() { d[0] = 1.0h; }
