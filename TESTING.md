# Testing

    make test            # go test ./...  (no race detector; internal/gpu needs a real GPU)
    make test-race       # everything except internal/gpu and bench/, under -race, one go test run

`make test-race` runs `go test -race -timeout 45m -p 2 -skip TestRealGPUInfo` over
`./cmd/... ./internal/... ./guest/...` minus `internal/gpu`. It needs loopback sockets (the e2e and
client tests start in-process servers); without them those tests skip or fail.

## How long it takes (Apple M-series, 10 cores, idle machine)

One package at a time (`-p 1`), wall time: `cmd/gpurun` ~12 min (the multi-process end-to-end
suite: guests that run for tens of seconds on purpose, so that migration, pause and crash tests have
a window to act in), `internal/runner` ~3 min, `internal/abi` ~1.5 min (compiling guests), then
`internal/client` ~45 s, `internal/server` ~40 s, `internal/vfs` ~25 s; every other package is under
15 s. `make test-race` (`-p 2`) measured 12 minutes wall for the whole suite, which is cmd/gpurun's time
plus a little: that one package is the critical path.

Go's default 10 minute per-binary timeout is not enough for `cmd/gpurun` under -race, which is why
the Makefile passes `-timeout 45m` (the timeout lives in the Make target, not in the tests).

## Single packages

    make test-race RACE_PKGS=./internal/client                       # one package
    make test-race RACE_PKGS=./internal/client RACE_FLAGS='-count=5' # repeated
    go test -race -timeout 45m -run TestE2EMigrate -v ./cmd/gpurun   # a subset, with per-test times

Use `-v` to see which tests are slow (`--- PASS: Name (12.3s)`).

## Writing tests that stay green under load

* Wait on events (channels, gates in fake sources/servers, `waitFor`-style polls of a condition),
  never on `time.Sleep`. A negative assertion ("nothing happened") may sleep, a positive one may not.
* Do not assert upper bounds on wall time. A hang is reported by the go test timeout with every
  goroutine's stack, which is more useful than a tuned deadline.
* To force an interleaving, add a small unexported hook to the product code (see `Cache.removeAll`
  in `internal/blockcache`) instead of hoping a sleep lands in the window.
* A guest that does CPU-bound work for longer than its heartbeat limit must call `heartbeat`.
