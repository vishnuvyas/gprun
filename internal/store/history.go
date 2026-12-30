package store

import (
	"time"

	"gpurun/internal/pb"
)

// RunRecord is one finished (succeeded) run kept for runtime estimation (DIST.md section 15).
type RunRecord struct {
	JobID         string
	Attempt       uint32
	PackageName   string
	PackageDigest string
	WasmSHA256    string
	WorkerClass   string // hardware class the run used ("gpu:Apple M4", "cpu:arm64/10")
	WorkerName    string
	Features      *pb.EtaFeatures
	InputBytes    uint64
	ActiveMs      int64 // guest run time without paused time; queue and staging excluded
	Outcome       string
	StartedAt     time.Time
	FinishedAt    time.Time

	// What was predicted for the run, to measure the estimator (0 = none).
	PriorP50Ms, PriorP80Ms int64
	PriorBasis             string
	PriorN                 int
	// Predicted total active runtime (ms) when the run was 25/50/75 % done (0 = not reached).
	Live [3]int64
}

// HistoryStore is implemented by backends that keep run history. The file backend does not (it is
// deprecated and gets no new features): with it the server estimates from heuristics and hints only.
type HistoryStore interface {
	// AddRun records a finished run (idempotent per job and attempt) and prunes the package's history
	// to the newest keepPerPackage runs, in one transaction.
	AddRun(rec *RunRecord, keepPerPackage int) error
	// LoadRuns returns the newest keepPerPackage runs of every package, oldest first.
	LoadRuns(keepPerPackage int) ([]*RunRecord, error)
}
