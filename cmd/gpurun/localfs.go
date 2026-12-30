package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gpurun/internal/gpu"
	"gpurun/internal/node"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
	"gpurun/internal/vfs"
)

// prepareLocalFS builds the guest filesystem for `gpurun run`: /in (an existing directory or an
// empty one), /out (an existing/created directory or a temporary one), /tmp, /job/spec.json
// and /node/info.json. Close removes only what it created (never --in or --out).
func prepareLocalFS(p *pkg.Package, dev gpu.Device, args []string, opts runOptions, lck *localCkpt) (*localFS, error) {
	in, out := opts.In, opts.Out
	var inputs []string
	if in != "" {
		abs, err := filepath.Abs(in)
		if err != nil {
			return nil, err
		}
		in = abs
		st, err := os.Stat(in)
		if err != nil {
			return nil, fmt.Errorf("--in: %w", err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("--in: %s is not a directory", in)
		}
		_ = filepath.WalkDir(in, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if rel, e := filepath.Rel(in, path); e == nil {
					inputs = append(inputs, filepath.ToSlash(rel))
				}
			}
			return nil
		})
		sort.Strings(inputs)
	}
	if out != "" {
		abs, err := filepath.Abs(out)
		if err != nil {
			return nil, err
		}
		out = abs
		if err := os.MkdirAll(out, 0o755); err != nil {
			return nil, fmt.Errorf("--out: %w", err)
		}
	}
	scratch, err := os.MkdirTemp("", "gpurun-run-*")
	if err != nil {
		return nil, err
	}
	caps := node.Capabilities(dev, node.Options{Version: version})
	lim := p.Manifest.Limits
	hb := uint32(lim.HeartbeatTimeoutSeconds)
	if opts.HeartbeatTimeout > 0 {
		hb = uint32(opts.HeartbeatTimeout.Seconds())
	}
	params := opts.Params
	if params == nil {
		params = map[string]string{}
	}
	if args == nil {
		args = []string{}
	}
	if inputs == nil {
		inputs = []string{}
	}
	jobDoc := vfs.JobDoc{
		JobID: "local", Name: p.Manifest.Name, Attempt: 1, Args: args, Params: params,
		Labels: map[string]string{}, Submitter: submitterName(),
		Limits: vfs.Limits{TimeoutSeconds: uint32(lim.TimeoutSeconds), HeartbeatTimeoutSeconds: hb},
		Inputs: inputs,
	}
	if lck != nil {
		jobDoc.Checkpoint = &vfs.CheckpointDoc{MaxBytes: lck.maxBytes, MinIntervalSeconds: uint32(p.Manifest.Checkpoint.MinIntervalSeconds),
			EverySeconds: uint32(opts.CkptEvery / time.Second)}
	}
	ckFiles, resumeDoc := lck.vfsResume()
	jobDoc.Resume = resumeDoc
	spec := vfs.Spec{
		Dir:      scratch,
		Job:      jobDoc,
		Node:     capsToNodeDoc(caps),
		LocalIn:  in,
		LocalOut: out,
	}
	if lck != nil {
		spec.CkptFiles, spec.CkptStore = ckFiles, lck.store
	}
	layout, err := vfs.Prepare(spec)
	if err != nil {
		os.RemoveAll(scratch)
		return nil, err
	}
	return &localFS{Layout: layout, scratch: scratch}, nil
}

// localFS is a vfs.Layout plus the scratch directory that holds it.
type localFS struct {
	*vfs.Layout
	scratch string
}

func (l *localFS) Close() error {
	err := l.Layout.Close()
	if e := os.RemoveAll(l.scratch); err == nil {
		err = e
	}
	return err
}

func capsToNodeDoc(c *pb.Capabilities) vfs.NodeDoc {
	d := vfs.NodeDoc{
		Name: c.GetHostname(), Hostname: c.GetHostname(), OS: c.GetOs(), Arch: c.GetArch(),
		CPUCores: c.GetTotal().GetCpuCores(), MemoryBytes: c.GetTotal().GetMemoryBytes(),
		ABIVersion: c.GetAbiVersion(), Version: c.GetVersion(), Labels: c.GetLabels(),
		CPUSlots: 1, CPUSlotIDs: []int{0}, // a local run is one job on one core's worth of slot
	}
	if d.Labels == nil {
		d.Labels = map[string]string{}
	}
	if g := c.GetGpu(); g != nil {
		d.GPU = &vfs.GPUDoc{
			Name: g.GetName(), Vendor: g.GetVendor(), Backend: g.GetBackend(), DeviceType: g.GetDeviceType(), Driver: g.GetDriver(),
			MaxBufferSize: g.GetMaxBufferSize(), MaxStorageBindingSize: g.GetMaxStorageBindingSize(),
			MaxInvocationsPerWorkgroup: g.GetMaxInvocationsPerWorkgroup(),
		}
	}
	return d
}
