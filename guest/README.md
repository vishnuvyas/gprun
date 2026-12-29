# gpurun guests

A guest is a Go program built with `GOOS=wasip1 GOARCH=wasm` that imports `gpurun/guest/gpu` (stdlib only).
1. Put WGSL in `shaders/`; load with `gpu.LoadShader("x.wgsl", "__N__", "1024")` (reads `/pkg/shaders/x.wgsl`, optional text substitution).
2. `gpu.NewPipeline(shader, "entry")`, `gpu.NewBufferFrom(slice, gpu.UsageStorage|UsageUniform)`, `gpu.NewBufferN(n)`.
3. `gpu.Dispatch(p, gpu.Binds(a, b, c), x, y, z)` only records work; `gpu.Sync()`, `Buffer.Read`, `gpu.ReadSlice[T]` flush and block.
4. Pipelines use auto layout: bind exactly the `@binding` slots the entry point uses (use `[]gpu.Bind{{Slot: 3, Buffer: b}}`).
5. Errors are `*gpu.Error` including the host `last_error` text. Exit non-zero (`os.Exit(1)`) to fail the run.
6. Each example in `examples/<name>/` has main.go, shaders/, manifest.json, build.sh.
7. `examples/<name>/build.sh` stages `guest/dist/<name>/` (main.wasm + shaders + manifest.json).
8. Then: `gpurun pack guest/dist/<name> <name>.tar && gpurun run <name>.tar [-- extra args]`.
9. Examples: matmul (tiled, CPU verify), mlp (784-512-256-10 chained kernels), nbody (leapfrog, N=4096).
10. `go vet ./guest/...` works on host (non-wasm stubs); example programs need GOOS=wasip1.

## Heartbeats (required)
The host kills a guest (exit 125) that shows no sign of life for `heartbeat_timeout_seconds` (manifest
`limits`, default 300). Signs of life: `gpu.Heartbeat(step, total)` calls (the same call from CPU-only phases and
GPU phases), or the GPU completing submitted work (so waiting on a long backlog is fine, but a single kernel
longer than the limit needs a bigger limit). GPU calls that complete nothing do not count. Put it inside long CPU loops (see the CPU verification
loops in `examples/*`). It is cheap, so calling it once per outer-loop iteration is fine.
