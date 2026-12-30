// dynamic indexing of a function-scope array (let array is not indexable by a runtime value in WGSL)
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main(@builtin(global_invocation_id) g: vec3<u32>) {
    let a = array<f32, 4>(1.0, 2.0, 3.0, 4.0);
    d[0] = a[g.x];
}
