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
	MaxJobs    int               // concurrent jobs (default 1)
	Labels     map[string]string // announced capabilities labels
	CacheBytes int64             // local blob cache cap (default 20 GiB)
	FinishJobs bool              // on shutdown wait for running jobs instead of cancelling them
	NoGPU      bool              // CPU-only worker: never create a device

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

	// NewDevice creates the GPU device used by jobs (called once per process, reused by every
	// job). Default gpu.NewWGPU. Tests pass a func returning gpu.NewFake().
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
	ShutdownGrace      time.Duration // with !FinishJobs: how long cancelled jobs get to wind down (default 2m)
}

// The implemented API (see stub.go):
//
//	func Run(ctx context.Context, cfg Config) error
//	    Connects (and reconnects with backoff) until ctx is cancelled, then shuts down gracefully
//	    (Goodbye, cancel or finish jobs per FinishJobs, flush results) and returns nil. Returns an
//	    error only for unrecoverable configuration problems (bad work dir, auth permanently rejected
//	    is NOT unrecoverable: keep retrying with the max backoff and log it).
