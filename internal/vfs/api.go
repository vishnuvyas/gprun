// Package vfs builds the guest's virtual filesystem (DIST.md §2): /in (inputs), /out (results),
// /tmp, and the synthesized /job/spec.json and /node/info.json, as WASI mounts for the runner.
// The package itself is mounted at /pkg by the runner; Layout.FS adds the rest.
package vfs

import (
	"encoding/json"
	"time"

	"github.com/tetratelabs/wazero"

	"gpurun/internal/blobs"
)

// Limits mirrors the per-job limits shown to the guest.
type Limits struct {
	TimeoutSeconds          uint32 `json:"timeout_seconds"`
	HeartbeatTimeoutSeconds uint32 `json:"heartbeat_timeout_seconds"`
	MaxOutputBytes          uint64 `json:"max_output_bytes"`
}

// JobDoc is the content of /job/spec.json (JSON, indented, trailing newline).
type JobDoc struct {
	JobID     string            `json:"job_id"` // "local" for gpurun run
	Name      string            `json:"name"`
	Attempt   int               `json:"attempt"`
	Args      []string          `json:"args"`
	Params    map[string]string `json:"params"`
	Labels    map[string]string `json:"labels"`
	Submitter string            `json:"submitter"`
	Limits    Limits            `json:"limits"`
	Inputs    []string          `json:"inputs"` // paths under /in, sorted
	// Resume is set when this attempt starts from a checkpoint (DIST.md section 14): /ckpt then holds
	// that checkpoint's files. Absent on a fresh start (and /ckpt is empty).
	Resume *ResumeDoc `json:"resume,omitempty"`
	// Checkpoint tells the guest what checkpointing it gets; absent when the package does not support it.
	Checkpoint *CheckpointDoc `json:"checkpoint,omitempty"`
}

// ResumeDoc is /job/spec.json "resume".
type ResumeDoc struct {
	CheckpointID string          `json:"checkpoint_id"`
	Seq          uint64          `json:"seq"`
	Step         uint64          `json:"step"`
	Meta         json.RawMessage `json:"meta,omitempty"`
}

// CheckpointDoc is /job/spec.json "checkpoint".
type CheckpointDoc struct {
	MaxBytes           uint64 `json:"max_bytes"`
	MinIntervalSeconds uint32 `json:"min_interval_seconds"`
	EverySeconds       uint32 `json:"every_seconds,omitempty"`
}

// GPUDoc describes the GPU in NodeDoc.
type GPUDoc struct {
	// Index is the adapter index of the GPU slot this job holds (what `--gpu-slots` selects).
	Index                      int    `json:"index"`
	Name                       string `json:"name"`
	Vendor                     string `json:"vendor"`
	Backend                    string `json:"backend"`
	DeviceType                 string `json:"device_type"`
	Driver                     string `json:"driver"`
	MaxBufferSize              uint64 `json:"max_buffer_size"`
	MaxStorageBindingSize      uint64 `json:"max_storage_binding_size"`
	MaxInvocationsPerWorkgroup uint32 `json:"max_invocations_per_workgroup"`
}

// NodeDoc is the content of /node/info.json.
type NodeDoc struct {
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	CPUCores uint32 `json:"cpu_cores"` // cores of the machine
	// CPUSlots is how many CPU slots this job reserved on the worker (job requirements.cpu_slots,
	// default 1); CPUSlotIDs are their ids in the worker's slot table. Accounting only: the guest
	// is not pinned to those cores.
	CPUSlots    uint32            `json:"cpu_slots"`
	CPUSlotIDs  []int             `json:"cpu_slot_ids"`
	MemoryBytes uint64            `json:"memory_bytes"`
	GPU         *GPUDoc           `json:"gpu"` // null when the job holds no GPU slot
	ABIVersion  uint32            `json:"abi_version"`
	Version     string            `json:"version"`
	Labels      map[string]string `json:"labels"`
}

// Input is one input file to stage at /in/<Path>: a blob from Spec.Store, or (Source set) a file
// that already exists on the host, typically on a shared file share.
type Input struct {
	Path   string // relative, slash-separated, validated (no "", ".", "..", absolute, NUL, backslash)
	Digest string // blob digest; ignored when Source is set

	// Source, if set, is the absolute host path of a regular file (the caller has already resolved
	// and verified it, e.g. shares.Set.Resolve). It is exposed at /in/<Path> without copying: a
	// symlink in the staged directory (the guest mount is read-only, so the guest can neither write
	// through it nor create links of its own); if the symlink cannot be created the file is copied
	// and Layout.Staged reports mode "copy". The share itself is never written to.
	Source string

	// Lazy, if set, is the content of the input: /in/<Path> is a regular read-only file of
	// Lazy.Size() bytes whose reads go to Lazy.ReadAt (they may block while bytes are fetched). An
	// empty placeholder is staged on disk for the directory structure; Layout.Staged reports mode
	// "lazy". The caller owns Lazy and its lifecycle.
	Lazy LazyFile
}

// StagedInput reports how one input was placed in /in.
type StagedInput struct {
	Path  string
	Mode  string // "link" (hardlink from the blob store), "copy", or "symlink" (Source)
	Bytes int64  // bytes copied (copy mode), else 0
}

// Spec describes the filesystem to prepare for one run.
type Spec struct {
	// Dir is a fresh scratch directory owned by the Layout: it creates Dir/in, Dir/out, Dir/tmp
	// (unless Local* are set) and Close removes everything it created.
	Dir    string
	Job    JobDoc
	Node   NodeDoc
	Inputs []Input     // remote mode: staged from Store with hardlinks (copy fallback)
	Store  blobs.Store // required when Inputs is non-empty

	// Local mode (gpurun run --in/--out): existing directories used as /in (read-only) and
	// /out (read-write) instead of staging. Either may be empty (then /in is an empty dir
	// and /out is created under Dir). Inputs must be empty in local mode.
	LocalIn  string
	LocalOut string

	// CkptFiles pre-populate /ckpt (a resume): each is copied (never linked: the guest modifies its
	// files) from CkptStore. /ckpt exists, empty, for every run otherwise.
	CkptFiles []CkptFile
	CkptStore blobs.Store
}

// CkptFile is one file of the checkpoint being resumed.
type CkptFile struct {
	Path   string // relative to /ckpt, validated like an input path
	Digest string
}

// Output is one collected result file.
type Output struct {
	Path   string // relative to /out, slash-separated
	Size   int64
	Digest string
	Abs    string // absolute path on the host
}

// CollectLimits bound what Collect accepts.
type CollectLimits struct {
	MaxBytes uint64 // total size; 0 = unlimited
	MaxFiles int    // 0 = 100000
}

// Layout is a prepared guest filesystem. Implemented by the vfs owner (see stub.go).
//
//	func Prepare(s Spec) (*Layout, error)
//	func (l *Layout) FS(fc wazero.FSConfig) wazero.FSConfig      // matches runner.Config.FS
//	func (l *Layout) OutDir() string                             // host path of /out
//	func (l *Layout) Collect(lim CollectLimits) ([]Output, error)
//	func (l *Layout) WatchOutput(ctx, maxBytes, every, onExceed) // polls /out size until ctx is done
//	func (l *Layout) Close() error
//
// Collect walks /out (sorted), hashing each regular file; symlinks, devices, sockets, names with
// invalid UTF-8 / NUL / backslash, and limit overruns are errors (ErrOutput).

var _ = time.Second
var _ wazero.FSConfig
