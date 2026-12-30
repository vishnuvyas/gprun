package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/ckpt"
	"gpurun/internal/ctl"
	"gpurun/internal/events"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
	"gpurun/internal/vfs"
)

// Local-mode checkpoints (DIST.md section 14): `gpurun run --ckpt-dir DIR` keeps the same
// artifacts a worker uploads (blobs + manifests) in DIR, so a guest can be developed and tested
// without a server, and `--resume` restarts from the newest checkpoint in DIR.

// localCkpt is the checkpoint state of one local run.
type localCkpt struct {
	dir      string
	store    blobs.Store
	mdir     string
	resume   *ckpt.Manifest // nil: fresh start
	lastSeq  uint64         // newest seq already in dir (new checkpoints continue after it)
	maxBytes uint64
}

// openLocalCkpt validates the options and opens --ckpt-dir. It returns nil when checkpointing is not requested.
func openLocalCkpt(p *pkg.Package, opts runOptions) (*localCkpt, error) {
	if opts.CkptDir == "" {
		if opts.Resume {
			return nil, fmt.Errorf("--resume needs --ckpt-dir")
		}
		if opts.CkptEvery > 0 {
			return nil, fmt.Errorf("--ckpt-every needs --ckpt-dir")
		}
		return nil, nil
	}
	if !p.Manifest.Checkpoint.Supported {
		return nil, fmt.Errorf("--ckpt-dir: the package does not declare checkpoint support (manifest checkpoint.supported)")
	}
	dir, err := filepath.Abs(opts.CkptDir)
	if err != nil {
		return nil, err
	}
	store, err := blobs.Open(filepath.Join(dir, "blobs"))
	if err != nil {
		return nil, fmt.Errorf("--ckpt-dir: %w", err)
	}
	lc := &localCkpt{dir: dir, store: store, mdir: filepath.Join(dir, "manifests"), maxBytes: uint64(p.Manifest.Limits.MaxCheckpointBytes)}
	if ms, _ := ckpt.List(lc.mdir); len(ms) > 0 {
		lc.lastSeq = ms[len(ms)-1].Seq
	}
	if opts.Resume {
		m, err := ckpt.Latest(lc.mdir, store)
		if err != nil {
			return nil, fmt.Errorf("--resume: no usable checkpoint in %s", dir)
		}
		lc.resume = m
	}
	return lc, nil
}

// vfsResume converts the chosen checkpoint for vfs.Prepare.
func (lc *localCkpt) vfsResume() (files []vfs.CkptFile, doc *vfs.ResumeDoc) {
	if lc == nil || lc.resume == nil {
		return nil, nil
	}
	for _, f := range lc.resume.Files {
		files = append(files, vfs.CkptFile{Path: f.Path, Digest: f.Digest})
	}
	return files, &vfs.ResumeDoc{CheckpointID: lc.resume.CheckpointID, Seq: lc.resume.Seq, Step: lc.resume.Step, Meta: lc.resume.Meta}
}

// attach wires the committer, the periodic requester and the control inputs (signals, control
// file) to ctrl. The returned function stops the background work.
func (lc *localCkpt) attach(ctx context.Context, ctrl *ctl.Control, ckptDir string, opts runOptions, rec *events.Recorder, stderr io.Writer) func() {
	var stops []func()
	if lc != nil {
		cm := &ckpt.Committer{
			Dir: ckptDir, Store: lc.store, ManifestDir: lc.mdir, JobID: "local", Attempt: 1, MaxBytes: lc.maxBytes,
			Keep: opts.CkptKeep, ExclusiveStore: true,
			Emit: func(t string, f map[string]any) { rec.Emit(t, f) },
		}
		cm.SetSeq(lc.lastSeq)
		if lc.resume != nil {
			rec.Emit("resume_from", map[string]any{"checkpoint_id": lc.resume.CheckpointID, "checkpoint_seq": lc.resume.Seq,
				"step": lc.resume.Step, "bytes": lc.resume.TotalSize, "files": len(lc.resume.Files)})
			fmt.Fprintf(stderr, "gpurun: resuming from checkpoint %d (step %d) in %s\n", lc.resume.Seq, lc.resume.Step, lc.dir)
		}
		committed := make(chan struct{}, 1)
		cm.OnCommit = func(m *ckpt.Manifest, _ *pb.BlobRef) {
			fmt.Fprintf(stderr, "gpurun: checkpoint %d committed (step %d, %s) -> %s\n", m.Seq, m.Step, humanSize(m.TotalSize), lc.dir)
			select {
			case committed <- struct{}{}:
			default:
			}
		}
		ctrl.SetCommitter(cm.Commit)
		if every := opts.CkptEvery; every > 0 {
			done := make(chan struct{})
			stops = append(stops, func() { close(done) })
			go func() {
				t := time.NewTimer(every)
				defer t.Stop()
				for {
					select {
					case <-done:
						return
					case <-committed:
						if !t.Stop() {
							select {
							case <-t.C:
							default:
							}
						}
						t.Reset(every)
					case <-t.C:
						ctrl.RequestCheckpoint()
						t.Reset(every)
					}
				}
			}()
		}
	}
	stops = append(stops, watchSignals(ctx, ctrl, stderr))
	if opts.ControlFile != "" {
		stops = append(stops, watchControlFile(opts.ControlFile, ctrl, stderr))
	}
	return func() {
		for _, s := range stops {
			s()
		}
	}
}

// applyCommand performs one control command ("pause", "resume", "toggle", "checkpoint", "stop").
func applyCommand(ctrl *ctl.Control, cmd string, stderr io.Writer) {
	switch cmd {
	case "pause":
		fmt.Fprintln(stderr, "gpurun: pausing (the guest blocks at its next host call)")
		ctrl.Pause()
	case "resume":
		fmt.Fprintln(stderr, "gpurun: resuming")
		ctrl.Resume()
	case "toggle":
		if ctrl.State() == ctl.Running {
			applyCommand(ctrl, "pause", stderr)
		} else {
			applyCommand(ctrl, "resume", stderr)
		}
	case "checkpoint":
		fmt.Fprintln(stderr, "gpurun: checkpoint requested (the guest takes it at its next safe point)")
		ctrl.RequestCheckpoint()
	case "stop":
		fmt.Fprintln(stderr, "gpurun: stop requested (the guest should checkpoint and exit 75)")
		ctrl.RequestStop()
	default:
		fmt.Fprintf(stderr, "gpurun: unknown control command %q (pause, resume, toggle, checkpoint, stop)\n", cmd)
	}
}

// watchControlFile polls path every 200 ms; each non-empty line is a command, and the file is
// emptied once read (so `echo pause >> FILE` works repeatedly).
func watchControlFile(path string, ctrl *ctl.Control, stderr io.Writer) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			b, err := os.ReadFile(path)
			if err != nil || len(bytes.TrimSpace(b)) == 0 {
				continue
			}
			if os.Truncate(path, 0) != nil {
				continue
			}
			for _, line := range strings.Split(string(b), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					applyCommand(ctrl, line, stderr)
				}
			}
		}
	}()
	return func() { close(done) }
}
