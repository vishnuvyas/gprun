package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/blockcache"
	"gpurun/internal/ckpt"
	"gpurun/internal/pb"
	"gpurun/internal/shares"
	"gpurun/internal/vfs"
)

// Input sources, in negotiation order (DIST.md §9).
const (
	srcCache  = "cache"  // blob already in the worker's blob cache: no transfer
	srcShared = "shared" // read in place from a shared file share
	srcStream = "stream" // fetched from the server with Blobs.Get, then cached by digest
	// srcLazy (lazy.go): not fetched up front; blocks arrive on first read, see lazy.go.
)

// inputPlan is the negotiated source of one job input.
type inputPlan struct {
	in      *pb.InputFile
	source  string
	abs     string        // srcShared: symlink-free host path (never leaves the worker)
	size    int64         // size of the data
	bytes   int64         // bytes the worker moved/read for this input (stream: fetched; shared: hashed; cache: 0)
	elapsed time.Duration // time spent obtaining/verifying it
	verify  shares.Method // srcShared: how it was verified
	why     string        // why a preferred source was skipped (share unavailable, ...)
	staged  string        // how it was placed in /in: link | symlink | copy | lazy
	lazy    *blockcache.Handle
}

func (p *inputPlan) digest() string { return p.in.GetBlob().GetDigest() }

// planInputs picks a source for every input: cache, else shared (verified), else stream. A shared
// input that cannot be used falls back to streaming when the spec carries a blob; without one the
// job fails with a clear error. Stream inputs are NOT fetched here.
func (w *worker) planInputs(j *job) ([]*inputPlan, error) {
	plans := make([]*inputPlan, 0, len(j.spec.Inputs))
	for _, in := range j.spec.Inputs {
		p := &inputPlan{in: in}
		plans = append(plans, p)
		d := p.digest()
		if d != "" && w.store.Has(d) {
			sz, _ := w.store.Stat(d)
			p.source, p.size = srcCache, sz
			continue
		}
		if sh := in.GetShared(); sh != nil {
			start := time.Now()
			err := w.useShared(j.workCtx, p, sh)
			p.elapsed = time.Since(start)
			if err == nil {
				continue
			}
			if j.workCtx.Err() != nil {
				return nil, j.workCtx.Err()
			}
			p.why = err.Error()
			if d == "" {
				return nil, fmt.Errorf("input %q: shared file %s:%s is unusable (%v) and the job has no uploaded blob to fall back to",
					in.Path, sh.Root, sh.Path, err)
			}
			w.log.Warn("shared input unusable; falling back to streaming", "job", j.key.String(), "input", in.Path,
				"share", sh.Root, "why", p.why)
		}
		if w.wantLazy(in) {
			p.source, p.size = srcLazy, int64(in.Blob.Size)
			continue
		}
		p.source, p.size = srcStream, int64(in.GetBlob().GetSize())
	}
	if err := w.shareIdx.Flush(); err != nil {
		w.log.Warn("saving shares index", "err", err)
	}
	return plans, nil
}

// useShared resolves and verifies a shared input.
func (w *worker) useShared(ctx context.Context, p *inputPlan, sh *pb.SharedPath) error {
	if !w.shares.Has(sh.Root) {
		return fmt.Errorf("share %q is not configured on this worker", sh.Root)
	}
	r, err := w.shares.Resolve(sh.Root, sh.Path)
	if err != nil {
		return err
	}
	res, err := w.shareIdx.Verify(ctx, r, shares.Expect{
		Digest: p.digest(), Size: p.in.GetBlob().GetSize(), Policy: p.in.Verify,
	})
	if err != nil {
		return err
	}
	p.source, p.abs, p.size, p.bytes, p.verify = srcShared, r.Abs, r.Info.Size(), res.Hashed, res.Method
	return nil
}

// fetchStream downloads the package and every stream-sourced input blob (cache hits cause no
// Blobs.Get), retrying transient failures, and records per-input timing in the plans.
func (w *worker) fetchStream(j *job, plans []*inputPlan) error {
	digests := []string{j.spec.Package.Digest}
	if j.resume != nil {
		digests = append(digests, ckpt.AllDigests(j.resume)...) // checkpoint blobs behave like inputs
	}
	byDigest := map[string][]*inputPlan{}
	for _, p := range plans {
		if p.source == srcStream {
			digests = append(digests, p.digest())
			byDigest[p.digest()] = append(byDigest[p.digest()], p)
		}
	}
	var mu sync.Mutex
	report := func(d string, size int64, el time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range byDigest[d] {
			p.bytes, p.elapsed, p.size = size, el, size
		}
	}
	err := w.download(j, digests, report)
	if err != nil && errors.Is(err, blobs.ErrNotFound) {
		var why []string
		for _, p := range plans {
			if p.source == srcStream && p.why != "" {
				why = append(why, fmt.Sprintf("%s: %s", p.in.Path, p.why))
			}
		}
		if len(why) > 0 {
			err = fmt.Errorf("%w; shared inputs were unusable (%s) and the blob is not on the server", err, strings.Join(why, "; "))
		}
	}
	return err
}

// emitInputSources writes one input_source run-log event per input (they are forwarded live to
// the server like every run-log event, so `gpurun jobs watch` shows them).
func (w *worker) emitInputSources(j *job, rec interface {
	Emit(string, map[string]any)
}, plans []*inputPlan) {
	for _, p := range plans {
		f := map[string]any{
			"path": p.in.Path, "source": p.source, "bytes": p.bytes, "size": p.size,
			"seconds": float64(p.elapsed.Milliseconds()) / 1000,
		}
		if sh := p.in.GetShared(); sh != nil {
			f["share"] = sh.Root + ":" + sh.Path
		}
		if p.source == srcShared {
			f["verify"] = string(p.verify)
		}
		if p.staged != "" {
			f["staged"] = p.staged
		}
		if p.lazy != nil {
			sn := p.lazy.Snapshot()
			f["block_size"], f["blocks"], f["present_blocks"] = sn.BlockSize, sn.Blocks, sn.PresentBlocks
		}
		if p.why != "" {
			f["fallback_reason"] = p.why
		}
		if p.staged == "copy" && p.source == srcShared {
			f["warning"] = fmt.Sprintf("could not symlink the shared file; copied %d bytes into the job directory", p.size)
			w.log.Warn("copied a shared input into the job directory", "job", j.key.String(), "input", p.in.Path, "bytes", p.size)
		}
		rec.Emit("input_source", f)
		w.log.Info("input source", "job", j.key.String(), "input", p.in.Path, "source", p.source,
			"bytes", p.bytes, "seconds", p.elapsed.Seconds())
	}
}

// vfsInputs converts plans to the guest filesystem's input list.
func vfsInputs(plans []*inputPlan) []vfs.Input {
	out := make([]vfs.Input, 0, len(plans))
	for _, p := range plans {
		if p.source == srcShared {
			out = append(out, vfs.Input{Path: p.in.Path, Source: p.abs})
		} else if p.source == srcLazy {
			out = append(out, vfs.Input{Path: p.in.Path, Lazy: p.lazy})
		} else {
			out = append(out, vfs.Input{Path: p.in.Path, Digest: p.digest()})
		}
	}
	return out
}
