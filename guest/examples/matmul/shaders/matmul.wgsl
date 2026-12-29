// Tiled square matmul: C = A * B, all N x N row-major f32.
// "__N__" is substituted from Go before compilation.
const N: u32 = __N__u;
const TILE: u32 = 16u;

@group(0) @binding(0) var<storage, read>       A: array<f32>;
@group(0) @binding(1) var<storage, read>       B: array<f32>;
@group(0) @binding(2) var<storage, read_write> C: array<f32>;

var<workgroup> tileA: array<f32, 256>; // TILE*TILE
var<workgroup> tileB: array<f32, 256>;

@compute @workgroup_size(16, 16, 1)
fn main(
    @builtin(global_invocation_id) gid: vec3<u32>,
    @builtin(local_invocation_id)  lid: vec3<u32>,
) {
    let row = gid.y;
    let col = gid.x;
    var acc: f32 = 0.0;

    for (var t: u32 = 0u; t < N / TILE; t = t + 1u) {
        tileA[lid.y * TILE + lid.x] = A[row * N + t * TILE + lid.x];
        tileB[lid.y * TILE + lid.x] = B[(t * TILE + lid.y) * N + col];
        workgroupBarrier();
        for (var k: u32 = 0u; k < TILE; k = k + 1u) {
            acc = acc + tileA[lid.y * TILE + k] * tileB[k * TILE + lid.x];
        }
        workgroupBarrier();
    }
    C[row * N + col] = acc;
}
