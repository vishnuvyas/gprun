package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
	"gpurun/internal/blockcache"
	"gpurun/internal/pb"
)

const srcLazy = "lazy" // served on demand from the server in blocks (DIST.md section 10)

// lazyStatsEvery is how often a running job reports input_stats for its lazy inputs.
var lazyStatsEvery = 30 * time.Second

// newLazyCache creates the worker's partial-blob cache (DIST.md section 10).
func (w *worker) newLazyCache() (*blockcache.Cache, error) {
	c := w.cfg
	ra := c.LazyReadAhead
	switch {
	case ra == 0:
		ra = blockcache.DefaultReadAhead
	case ra < 0:
		ra = 0
	}
	rmin, rmax, fails := stageBackoffMin, stageBackoffMax, stageMaxFails
	if c.LazyRetryMin > 0 {
		rmin = c.LazyRetryMin
	}
	if c.LazyRetryMax > 0 {
		rmax = c.LazyRetryMax
	}
	if c.LazyMaxFails > 0 {
		fails = c.LazyMaxFails
	}
	return blockcache.New(blockcache.Config{
		Dir:    w.workDir + "/lazy",
		Source: blockcache.GRPCSource{C: w.blobsC},
		Store:  w.store, BlockSize: c.LazyBlockSize, Parallel: c.LazyParallel, ReadAhead: ra,
		Fill: c.LazyFill, StallTimeout: c.LazyStallTimeout,
		MinBackoff: rmin, MaxBackoff: rmax, MaxFails: fails,
		Log: w.log,
	})
}

// wantLazy is the worker's policy for a stream-sourced input: lazy when the submitter asked for it
// (LAZY_ON), or left it to the worker (LAZY_AUTO) and the blob is at least --lazy-min-size, or
// blocks of it are already in the partial cache. LAZY_OFF and --no-lazy always stream.
func (w *worker) wantLazy(in *pb.InputFile) bool {
	if w.cfg.NoLazy || w.lazy == nil || in.GetBlob() == nil || in.Blob.Size == 0 || in.Lazy == pb.LazyMode_LAZY_OFF {
		return false
	}
	switch in.Lazy {
	case pb.LazyMode_LAZY_ON:
		return true
	default:
		if n := w.cfg.LazyMinSize; n > 0 && int64(in.Blob.Size) >= n {
			return true
		}
		_, _, partial := w.lazy.Has(in.Blob.Digest)
		return partial
	}
}

// lazyInput is one lazily served input of a running job.
type lazyInput struct {
	plan *inputPlan
	h    *blockcache.Handle
	last blockcache.Snapshot // last reported
}

// lazyJob is a job's lazy-input state.
type lazyJob struct {
	j       *job
	readCtx context.Context // bounds every blocked read: job cancel, shutdown, run teardown
	cancel  context.CancelFunc
	inputs  []*lazyInput

	failOnce sync.Once
	failCh   chan struct{}
	failed   atomic.Pointer[lazyFailure]
}

type lazyFailure struct {
	path string
	err  error
}

func (w *worker) newLazyJob(j *job) *lazyJob {
	l := &lazyJob{j: j, failCh: make(chan struct{})}
	l.readCtx, l.cancel = context.WithCancel(j.workCtx)
	return l
}

func (l *lazyJob) fail(path string, err error) {
	l.failOnce.Do(func() {
		l.failed.Store(&lazyFailure{path, err})
		close(l.failCh)
	})
}

// failure is the first fatal read error of any lazy input (nil if none).
func (l *lazyJob) failure() *lazyFailure {
	if l == nil {
		return nil
	}
	return l.failed.Load()
}

// liveness is the latest time bytes of any lazy input arrived (guest watchdog liveness).
func (l *lazyJob) liveness() time.Time {
	var t time.Time
	for _, in := range l.inputs {
		if p := in.h.LastProgress(); p.After(t) {
			t = p
		}
	}
	return t
}

func (l *lazyJob) close() {
	l.cancel()
	for _, in := range l.inputs {
		in.h.Close()
	}
}

// openLazy opens a handle for every lazy-planned input. An input the server cannot serve lazily
// (an older server) is converted to a normal stream. Any other failure (retries exhausted, blob
// missing, size mismatch) is returned: the job fails with host_error.
func (w *worker) openLazy(j *job, plans []*inputPlan, l *lazyJob) error {
	for _, p := range plans {
		if p.source != srcLazy {
			continue
		}
		path := p.in.Path
		h, err := w.lazy.Open(l.readCtx, p.digest(), p.size, blockcache.HandleOptions{
			OnFatal: func(err error) {
				w.log.Error("lazy input failed", "job", j.key.String(), "input", path, "err", err)
				l.fail(path, err)
			},
		})
		switch {
		case err == nil:
			p.lazy = h
			l.inputs = append(l.inputs, &lazyInput{plan: p, h: h})
		case errors.Is(err, blockcache.ErrUnsupported) || status.Code(err) == codes.Unimplemented:
			p.source, p.why = srcStream, "server does not support lazy inputs"
			w.log.Warn("server cannot serve lazy inputs; streaming instead", "job", j.key.String(), "input", path)
		case j.workCtx.Err() != nil:
			return j.workCtx.Err()
		default:
			if errors.Is(err, blobs.ErrNotFound) {
				return fmt.Errorf("input %q: %w", path, err)
			}
			return fmt.Errorf("opening lazy input %q: %w", path, err)
		}
	}
	return nil
}

// lazyFields are the input_stats event fields for a snapshot.
func lazyFields(path string, s blockcache.Snapshot, final bool) map[string]any {
	return map[string]any{
		"path": path, "size": s.Size, "bytes_fetched": s.BytesFetched, "blocks_total": s.Blocks,
		"block_size": s.BlockSize, "blocks_fetched": s.BlocksFetched, "blocks_cache_hit": s.BlocksHit,
		"blocks_shared": s.BlocksCoalesced, "readahead_blocks": s.RAFetched, "readahead_hits": s.RAHits,
		"reads": s.Reads, "read_bytes": s.ReadBytes, "stall_seconds": float64(s.Stall.Milliseconds()) / 1000,
		"present_blocks": s.PresentBlocks, "complete": s.Complete, "final": final,
	}
}

// emitStats reports every lazy input whose counters moved (or all of them when final).
func (l *lazyJob) emitStats(rec interface{ Emit(string, map[string]any) }, final bool) {
	for _, in := range l.inputs {
		s := in.h.Snapshot()
		if !final && s == in.last {
			continue
		}
		in.last = s
		rec.Emit("input_stats", lazyFields(in.plan.in.Path, s, final))
	}
}

// statsLoop emits input_stats periodically until ctx ends.
func (l *lazyJob) statsLoop(ctx context.Context, rec interface{ Emit(string, map[string]any) }) {
	t := time.NewTicker(lazyStatsEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.emitStats(rec, false)
		}
	}
}

// finish completes the whole-file verification of every lazy input that ended up fully present (and
// promotes it into the blob store). A mismatch is a host_error: the partial is evicted.
func (l *lazyJob) finish(ctx context.Context) {
	for _, in := range l.inputs {
		if err := in.h.Finish(ctx); err != nil && ctx.Err() == nil {
			l.fail(in.plan.in.Path, err)
		}
	}
}

// failureText is the job error for a lazy failure.
func (f *lazyFailure) text() string {
	msg := f.err.Error()
	if errors.Is(f.err, blobs.ErrDigestMismatch) {
		return fmt.Sprintf("lazy input %q failed verification: %s", f.path, msg)
	}
	return fmt.Sprintf("lazy input %q: read failed: %s", f.path, strings.TrimSpace(msg))
}
