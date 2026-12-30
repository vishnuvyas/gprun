// Barrier after a loop whose trip count comes from a storage load (non-uniform per the analysis).
@group(0) @binding(0) var<storage, read_write> d: array<u32>;
var<workgroup> t: array<u32, 64>;
@compute @workgroup_size(64)
fn main(@builtin(local_invocation_index) li: u32) {
    var n = d[li];
    for (var i = 0u; i < n; i++) { t[li] += 1u; }
    workgroupBarrier();
    d[li] = t[(li + 1u) % 64u];
}
