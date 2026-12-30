package blockcache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Stats are the counters of one Handle (one job's use of one input).
type Stats struct {
	BytesFetched    atomic.Int64 // bytes received from the server on behalf of this handle
	BlocksFetched   atomic.Int64 // blocks this handle's reads (or its read-ahead) fetched
	BlocksHit       atomic.Int64 // blocks a read found already present (earlier job, read-ahead, fill)
	BlocksCoalesced atomic.Int64 // blocks a read waited for that another reader was already fetching
	RAFetched       atomic.Int64 // blocks fetched by read-ahead
	RAHits          atomic.Int64 // blocks a read found thanks to read-ahead (present or already on the way)
	Reads           atomic.Int64
	ReadBytes       atomic.Int64
	StallNanos      atomic.Int64 // time reads spent blocked waiting for data
}

// Snapshot is a point-in-time copy of Stats plus the file's state.
type Snapshot struct {
	Size, BlockSize, Blocks, PresentBlocks int64
	BytesFetched, BlocksFetched, BlocksHit int64
	BlocksCoalesced, RAFetched, RAHits     int64
	Reads, ReadBytes                       int64
	Stall                                  time.Duration
	Complete                               bool
}

// Handle is one job's read-only view of a blob. ReadAt/Size make it a vfs.LazyFile.
type Handle struct {
	e   *entry
	ctx context.Context
	opt HandleOptions
	st  Stats

	closeOnce sync.Once
	failOnce  sync.Once
	failed    atomic.Pointer[error]

	lastEnd atomic.Int64 // end offset of the previous read
	seq     atomic.Int64 // consecutive sequential reads
}

func newHandle(ctx context.Context, e *entry, opt HandleOptions) *Handle {
	return &Handle{e: e, ctx: ctx, opt: opt}
}

// Size is the blob's size.
func (h *Handle) Size() int64 { return h.e.size }

// Stats returns the live counters.
func (h *Handle) Stats() *Stats { return &h.st }

// Snapshot copies the counters.
func (h *Handle) Snapshot() Snapshot {
	e := h.e
	e.mu.Lock()
	present := e.presentN
	e.mu.Unlock()
	return Snapshot{
		Size: e.size, BlockSize: e.bs, Blocks: e.nblocks, PresentBlocks: present, Complete: present == e.nblocks,
		BytesFetched: h.st.BytesFetched.Load(), BlocksFetched: h.st.BlocksFetched.Load(), BlocksHit: h.st.BlocksHit.Load(),
		BlocksCoalesced: h.st.BlocksCoalesced.Load(), RAFetched: h.st.RAFetched.Load(), RAHits: h.st.RAHits.Load(),
		Reads: h.st.Reads.Load(), ReadBytes: h.st.ReadBytes.Load(), Stall: time.Duration(h.st.StallNanos.Load()),
	}
}

// LastProgress is when bytes of this blob last arrived from the server (zero if never): the signal
// that a blocked read is slow, not stuck.
func (h *Handle) LastProgress() time.Time {
	if n := h.e.progress.Load(); n > 0 {
		return epoch.Add(time.Duration(n))
	}
	return time.Time{}
}

// Err is the sticky failure of the handle (nil while healthy).
func (h *Handle) Err() error {
	if p := h.failed.Load(); p != nil {
		return *p
	}
	return nil
}

// Close releases the handle. Reads after Close fail. It does not wait for background fetches.
func (h *Handle) Close() error {
	h.closeOnce.Do(func() {
		h.fail(ErrClosed, false)
		h.e.release()
	})
	return nil
}

// Finish is called when the job is over: it completes the whole-file verification (and promotion
// into the blob store) if every block is present. A mismatch evicts the partial and is returned
// as blobs.ErrDigestMismatch.
func (h *Handle) Finish(ctx context.Context) error {
	h.e.mu.Lock()
	complete := h.e.presentN == h.e.nblocks
	h.e.mu.Unlock()
	if !complete {
		return nil
	}
	return h.e.promote(ctx)
}

func (h *Handle) fail(err error, fatal bool) {
	h.failOnce.Do(func() {
		h.failed.Store(&err)
		if fatal && h.opt.OnFatal != nil {
			h.opt.OnFatal(err)
		}
	})
}

// ReadAt implements io.ReaderAt: it blocks until the blocks covering [off, off+len(p)) are present
// (fetching them) and is unblocked by cancelling the handle's context.
func (h *Handle) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("blockcache: negative offset")
	}
	if err := h.Err(); err != nil {
		return 0, err
	}
	e := h.e
	if off >= e.size {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > e.size-off {
		n = e.size - off
	}
	if n == 0 {
		return 0, nil
	}
	b0, b1 := off/e.bs, (off+n-1)/e.bs
	if err := h.ensure(b0, b1); err != nil {
		if h.ctx.Err() == nil {
			h.fail(err, true)
		}
		return 0, err
	}
	h.st.Reads.Add(1)
	h.st.ReadBytes.Add(n)
	h.readAhead(off, n)
	got, err := e.dataAt().ReadAt(p[:n], off)
	if err != nil && !(err == io.EOF && int64(got) == n) {
		err = diskError{err}
		h.fail(err, true)
		return got, err
	}
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

func (e *entry) dataAt() dataFile {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.data
}

// ensure blocks until blocks b0..b1 are present.
func (h *Handle) ensure(b0, b1 int64) error {
	e := h.e
	var t0 time.Time
	defer func() {
		if !t0.IsZero() {
			h.st.StallNanos.Add(int64(time.Since(t0)))
		}
	}()
	first := true
	own := map[int64]bool{} // blocks this call started fetching: not "hits", however soon they land
	for b := b0; b <= b1; b++ {
		counted := false
		for {
			e.mu.Lock()
			if e.state == stFailed {
				err := e.failErr
				e.mu.Unlock()
				return err
			}
			if e.data == nil {
				e.mu.Unlock()
				return ErrClosed
			}
			if e.hasLocked(b) {
				if !counted && !own[b] {
					h.st.BlocksHit.Add(1)
					if e.ra[b] {
						delete(e.ra, b)
						h.st.RAHits.Add(1)
					}
				}
				e.mu.Unlock()
				break
			}
			f := e.inflight[b]
			if f == nil {
				for _, x := range e.scheduleLocked(b, b1, true, &h.st) {
					own[x] = true
				}
				f = e.inflight[b]
				if f == nil {
					e.mu.Unlock()
					return errors.New("blockcache: cannot schedule a fetch (entry closing)")
				}
			} else if !counted && f.owner != &h.st {
				if f.demand {
					h.st.BlocksCoalesced.Add(1)
				} else {
					h.st.RAHits.Add(1)
				}
			}
			counted = true
			e.mu.Unlock()
			if first {
				t0, first = time.Now(), false
			}
			select {
			case <-f.done:
			case <-h.ctx.Done():
				return h.ctx.Err()
			}
			if f.err != nil && f.demand {
				return f.err
			}
			// success, or a failed opportunistic fetch: look again (a miss becomes a demand fetch)
		}
	}
	return nil
}

// readAhead notes a read of [off, off+n) and, once reads look sequential, prefetches the window
// after it in the background.
func (h *Handle) readAhead(off, n int64) {
	window := h.e.c.cfg.ReadAhead
	if window <= 0 {
		return
	}
	end := off + n
	prev := h.lastEnd.Swap(end)
	if off == prev {
		h.seq.Add(1)
	} else {
		h.seq.Store(0)
		return
	}
	if h.seq.Load() < 2 {
		return
	}
	e := h.e
	first := (end-1)/e.bs + 1
	count := (window + e.bs - 1) / e.bs
	if first >= e.nblocks {
		return
	}
	e.mu.Lock()
	e.scheduleLocked(first, first+count-1, false, &h.st)
	e.mu.Unlock()
}

// String describes the handle for logs.
func (h *Handle) String() string { return fmt.Sprintf("lazy %s (%d bytes)", h.e.digest, h.e.size) }
