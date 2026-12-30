// Package server is the gpurun coordination server (DIST.md): worker registry and scheduler
// (Coordinator), job API (Jobs), and blob store (Blobs), with persistence under DataDir.
package server

import (
	"crypto/tls"
	"log/slog"
	"time"
)

// Config configures a Server. Zero values take the documented defaults.
type Config struct {
	DataDir string // required: the database (gpurun.db) or jobs/, and blobs/, live here

	Store  string // "sqlite" (default) or "files" (deprecated)
	DBPath string // SQLite file; default <DataDir>/gpurun.db
	// DBSynchronous is SQLite's synchronous level: "FULL" (default; every commit is fsynced, safe
	// against power loss) or "NORMAL" (survives a process crash, may lose the newest commits on
	// power loss).
	DBSynchronous string

	WorkerToken string // required unless AllowNoAuth
	SubmitToken string // required unless AllowNoAuth
	AllowNoAuth bool   // tests / loopback only: accept unauthenticated calls with every role
	// ViewToken is an optional third token that may only view the web dashboard (it grants nothing
	// on the gRPC services). The submit token may view as well; the worker token may not.
	ViewToken string

	TLS *tls.Config // nil = plaintext

	StatusInterval        time.Duration // announced to workers (default 15s)
	ReconnectGrace        time.Duration // orphaned RUNNING job wait (default 15m)
	RejectCooldown        time.Duration // don't re-offer a rejected job to the same worker (default 30s)
	MaxAttempts           int           // default for JobLimits.max_attempts (default 3)
	DefaultMaxOutputBytes uint64        // default 4 GiB
	KeepWeeks             int           // finished-job retention (default 12; 0 = forever)
	HistoryKeep           int           // run-history entries kept per package for runtime estimates (default 200)
	SJFTiebreak           bool          // among equal priorities, offer jobs with a shorter estimated runtime first (DIST.md section 15)

	Logger *slog.Logger // default: discard
	Now    func() time.Time
}

// The implemented API (see stub.go for the signatures):
//
//	func New(cfg Config) (*Server, error)           // opens/recovers state under DataDir
//	func (s *Server) Register(gs *grpc.Server)      // Coordinator + Jobs + Blobs (tests use bufconn)
//	func (s *Server) GRPCOptions() []grpc.ServerOption // auth interceptors, TLS creds, keepalive, max msg size
//	func (s *Server) Serve(ctx context.Context, lis net.Listener) error // builds a grpc.Server from
//	                                                // GRPCOptions, serves until ctx is done, then GracefulStop
//	func (s *Server) Close() error                  // flush state, stop timers
