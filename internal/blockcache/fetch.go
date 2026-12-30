package blockcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"gpurun/internal/blobs"
)

// run is one range stream: blocks [start, end), each with its own flight.
type run struct {
	start, end int64
	demand     bool
	st         *Stats
	flights    []*flight // flights[i] is for block start+i
}

// scheduleLocked starts fetches for the blocks of [b0, b1] (inclusive, clamped) that are neither
// present nor already in flight. e.mu must be held.
func (e *entry) scheduleLocked(b0, b1 int64, demand bool, st *Stats) (started []int64) {
	if b1 >= e.nblocks {
		b1 = e.nblocks - 1
	}
	if e.state != stOK || e.data == nil {
		return nil
	}
	cfg := &e.c.cfg
	for b := b0; b <= b1; {
		if e.hasLocked(b) || e.inflight[b] != nil {
			b++
			continue
		}
		s := b
		for b <= b1 && !e.hasLocked(b) && e.inflight[b] == nil {
			b++
		}
		// split [s, b) into runs: one per fetch slot at most, each at most MaxRun blocks
		n := b - s
		per := (n + int64(cfg.Parallel) - 1) / int64(cfg.Parallel)
		if per > int64(cfg.MaxRun) {
			per = int64(cfg.MaxRun)
		}
		if per < 1 {
			per = 1
		}
		for rs := s; rs < b; rs += per {
			re := rs + per
			if re > b {
				re = b
			}
			r := &run{start: rs, end: re, demand: demand, st: st}
			for i := rs; i < re; i++ {
				f := &flight{done: make(chan struct{}), demand: demand, owner: st}
				r.flights = append(r.flights, f)
				e.inflight[i] = f
				started = append(started, i)
			}
			e.act++
			e.c.wg.Add(1)
			go e.runFetch(r)
		}
	}
	return started
}

func (e *entry) runFetch(r *run) {
	c := e.c
	defer func() {
		e.mu.Lock()
		e.act--
		e.maybeCloseLocked()
		e.mu.Unlock()
		c.wg.Done()
	}()
	// Demand fetches wait for a slot; opportunistic ones (read-ahead, fill) take one only if free.
	if r.demand {
		select {
		case c.sem <- struct{}{}:
		case <-c.ctx.Done():
			e.failRun(r, ErrClosed)
			return
		}
	} else {
		select {
		case c.sem <- struct{}{}:
		default:
			e.failRun(r, errSkipped)
			return
		}
	}
	defer func() { <-c.sem }()

	err := c.retry(c.ctx, r.demand, func(context.Context) (bool, error) {
		start := e.firstMissing(r)
		if start >= r.end {
			return false, nil
		}
		return e.fetchOnce(r, start)
	})
	if err != nil {
		err = fmt.Errorf("fetching blocks %d-%d of %s: %w", r.start, r.end-1, e.digest, err)
	}
	e.failRun(r, err) // no-op for blocks that arrived
}

func (e *entry) firstMissing(r *run) int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := r.start
	for b < r.end && e.hasLocked(b) {
		b++
	}
	return b
}

// failRun settles the flights of r's blocks that never arrived with err (nil: they all arrived).
func (e *entry) failRun(r *run, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, f := range r.flights {
		b := r.start + int64(i)
		if e.inflight[b] != f {
			continue // settled by markPresent
		}
		if err == nil {
			err = errors.New("blockcache: block missing after its fetch finished")
		}
		f.err = err
		delete(e.inflight, b)
		close(f.done)
	}
}

func (e *entry) markPresent(r *run, b int64) {
	e.mu.Lock()
	if !e.hasLocked(b) {
		e.setLocked(b)
		e.dirty = true
		if !r.demand {
			e.ra[b] = true
			if r.st != nil {
				r.st.RAFetched.Add(1)
			}
		}
		if r.st != nil {
			r.st.BlocksFetched.Add(1)
		}
	}
	if f := e.inflight[b]; f != nil && f == r.flights[b-r.start] {
		delete(e.inflight, b)
		close(f.done)
	}
	complete := e.presentN == e.nblocks
	e.mu.Unlock()
	if complete {
		e.startPromote()
	}
}

// fetchOnce streams the missing tail of r starting at block `start` with one ranged Get, writing and
// verifying granule by granule and publishing each block as soon as it is complete.
func (e *entry) fetchOnce(r *run, start int64) (progressed bool, err error) {
	c := e.c
	e.mu.Lock()
	data, hashes := e.data, e.hashes
	e.mu.Unlock()
	if data == nil || hashes == nil {
		return false, ErrClosed
	}
	off := start * e.bs
	end := r.end * e.bs
	if end > e.size {
		end = e.size
	}
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(c.cfg.StallTimeout, func() { stalled.Store(true); cancel() })
	defer timer.Stop()

	var (
		pos   = off
		g     = off / blobs.Granule
		blk   = start
		hash  = sha256.New()
		stall = c.cfg.StallTimeout
	)
	fn := func(o uint64, p []byte) error {
		timer.Reset(stall)
		now := nowNanos()
		e.progress.Store(now)
		if _, err := data.WriteAt(p, int64(o)); err != nil {
			return diskError{err}
		}
		if r.st != nil {
			r.st.BytesFetched.Add(int64(len(p)))
		}
		for len(p) > 0 {
			gEnd := (g + 1) * blobs.Granule
			if gEnd > e.size {
				gEnd = e.size
			}
			k := gEnd - pos
			if k > int64(len(p)) {
				k = int64(len(p))
			}
			hash.Write(p[:k])
			pos += k
			p = p[k:]
			if pos != gEnd {
				continue
			}
			if !bytes.Equal(hash.Sum(nil), hashes[g*32:(g+1)*32]) {
				return fmt.Errorf("%w (granule %d of %s)", ErrBlockCorrupt, g, e.digest)
			}
			hash.Reset()
			g++
			if bEnd := (blk + 1) * e.bs; pos == bEnd || pos == e.size {
				e.markPresent(r, blk)
				progressed = true
				blk++
			}
		}
		return nil
	}
	err = c.cfg.Source.FetchRange(ctx, e.digest, uint64(off), uint64(end-off), fn)
	if err != nil && stalled.Load() && c.ctx.Err() == nil {
		err = fmt.Errorf("stalled: no data for %s: %w", stall, err)
	}
	if err == nil && blk < r.end {
		err = io.ErrUnexpectedEOF
	}
	return progressed, err
}
