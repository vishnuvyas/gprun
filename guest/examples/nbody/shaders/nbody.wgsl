// Gravitational N-body, kick-drift-kick leapfrog (velocity Verlet), G = 1.
// pos[i] = (x, y, z, mass), vel[i] = (vx, vy, vz, 0), acc[i] = (ax, ay, az, 0).
// Per step: drift (half kick + drift), then accel (new acceleration + half kick).
struct Params { dt: f32, eps2: f32, n: u32, kick: f32 }

@group(0) @binding(0) var<storage, read_write> pos: array<vec4<f32>>;
@group(0) @binding(1) var<storage, read_write> vel: array<vec4<f32>>;
@group(0) @binding(2) var<storage, read_write> acc: array<vec4<f32>>;
@group(0) @binding(3) var<uniform> params: Params;

const WG: u32 = 128u;

// x += (v + a*dt/2)*dt ; v += a*dt/2
@compute @workgroup_size(128, 1, 1)
fn drift(@builtin(global_invocation_id) gid: vec3<u32>) {
    let i = gid.x;
    if (i >= params.n) { return; }
    let hv = vel[i].xyz + 0.5 * params.dt * acc[i].xyz;
    vel[i] = vec4<f32>(hv, 0.0);
    let p = pos[i];
    pos[i] = vec4<f32>(p.xyz + hv * params.dt, p.w);
}

var<workgroup> tile: array<vec4<f32>, 128>;

// a_i = sum_j m_j (x_j - x_i) / (|d|^2 + eps2)^1.5 ; v_i += kick * a_i * dt
// (kick = 0.5 for a normal step, 0 for the initial acceleration pass)
@compute @workgroup_size(128, 1, 1)
fn accel(@builtin(global_invocation_id) gid: vec3<u32>, @builtin(local_invocation_id) lid: vec3<u32>) {
    let i = gid.x;
    var pi = vec4<f32>(0.0);
    if (i < params.n) { pi = pos[i]; }
    var a = vec3<f32>(0.0);
    let ntiles = (params.n + WG - 1u) / WG;
    for (var t: u32 = 0u; t < ntiles; t = t + 1u) {
        let j = t * WG + lid.x;
        var pj = vec4<f32>(0.0); // mass 0 => no contribution
        if (j < params.n) { pj = pos[j]; }
        tile[lid.x] = pj;
        workgroupBarrier();
        for (var k: u32 = 0u; k < WG; k = k + 1u) {
            let q = tile[k];
            let d = q.xyz - pi.xyz;
            let r2 = dot(d, d) + params.eps2;
            let inv = inverseSqrt(r2);
            a = a + d * (q.w * inv * inv * inv);
        }
        workgroupBarrier();
    }
    if (i < params.n) {
        acc[i] = vec4<f32>(a, 0.0);
        let v = vel[i];
        vel[i] = vec4<f32>(v.xyz + params.kick * params.dt * a, 0.0);
    }
}
