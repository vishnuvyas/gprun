// atomics need read_write storage
@group(0) @binding(0) var<storage, read> d: array<atomic<u32>>;
@compute @workgroup_size(1)
fn main() { let x = atomicLoad(&d[0]); }
