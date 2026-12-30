package gpu

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Cooperative pause, stop and checkpoints (DIST.md section 12). The host cannot snapshot a running
// wasm instance, so the guest decides what its state is: it writes the state into /ckpt, calls
// Checkpoint, and after a restart reads it back (Resume says whether it is a restart). The
// host copies /ckpt atomically at Checkpoint, so the guest may keep modifying its files afterwards.
//
// A typical loop:
//
//	if r, ok := gpu.Resume(); ok { load(gpu.CheckpointPath("state")); step = r.Step }
//	for ; step < total; step++ {
//	    doStep()
//	    if gpu.ShouldCheckpoint() || step%1000 == 0 {
//	        save(gpu.CheckpointPath("state"))
//	        gpu.Checkpoint(uint64(step), nil)
//	    }
//	    if gpu.ShouldStop() { gpu.Checkpoint(...); gpu.ExitStopped() }
//	    gpu.Heartbeat(int64(step), int64(total)) // also the pause point
//	}

// CheckpointDir is the guest directory the host snapshots.
const CheckpointDir = "/ckpt"

// ExitCodeStopped is the exit code of a guest that honored ShouldStop (sysexits EX_TEMPFAIL).
const ExitCodeStopped = 75

// Flags is the bitmask Control returns.
type Flags uint32

const (
	// PauseRequested: a pause is requested; the guest blocks at its next host call anyway, so
	// this is informational (for example to flush buffers first).
	PauseRequested Flags = 1 << 0
	// CheckpointRequested: take a checkpoint when convenient. It stays set until the next
	// successful Checkpoint.
	CheckpointRequested Flags = 1 << 1
	// StopRequested: finish the current step, checkpoint and exit with ExitCodeStopped.
	StopRequested Flags = 1 << 2
)

// Control polls the host's signals. It never blocks, not even while a pause is requested.
func Control() Flags { return Flags(controlPoll()) }

// ShouldCheckpoint reports whether the host wants a checkpoint (explicit request, or the
// automatic interval of `submit --checkpoint-every`).
func ShouldCheckpoint() bool { return Control()&CheckpointRequested != 0 }

// ShouldStop reports whether the host asks the guest to checkpoint and exit (migration, eviction).
func ShouldStop() bool { return Control()&StopRequested != 0 }

// PauseIsRequested reports whether a pause is pending.
func PauseIsRequested() bool { return Control()&PauseRequested != 0 }

// ExitStopped exits with ExitCodeStopped: "stopped for migration or eviction; resume me".
func ExitStopped() { os.Exit(ExitCodeStopped) }

// CheckpointPath is the path of name under /ckpt.
func CheckpointPath(name string) string { return filepath.Join(CheckpointDir, name) }

// Checkpoint asks the host to snapshot /ckpt now and returns when the snapshot is durable on the
// worker (uploading to the server happens later, in the background). step is the guest's
// progress counter; meta, if non-nil, is marshalled to JSON and stored with the checkpoint (at
// most 64 KiB). On error nothing was committed and the previous checkpoint is intact; the guest can
// carry on. Close or Sync files you wrote to /ckpt first: Checkpoint copies what is on disk.
func Checkpoint(step uint64, meta any) error {
	var mb []byte
	if meta != nil {
		var err error
		if mb, err = json.Marshal(meta); err != nil {
			return fmt.Errorf("checkpoint meta: %w", err)
		}
	}
	return CheckpointJSON(step, mb)
}

// CheckpointJSON is Checkpoint with ready-made meta JSON (nil or empty = none).
func CheckpointJSON(step uint64, meta []byte) error {
	return errFor("checkpoint_commit", checkpointCommit(int64(step), ptrOf(meta), uint32(len(meta))))
}

// ResumeInfo describes the checkpoint this run starts from.
type ResumeInfo struct {
	CheckpointID string          `json:"checkpoint_id"`
	Seq          uint64          `json:"seq"`  // the checkpoint's sequence number (it keeps growing across restarts)
	Step         uint64          `json:"step"` // the step the guest passed to Checkpoint
	Meta         json.RawMessage `json:"meta"` // the guest's own meta JSON, may be empty
}

var (
	resumeOnce sync.Once
	resumeInfo *ResumeInfo
)

// Resume reports whether this run starts from a checkpoint and, if so, which one. /ckpt then
// holds that checkpoint's files. On a fresh start it returns (nil, false) and /ckpt is empty.
func Resume() (*ResumeInfo, bool) {
	resumeOnce.Do(func() {
		b, err := os.ReadFile("/job/spec.json")
		if err != nil {
			return
		}
		var doc struct {
			Resume *ResumeInfo `json:"resume"`
		}
		if json.Unmarshal(b, &doc) == nil {
			resumeInfo = doc.Resume
		}
	})
	return resumeInfo, resumeInfo != nil
}

const bufferChunk = 4 << 20

// SaveBuffer reads a GPU buffer back (in 4 MiB pieces, so a big buffer does not need a copy as big
// in guest memory) and writes it to /ckpt/<name>, replacing any earlier file atomically.
func SaveBuffer(name string, b *Buffer) error {
	dst := CheckpointPath(name)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	chunk := make([]byte, min(uint64(bufferChunk), b.size))
	for off := uint64(0); off < b.size; {
		n := min(uint64(len(chunk)), b.size-off)
		if err := b.ReadAt(off, chunk[:n]); err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
		if _, err := f.Write(chunk[:n]); err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
		off += n
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// LoadBuffer is the inverse: it uploads /ckpt/<name> into b. The file must be exactly b.Size() bytes.
func LoadBuffer(name string, b *Buffer) error {
	f, err := os.Open(CheckpointPath(name))
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && uint64(st.Size()) != b.size {
		return fmt.Errorf("checkpoint file %s is %d bytes, the buffer is %d", name, st.Size(), b.size)
	}
	chunk := make([]byte, min(uint64(bufferChunk), b.size))
	for off := uint64(0); off < b.size; {
		n := min(uint64(len(chunk)), b.size-off)
		if _, err := io.ReadFull(f, chunk[:n]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("checkpoint file %s is shorter than the buffer", name)
			}
			return err
		}
		if err := b.WriteAt(off, chunk[:n]); err != nil {
			return err
		}
		off += n
	}
	return nil
}
