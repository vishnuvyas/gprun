#!/bin/sh
# Entrypoint of the gpurun-vulkan image: `docker run IMAGE <gpurun args>` runs gpurun; `vk-info`
# prints which Vulkan device would be used. Tunes the software Vulkan driver (lavapipe, which is
# Mesa's llvmpipe behind the Vulkan API) unless the operator already did; real GPUs ignore all of it.
set -eu

# LP_NUM_THREADS: lavapipe's rasteriser thread count. Mesa takes it from the CPUs visible to the
# process (affinity), not from the cgroup quota, so `docker run --cpus=2` on a 64-core host would
# start 64 threads. Use min(visible CPUs, ceil(quota)).
if [ -z "${LP_NUM_THREADS:-}" ]; then
    n=$(nproc 2>/dev/null || echo 1)
    q=""
    if [ -r /sys/fs/cgroup/cpu.max ]; then                       # cgroup v2: "max 100000" or "200000 100000"
        read -r quota period < /sys/fs/cgroup/cpu.max || true
        [ "${quota:-max}" != max ] && q=$(( (quota + period - 1) / period ))
    elif [ -r /sys/fs/cgroup/cpu/cpu.cfs_quota_us ]; then        # cgroup v1
        quota=$(cat /sys/fs/cgroup/cpu/cpu.cfs_quota_us); period=$(cat /sys/fs/cgroup/cpu/cpu.cfs_period_us)
        [ "$quota" -gt 0 ] && q=$(( (quota + period - 1) / period ))
    fi
    if [ -n "$q" ] && [ "$q" -lt "$n" ]; then n=$q; fi
    [ "$n" -ge 1 ] || n=1
    export LP_NUM_THREADS=$n
fi

# GPURUN_LLVMPIPE_AVX512=1 -> LP_NATIVE_VECTOR_WIDTH=512: llvmpipe/lavapipe's vector width knob
# (gallivm; the default is 256, i.e. AVX2, even on AVX-512 CPUs). Opt-in: 512-bit code can lower
# the clock on some CPUs, and it is only useful on a CPU that has avx512f.
if [ "${GPURUN_LLVMPIPE_AVX512:-}" = 1 ] && [ -z "${LP_NATIVE_VECTOR_WIDTH:-}" ]; then
    export LP_NATIVE_VECTOR_WIDTH=512
fi

# Mesa's WSI probing complains when this is unset (headless container: harmless otherwise).
if [ -z "${XDG_RUNTIME_DIR:-}" ]; then
    export XDG_RUNTIME_DIR=/tmp/xdg-runtime
    mkdir -p -m 700 "$XDG_RUNTIME_DIR" 2>/dev/null || true
fi

if [ "${1:-}" = vk-info ]; then
    echo "LP_NUM_THREADS=$LP_NUM_THREADS"
    echo "LP_NATIVE_VECTOR_WIDTH=${LP_NATIVE_VECTOR_WIDTH:-<unset: driver default, 256 on x86 with AVX2>}"
    echo "cpu vector features: $(grep -m1 -owE 'avx512f|avx2|neon|asimd|sse4_2' /proc/cpuinfo | sort -u | tr '\n' ' ')"
    echo "Vulkan ICDs: $(ls /usr/share/vulkan/icd.d /etc/vulkan/icd.d 2>/dev/null | grep -v ':$' | tr '\n' ' ')"
    echo
    err=$(mktemp)
    out=$(gpurun client --server 127.0.0.1:1 --list-gpus 2>"$err") || { cat "$err"; exit 1; }
    echo "$out"
    echo
    echo "$out" | awk '
        NR > 1 && NF >= 4 { n++; if (n == 1) first = $0; if ($2 != "cpu" && !real) real = $0 }
        END {
            if (real)  { print "first real GPU (--gpu-slots auto gives every real GPU a slot): " real }
            else if (n) { print "no real GPU: only a software device (type cpu) exists."
                          print "  --gpu-slots 0 gives it the one slot: " first
                          print "  --gpu-slots auto (the default) gives software devices no slot." }
            else print "no Vulkan adapter found (is libvulkan.so.1 / an ICD present?)"
        }'
    exit 0
fi
exec gpurun "$@"
