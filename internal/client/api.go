// Package client is the gpurun worker: it dials the server, announces its capabilities, and
// runs the jobs the server offers (DIST.md).
package client

import (
	"crypto/tls"
	"log/slog"
	"time"

	"google.golang.org/grpc"

	"gpurun/internal/gpu"
)

// Config configures Run. Zero values take the documented defaults.
type Config struct {
	ServerAddr string      // host:port (required unless DialOptions supplies the transport)
	Token      string      // worker token
	TLS        *tls.Config // nil with Insecure=false: system-roots TLS
	Insecure   bool        // plaintext (no TLS); token still sent

	Name       string            // default hostname
	WorkDir    string            // default ~/.gpurun/worker: worker-id, blobs/, jobs/, logs
	MaxJobs    int               // Deprecated alias for CPUSlots (used only when CPUSlots == 0)
	Labels     map[string]string // announced capabilities labels
	CacheBytes int64             // local blob cache cap (default 20 GiB)
	FinishJobs bool              // on shutdown wait for running jobs instead of cancelling them
	// WasmCacheDir holds wazero's compiled-code cache (default <WorkDir>/wasm-cache). Several
	// workers on one host may share a directory.
	WasmCacheDir string
	NoGPU        bool // alias for GPUSlots "none": CPU-only worker, never opens a GPU

	// Slots (DIST.md section 10). CPUSlots is the number of CPU slots the worker advertises: 0 =
	// auto (node.DefaultCPUSlots(ReserveCores): one per logical core the Go runtime may use, which
	// honours a container's cgroup CPU limit), N > 0 = exactly N (it may exceed the core count).
	// ReserveCores is subtracted from the automatic count only. GPUSlots selects which GPU adapters
	// get a slot: "" or "auto" (every non-software adapter), "none", or adapter indices "0,2".
	CPUSlots     int
	ReserveCores int
	GPUSlots     string

	// Shares maps LOGICAL share names to local directories (`--share NAME=/path`). Inputs that
	// point at a share are read in place, read-only; only the names are announced to the server.
	Shares map[string]string

	// Lazy inputs (DIST.md section 10). Zero values take the defaults.
	NoLazy           bool          // never serve an input lazily (LAZY_ON requests stream instead)
	LazyMinSize      int64         // LAZY_AUTO inputs of at least this many bytes are lazy (0: never automatically)
	LazyBlockSize    int64         // cache block size, a multiple of 1 MiB (default 4 MiB)
	LazyParallel     int           // concurrent range streams per worker (default 4)
	LazyReadAhead    int64         // bytes prefetched after sequential reads (0: default 16 MiB; <0: off)
	LazyFill         bool          // fetch the rest of a lazy input in the background while a job holds it
	LazyStallTimeout time.Duration // abort a range stream that delivers nothing for this long (default 2m)
	// Retry budget of a block fetch (defaults: the staging policy, 1s doubling to 30s, 12 failures).
	LazyRetryMin, LazyRetryMax time.Duration
	LazyMaxFails               int

	// GPUs enumerates adapters and opens one Device per GPU slot (once per process; the device is
	// reused by the successive jobs that hold that slot). Default: gpu.WGPUProvider, or, when
	// NewDevice is set, a single-adapter provider around it. Tests pass a *gpu.FakeProvider.
	GPUs gpu.Provider
	// NewDevice creates the one GPU device of a single-GPU worker. Kept for compatibility; GPUs
	// takes precedence.
	NewDevice func() (gpu.Device, error)

	// DialOptions are appended to the gRPC dial options (tests: bufconn dialer + insecure creds).
	DialOptions []grpc.DialOption
	// ReconnectMin/Max bound the exponential reconnect backoff (defaults 1s / 60s, with jitter).
	ReconnectMin, ReconnectMax int // milliseconds

	Version string // announced; default "dev"
	Logger  *slog.Logger

	// Additive tuning knobs (zero = default).
	OutputPollInterval time.Duration // how often /out is measured against max_output_bytes (default 5s)
	EventQueueSize     int           // per-job live event queue bound (default 8192)
	ShutdownGrace      time.Duration // with !FinishJobs: how long jobs get to stop (checkpoint-capable ones) or be cancelled (default 2m)
	// StopUploadWait is how long a job stopped for migration waits for its final checkpoint to be
	// uploaded before reporting its result (default 10m).
	StopUploadWait   time.Duration
	ProgressInterval time.Duration // how often a running job's live ETA is reported to the server (default 15s)
	HealthInterval   time.Duration // how often the host's health is sampled for the server's dashboard (default 10s)
}

// The implemented API (see stub.go):
//
//	func Run(ctx context.Context, cfg Config) error
//	    Connects (and reconnects with backoff) until ctx is cancelled, then shuts down gracefully
//	    (Goodbye, cancel or finish jobs per FinishJobs, flush results) and returns nil. Returns an
//	    error only for unrecoverable configuration problems (bad work dir, auth permanently rejected
//	    is NOT unrecoverable: keep retrying with the max backoff and log it).
