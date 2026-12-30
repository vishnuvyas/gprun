// Package pkg reads, writes and exposes gpurun packages (.tar files).
package pkg

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"strings"
)

const (
	DefaultMaxMemoryPages = 16384 // 1 GiB
	// DefaultTimeoutSeconds: 0 means no overall wall-clock limit (jobs may run for hours).
	DefaultTimeoutSeconds = 0
	// DefaultHeartbeatTimeoutSeconds: a GPU guest must call heartbeat at least this often.
	DefaultHeartbeatTimeoutSeconds = 300
	// MaxMemoryPagesCap is the wasm32 maximum (4 GiB).
	MaxMemoryPagesCap = 65536
	// DefaultMaxCheckpointBytes is the /ckpt size limit when the manifest and the job set none.
	DefaultMaxCheckpointBytes = 1 << 30
	ManifestName              = "manifest.json"
)

// Limits are resource limits for a run. Zero values are replaced by defaults.
type Limits struct {
	MaxMemoryPages int `json:"max_memory_pages"`
	// TimeoutSeconds is an optional cap on total wall-clock time; 0 (default) = unlimited.
	TimeoutSeconds int `json:"timeout_seconds"`
	// HeartbeatTimeoutSeconds: the host terminates the guest if it goes this long without
	// calling the heartbeat import (measured from guest start, reset by each heartbeat).
	HeartbeatTimeoutSeconds int `json:"heartbeat_timeout_seconds"`
	// MaxCheckpointBytes caps the total size of the files in /ckpt at checkpoint_commit (DIST.md section 14); 0 = DefaultMaxCheckpointBytes. A job spec can override it.
	MaxCheckpointBytes int64 `json:"max_checkpoint_bytes"`
}

// Checkpoint is the package's checkpoint capability (DIST.md section 14): a guest that saves its
// state into /ckpt with checkpoint_commit and restores it on start declares `supported`.
type Checkpoint struct {
	Supported bool `json:"supported"`
	// MinIntervalSeconds is the shortest interval at which automatic checkpoints are requested
	// (a checkpoint may be expensive); explicit requests are not limited by it.
	MinIntervalSeconds int `json:"min_interval_seconds"`
}

// EtaHint is the package author's rough model of the active runtime (DIST.md section 15):
// fixed_seconds + seconds_per_input_mib * (input MiB). Either may be 0. It is only used when there
// is no run history for the package; it never overrides measurements.
type EtaHint struct {
	FixedSeconds       float64 `json:"fixed_seconds"`
	SecondsPerInputMiB float64 `json:"seconds_per_input_mib"`
}

// Manifest describes a package.
type Manifest struct {
	Name    string   `json:"name"`
	Version string   `json:"version"`
	Entry   string   `json:"entry"`
	Args    []string `json:"args"`
	Limits  Limits   `json:"limits"`
	// Checkpoint declares support for checkpoint/resume. Absent = unsupported.
	Checkpoint Checkpoint `json:"checkpoint"`
	// EtaHint is an optional runtime hint for the estimator. Absent = none.
	EtaHint *EtaHint `json:"eta_hint,omitempty"`
}

// ParseManifest decodes and validates manifest JSON, applying limit defaults.
func ParseManifest(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("invalid manifest.json: %w", err)
	}
	if m.Name == "" {
		return nil, errors.New("manifest: name is required")
	}
	if m.Entry == "" {
		return nil, errors.New("manifest: entry is required")
	}
	if m.Limits.MaxMemoryPages < 0 || m.Limits.TimeoutSeconds < 0 || m.Limits.HeartbeatTimeoutSeconds < 0 ||
		m.Limits.MaxCheckpointBytes < 0 || m.Checkpoint.MinIntervalSeconds < 0 {
		return nil, errors.New("manifest: limits must not be negative")
	}
	if h := m.EtaHint; h != nil {
		if h.FixedSeconds < 0 || h.SecondsPerInputMiB < 0 || math.IsNaN(h.FixedSeconds) || math.IsNaN(h.SecondsPerInputMiB) ||
			math.IsInf(h.FixedSeconds, 0) || math.IsInf(h.SecondsPerInputMiB, 0) {
			return nil, errors.New("manifest: eta_hint values must be finite and not negative")
		}
		if h.FixedSeconds == 0 && h.SecondsPerInputMiB == 0 {
			m.EtaHint = nil
		}
	}
	if m.Limits.MaxMemoryPages == 0 {
		m.Limits.MaxMemoryPages = DefaultMaxMemoryPages
	}
	if m.Limits.MaxMemoryPages > MaxMemoryPagesCap {
		return nil, fmt.Errorf("manifest: max_memory_pages %d exceeds %d", m.Limits.MaxMemoryPages, MaxMemoryPagesCap)
	}
	if m.Limits.MaxCheckpointBytes == 0 {
		m.Limits.MaxCheckpointBytes = DefaultMaxCheckpointBytes
	}
	if m.Limits.HeartbeatTimeoutSeconds == 0 {
		m.Limits.HeartbeatTimeoutSeconds = DefaultHeartbeatTimeoutSeconds
	}
	e := path.Clean(m.Entry)
	if !validName(e) {
		return nil, fmt.Errorf("manifest: invalid entry path %q", m.Entry)
	}
	m.Entry = e
	return &m, nil
}

// validName reports whether p is a clean, relative, non-escaping slash path.
func validName(p string) bool {
	if p == "" || p == "." || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
