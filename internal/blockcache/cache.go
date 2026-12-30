// Package blockcache is the worker's read-through cache for lazily loaded inputs (DIST.md section
// 10). A partially present blob lives in a sparse file plus a persistent presence bitmap; blocks
// are fetched from the server with ranged Blobs.Get calls the first time they are read, verified
// against the server's per-granule hash manifest, and reused by every later read and job. When all
// blocks are present the whole-file sha256 is verified and the file is promoted into the normal
// blob store.
package blockcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
)

// Defaults (also the values the worker uses when its flags are unset).
const (
	DefaultBlockSize = 4 << 20
	DefaultParallel  = 4
	DefaultReadAhead = 16 << 20
	DefaultMaxRun    = 16
	DefaultMaxAge    = 7 * 24 * time.Hour
)

var (
	// ErrBlockCorrupt: a fetched piece does not match the manifest hash.
	ErrBlockCorrupt = errors.New("blockcache: data from the server does not match its block manifest")
	// ErrUnsupported: the server cannot serve ranges/manifests (lazy mode is unavailable).
	ErrUnsupported = errors.New("blockcache: the server does not support lazy inputs")
	// ErrClosed: the cache or handle was closed.
	ErrClosed  = errors.New("blockcache: closed")
	errSkipped = errors.New("blockcache: no free fetch slot")
)

// Source is where blocks come from (the server's Blobs service).
type Source interface {
	Manifest(ctx context.Context, digest string) (blobs.Manifest, error)
	// FetchRange streams [off, off+length) in order; p is valid only during the call.
	FetchRange(ctx context.Context, digest string, off, length uint64, fn func(off uint64, p []byte) error) error
}

// Config configures a Cache. Zero values take the defaults documented per field.
type Config struct {
	Dir       string      // required: <dir>/<hex>/{data,meta,manifest}
	Source    Source      // required
	Store     blobs.Store // promotion target; nil: complete blobs stay partials
	BlockSize int64       // multiple of blobs.Granule (default 4 MiB)
	Parallel  int         // concurrent range streams (default 4)
	ReadAhead int64       // bytes prefetched after a detected sequential read; 0 = off
	MaxRun    int         // most blocks in one range stream (default 16)
	Fill      bool        // fetch the rest of an open blob in the background (low priority)

	StallTimeout time.Duration // a range stream with no data this long is aborted (default 2m)
	MinBackoff   time.Duration // retry backoff (default 1s)
	MaxBackoff   time.Duration // (default 30s)
	MaxFails     int           // consecutive failed attempts before giving up (default 12)
	FlushEvery   time.Duration // bitmap persistence interval (default 1s)
	MaxAge       time.Duration // GC removes partials idle longer than this (default 7 days)
	Log          *slog.Logger
}

func (c *Config) norm() error {
	if c.Dir == "" || c.Source == nil {
		return errors.New("blockcache: Dir and Source are required")
	}
	if c.BlockSize == 0 {
		c.BlockSize = DefaultBlockSize
	}
	if c.BlockSize < blobs.Granule || c.BlockSize%blobs.Granule != 0 {
		return fmt.Errorf("blockcache: block size %d must be a multiple of %d", c.BlockSize, blobs.Granule)
	}
	if c.Parallel <= 0 {
		c.Parallel = DefaultParallel
	}
	if c.MaxRun <= 0 {
		c.MaxRun = DefaultMaxRun
	}
	if c.StallTimeout <= 0 {
		c.StallTimeout = 2 * time.Minute
	}
	if c.MinBackoff <= 0 {
		c.MinBackoff = time.Second
	}
	if c.MaxBackoff < c.MinBackoff {
		c.MaxBackoff = 30 * time.Second
		if c.MaxBackoff < c.MinBackoff {
			c.MaxBackoff = c.MinBackoff
		}
	}
	if c.MaxFails <= 0 {
		c.MaxFails = 12
	}
	if c.FlushEvery <= 0 {
		c.FlushEvery = time.Second
	}
	if c.MaxAge <= 0 {
		c.MaxAge = DefaultMaxAge
	}
	if c.Log == nil {
		c.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return nil
}

// Cache holds the partial blobs of one worker. Safe for concurrent use.
type Cache struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	sem    chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex
	entries map[string]*entry
	closed  bool

	// removeAll deletes a partial's directory (os.RemoveAll; tests substitute it to force the
	// interleavings of removal with a concurrent flush).
	removeAll func(dir string) error
}

// New opens (creating if needed) a cache in cfg.Dir and loads the partials a previous process left.
func New(cfg Config) (*Cache, error) {
	if err := cfg.norm(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	c := &Cache{cfg: cfg, entries: map[string]*entry{}, sem: make(chan struct{}, cfg.Parallel), removeAll: os.RemoveAll}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.scan()
	c.wg.Add(1)
	go c.flusher()
	return c, nil
}

func (c *Cache) dirOf(digest string) string {
	return filepath.Join(c.cfg.Dir, digest[len(blobs.Prefix):])
}

// scan loads the bitmaps of the partials on disk (cold entries); damaged or foreign ones are removed.
func (c *Cache) scan() {
	ents, err := os.ReadDir(c.cfg.Dir)
	if err != nil {
		return
	}
	for _, d := range ents {
		digest := blobs.Prefix + d.Name()
		dir := filepath.Join(c.cfg.Dir, d.Name())
		if !d.IsDir() || !blobs.ValidDigest(digest) {
			os.RemoveAll(dir)
			continue
		}
		e, err := loadEntry(c, digest, dir)
		if err != nil {
			c.cfg.Log.Warn("discarding lazy partial", "digest", digest, "why", err)
			os.RemoveAll(dir)
			continue
		}
		c.entries[digest] = e
	}
}

// Close stops background work, persists the bitmaps and releases every file.
func (c *Cache) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
	c.mu.Lock()
	es := make([]*entry, 0, len(c.entries))
	for _, e := range c.entries {
		es = append(es, e)
	}
	c.mu.Unlock()
	for _, e := range es {
		e.flush()
		e.mu.Lock()
		if e.data != nil {
			e.data.Close()
			e.data = nil
		}
		e.mu.Unlock()
	}
}

func (c *Cache) flusher() {
	defer c.wg.Done()
	t := time.NewTicker(c.cfg.FlushEvery)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		c.mu.Lock()
		es := make([]*entry, 0, len(c.entries))
		for _, e := range c.entries {
			es = append(es, e)
		}
		c.mu.Unlock()
		for _, e := range es {
			e.flush()
		}
	}
}

// TotalBytes is the disk space the partials account for (present blocks).
func (c *Cache) TotalBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var n int64
	for _, e := range c.entries {
		n += e.presentBytes.Load()
	}
	return n
}

// Partials is the number of partial blobs held.
func (c *Cache) Partials() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Has reports whether a partial for digest exists, and how many blocks of how many are present.
func (c *Cache) Has(digest string) (present, total int64, ok bool) {
	c.mu.Lock()
	e := c.entries[digest]
	c.mu.Unlock()
	if e == nil {
		return 0, 0, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.presentN, e.nblocks, true
}

// GC removes partials until TotalBytes() <= maxBytes, least recently used first, skipping digests
// in protect and partials in use; partials idle longer than MaxAge are removed regardless. It
// returns how many were removed.
func (c *Cache) GC(maxBytes int64, protect map[string]bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	type cand struct {
		e    *entry
		used time.Time
	}
	var cands []cand
	var total int64
	for _, e := range c.entries {
		total += e.presentBytes.Load()
		e.mu.Lock()
		idle := e.refs == 0 && e.act == 0 && !protect[e.digest]
		used := e.lastUsed
		e.mu.Unlock()
		if idle {
			cands = append(cands, cand{e, used})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].used.Before(cands[j].used) })
	n := 0
	for _, cd := range cands {
		old := time.Since(cd.used) > c.cfg.MaxAge
		if !old && total <= maxBytes {
			break
		}
		total -= cd.e.presentBytes.Load()
		cd.e.removeDir()
		delete(c.entries, cd.e.digest)
		n++
	}
	return n
}

func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// permanent reports errors that retrying cannot fix.
func permanent(err error) bool {
	var de diskError
	if errors.As(err, &de) || errors.Is(err, blobs.ErrNotFound) || errors.Is(err, blobs.ErrBadDigest) || errors.Is(err, ErrUnsupported) {
		return true
	}
	switch status.Code(err) {
	case codes.NotFound, codes.InvalidArgument, codes.Unimplemented, codes.PermissionDenied, codes.Unauthenticated, codes.OutOfRange:
		return true
	}
	return false
}

// diskError wraps a local I/O failure (never retried: the disk will not heal by waiting).
type diskError struct{ err error }

func (d diskError) Error() string { return "local cache I/O: " + d.err.Error() }
func (d diskError) Unwrap() error { return d.err }

// ---------- entries ----------

const (
	stOK       = 0
	stPromoted = 1 // now in the blob store; the entry only serves handles that already hold it
	stFailed   = 2
)

type flight struct {
	done   chan struct{}
	err    error
	demand bool
	owner  *Stats // whose read (or read-ahead) started it; nil for background fill
}

type warmState struct {
	done chan struct{}
	err  error
}

type promo struct {
	done chan struct{}
	err  error
}

type entry struct {
	c                 *Cache
	digest            string
	size, bs, nblocks int64 // nblocks = blocks in the file (immutable)
	dir               string

	presentBytes atomic.Int64
	progress     atomic.Int64 // nanoseconds since epoch (monotonic) of the last byte received

	mu       sync.Mutex
	bits     []uint64
	presentN int64
	dirty    bool
	lastUsed time.Time
	refs     int
	act      int // running fetch/promote/fill goroutines (they use data)
	data     dataFile
	hashes   []byte
	warm     *warmState
	inflight map[int64]*flight
	ra       map[int64]bool // blocks a read-ahead fetched that no demand read has used yet
	state    int
	dead     bool // the directory is being (or has been) removed or adopted: flush must not write into it
	failErr  error
	pw       *promo
	fill     bool

	flushMu sync.Mutex
}

type dataFile interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Close() error
}

var epoch = time.Now()

func nowNanos() int64 { return int64(time.Since(epoch)) + 1 }

func newEntry(c *Cache, digest string, size int64) *entry {
	bs := c.cfg.BlockSize
	n := (size + bs - 1) / bs
	return &entry{
		c: c, digest: digest, size: size, bs: bs, nblocks: n, dir: c.dirOf(digest),
		bits: make([]uint64, (n+63)/64), lastUsed: time.Now(),
		inflight: map[int64]*flight{}, ra: map[int64]bool{},
	}
}

func (e *entry) blockLen(b int64) int64 {
	if end := (b + 1) * e.bs; end <= e.size {
		return e.bs
	}
	return e.size - b*e.bs
}

func (e *entry) hasLocked(b int64) bool { return e.bits[b>>6]&(1<<(uint(b)&63)) != 0 }

func (e *entry) setLocked(b int64) {
	e.bits[b>>6] |= 1 << (uint(b) & 63)
	e.presentN++
	e.presentBytes.Add(e.blockLen(b))
}

// meta file: magic | size | blockSize | nblocks | bitmap bytes | crc32 of the preceding bytes.
var metaMagic = [8]byte{'G', 'R', 'B', 'L', 'K', 'C', '0', '1'}

func (e *entry) encodeMeta() []byte {
	nb := (e.nblocks + 7) / 8
	b := make([]byte, 0, 32+nb+4)
	b = append(b, metaMagic[:]...)
	b = binary.LittleEndian.AppendUint64(b, uint64(e.size))
	b = binary.LittleEndian.AppendUint64(b, uint64(e.bs))
	b = binary.LittleEndian.AppendUint64(b, uint64(e.nblocks))
	for i := int64(0); i < nb; i++ {
		b = append(b, byte(e.bits[i>>3]>>(8*(uint(i)&7))))
	}
	return binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
}

func loadEntry(c *Cache, digest, dir string) (*entry, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta"))
	if err != nil {
		return nil, err
	}
	if len(raw) < 36 || !bytes.Equal(raw[:8], metaMagic[:]) {
		return nil, errors.New("bad meta header")
	}
	if crc32.ChecksumIEEE(raw[:len(raw)-4]) != binary.LittleEndian.Uint32(raw[len(raw)-4:]) {
		return nil, errors.New("meta checksum mismatch")
	}
	size := int64(binary.LittleEndian.Uint64(raw[8:]))
	bs := int64(binary.LittleEndian.Uint64(raw[16:]))
	nblocks := int64(binary.LittleEndian.Uint64(raw[24:]))
	if bs != c.cfg.BlockSize {
		return nil, fmt.Errorf("block size changed (%d -> %d)", bs, c.cfg.BlockSize)
	}
	if size <= 0 || nblocks != (size+bs-1)/bs || int64(len(raw)) != 32+(nblocks+7)/8+4 {
		return nil, errors.New("inconsistent meta")
	}
	st, err := os.Stat(filepath.Join(dir, "data"))
	if err != nil || st.Size() != size {
		return nil, errors.New("data file missing or wrong size")
	}
	e := newEntry(c, digest, size)
	for i := int64(0); i < nblocks; i++ {
		if raw[32+i/8]&(1<<(uint(i)&7)) != 0 {
			e.setLocked(i)
		}
	}
	if ms, err := os.Stat(filepath.Join(dir, "meta")); err == nil {
		e.lastUsed = ms.ModTime()
	}
	return e, nil
}

// flush makes the data durable, then persists the bitmap (never the other way round, so a crash
// can lose progress but never mark a block present whose bytes are not on disk).
func (e *entry) flush() {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()
	e.mu.Lock()
	if !e.dirty || e.state != stOK || e.dead {
		e.mu.Unlock()
		return
	}
	e.dirty = false
	meta := e.encodeMeta()
	data := e.data
	e.mu.Unlock()
	if data != nil {
		if err := data.Sync(); err != nil {
			e.markDirty()
			return
		}
	}
	tmp := filepath.Join(e.dir, "meta.tmp")
	err := os.WriteFile(tmp, meta, 0o600)
	if err == nil {
		err = os.Rename(tmp, filepath.Join(e.dir, "meta"))
	}
	if err != nil {
		e.markDirty()
	}
}

func (e *entry) markDirty() {
	e.mu.Lock()
	e.dirty = true
	e.mu.Unlock()
}

// maybeCloseLocked closes the data file once nothing uses the entry.
func (e *entry) maybeCloseLocked() {
	if e.refs == 0 && e.act == 0 && e.data != nil {
		e.data.Close()
		e.data = nil
		e.warm = nil
	}
}

// ---------- opening ----------

// HandleOptions customize one Open.
type HandleOptions struct {
	// OnFatal is called once, from the reading goroutine, when a read fails for a reason other than
	// cancellation (retry budget exhausted, corrupt data, ...). The handle then fails every read.
	OnFatal func(error)
}

// Open returns a handle on blob `digest` of `size` bytes. ctx bounds every blocked read of the handle
// (cancelling it unblocks them). A blob already complete in the store yields a handle that reads it
// directly. The manifest is fetched (with retries) on first use of a blob and then kept on disk.
func (c *Cache) Open(ctx context.Context, digest string, size int64, opt HandleOptions) (*Handle, error) {
	if !blobs.ValidDigest(digest) {
		return nil, blobs.ErrBadDigest
	}
	if size <= 0 {
		return nil, errors.New("blockcache: lazy inputs need a positive size")
	}
	if c.cfg.Store != nil && c.cfg.Store.Has(digest) {
		return c.openStored(ctx, digest, size, opt)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	e := c.entries[digest]
	if e != nil && e.size != size {
		c.mu.Unlock()
		return nil, fmt.Errorf("blockcache: %s is %d bytes in the cache, the job says %d", digest, e.size, size)
	}
	if e == nil {
		e = newEntry(c, digest, size)
		c.entries[digest] = e
	}
	e.mu.Lock()
	e.refs++
	e.lastUsed = time.Now()
	e.dirty = true
	e.mu.Unlock()
	c.mu.Unlock()
	if err := e.ensureWarm(ctx); err != nil {
		e.release()
		return nil, err
	}
	h := newHandle(ctx, e, opt)
	e.mu.Lock()
	complete := e.presentN == e.nblocks
	startFill := c.cfg.Fill && !complete && !e.fill
	if startFill {
		e.fill = true
		e.act++
	}
	e.mu.Unlock()
	if startFill {
		c.wg.Add(1)
		go e.fillLoop()
	}
	if complete {
		e.startPromote()
	}
	return h, nil
}

// openStored serves a blob that is already complete in the blob store.
func (c *Cache) openStored(ctx context.Context, digest string, size int64, opt HandleOptions) (*Handle, error) {
	rs, err := c.cfg.Store.Open(digest)
	if err != nil {
		return nil, err
	}
	st, err := c.cfg.Store.Stat(digest)
	if err != nil || st != size {
		rs.Close()
		return nil, fmt.Errorf("blockcache: stored blob %s is %d bytes, the job says %d", digest, st, size)
	}
	e := newEntry(c, digest, size)
	e.refs, e.state = 1, stPromoted
	if ra, ok := rs.(dataFile); ok {
		e.data = ra
	} else {
		e.data = &seekFile{rs: rs}
	}
	for b := int64(0); b < e.nblocks; b++ {
		e.setLocked(b)
	}
	e.presentBytes.Store(0) // not the cache's space
	return newHandle(ctx, e, opt), nil
}

type seekFile struct {
	mu sync.Mutex
	rs io.ReadSeekCloser
}

func (s *seekFile) ReadAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.rs.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(s.rs, p)
}
func (s *seekFile) WriteAt([]byte, int64) (int, error) { return 0, errors.New("read-only") }
func (s *seekFile) Sync() error                        { return nil }
func (s *seekFile) Close() error                       { return s.rs.Close() }

func (e *entry) release() {
	e.flush()
	e.mu.Lock()
	e.refs--
	e.maybeCloseLocked()
	e.mu.Unlock()
}

// ensureWarm opens the data file and loads (or fetches) the manifest; concurrent callers share one attempt.
func (e *entry) ensureWarm(ctx context.Context) error {
	e.mu.Lock()
	if e.state == stPromoted && e.data != nil {
		e.mu.Unlock()
		return nil
	}
	ws := e.warm
	first := ws == nil
	if first {
		ws = &warmState{done: make(chan struct{})}
		e.warm = ws
	}
	e.mu.Unlock()
	if !first {
		select {
		case <-ws.done:
			return ws.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err := e.doWarm(ctx)
	e.mu.Lock()
	ws.err = err
	if err != nil {
		e.warm = nil
	}
	e.mu.Unlock()
	close(ws.done)
	return err
}

func (e *entry) doWarm(ctx context.Context) error {
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		return diskError{err}
	}
	dp := filepath.Join(e.dir, "data")
	f, err := os.OpenFile(dp, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return diskError{err}
	}
	st, err := f.Stat()
	if err == nil && st.Size() != e.size {
		// A fresh (or damaged) file: nothing in it can be trusted.
		e.mu.Lock()
		e.bits = make([]uint64, len(e.bits))
		e.presentN = 0
		e.presentBytes.Store(0)
		e.dirty = true
		e.mu.Unlock()
		err = f.Truncate(e.size)
	}
	if err != nil {
		f.Close()
		return diskError{err}
	}
	e.mu.Lock()
	have := e.hashes != nil
	e.mu.Unlock()
	if !have {
		hashes, err := e.loadManifest(ctx)
		if err != nil {
			f.Close()
			return err
		}
		e.mu.Lock()
		e.hashes = hashes
		e.mu.Unlock()
	}
	e.mu.Lock()
	e.data = f
	e.mu.Unlock()
	return nil
}

func (e *entry) loadManifest(ctx context.Context) ([]byte, error) {
	want := 32 * blobs.Granules(e.size)
	mp := filepath.Join(e.dir, "manifest")
	if b, err := os.ReadFile(mp); err == nil && int64(len(b)) == want {
		return b, nil
	}
	var m blobs.Manifest
	err := e.c.retry(ctx, true, func(ctx context.Context) (bool, error) {
		var err error
		m, err = e.c.cfg.Source.Manifest(ctx, e.digest)
		return false, err
	})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return nil, ErrUnsupported
		}
		return nil, fmt.Errorf("fetching the block manifest of %s: %w", e.digest, err)
	}
	if m.Size != e.size || int64(len(m.Hashes)) != want {
		return nil, fmt.Errorf("blockcache: server says %s is %d bytes, the job says %d", e.digest, m.Size, e.size)
	}
	tmp := mp + ".tmp"
	if err := os.WriteFile(tmp, m.Hashes, 0o600); err == nil {
		os.Rename(tmp, mp)
	}
	return m.Hashes, nil
}

// retry runs fn until it succeeds, fails permanently, ctx ends or the budget is spent. fn reports
// whether it made progress (which resets the failure count).
func (c *Cache) retry(ctx context.Context, demand bool, fn func(ctx context.Context) (progressed bool, err error)) error {
	fails, corrupt := 0, 0
	backoff := c.cfg.MinBackoff
	for {
		progressed, err := fn(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.ctx.Err() != nil {
			return ErrClosed
		}
		if !demand || permanent(err) {
			return err
		}
		if errors.Is(err, ErrBlockCorrupt) {
			if corrupt++; corrupt >= 3 {
				return fmt.Errorf("giving up after %d corrupt responses: %w", corrupt, err)
			}
		} else {
			if progressed {
				fails, backoff = 0, c.cfg.MinBackoff
			}
			if fails++; fails >= c.cfg.MaxFails {
				return fmt.Errorf("giving up after %d failed attempts: %w", fails, err)
			}
		}
		c.cfg.Log.Warn("lazy fetch failed; retrying", "err", err, "in", backoff)
		if !sleepCtx(ctx, jitter(backoff)) {
			return ctx.Err()
		}
		if backoff *= 2; backoff > c.cfg.MaxBackoff {
			backoff = c.cfg.MaxBackoff
		}
	}
}

// ---------- promotion ----------

// startPromote promotes a complete entry in the background.
func (e *entry) startPromote() {
	if e.c.cfg.Store == nil {
		return
	}
	e.mu.Lock()
	if e.state != stOK || e.pw != nil || e.data == nil || e.presentN != e.nblocks {
		e.mu.Unlock()
		return
	}
	e.act++
	e.mu.Unlock()
	e.c.wg.Add(1)
	go func() {
		defer e.c.wg.Done()
		if err := e.promote(e.c.ctx); err != nil && e.c.ctx.Err() == nil {
			e.c.cfg.Log.Warn("promoting lazy blob", "digest", e.digest, "err", err)
		}
		e.mu.Lock()
		e.act--
		e.maybeCloseLocked()
		e.mu.Unlock()
	}()
}

// promote verifies the whole-file sha256 of a complete partial and moves it into the blob store.
// Concurrent callers share one run. A mismatch evicts the partial (state failed: reads error out)
// and returns blobs.ErrDigestMismatch.
func (e *entry) promote(ctx context.Context) error {
	if e.c.cfg.Store == nil {
		return nil
	}
	e.mu.Lock()
	switch {
	case e.state == stPromoted:
		e.mu.Unlock()
		return nil
	case e.state == stFailed:
		err := e.failErr
		e.mu.Unlock()
		return err
	case e.presentN != e.nblocks || e.data == nil:
		e.mu.Unlock()
		return nil
	}
	if p := e.pw; p != nil {
		e.mu.Unlock()
		select {
		case <-p.done:
			return p.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p := &promo{done: make(chan struct{})}
	e.pw = p
	data := e.data
	e.mu.Unlock()

	err := e.doPromote(ctx, data)

	e.mu.Lock()
	p.err = err
	switch {
	case err == nil:
		e.state = stPromoted
	case errors.Is(err, blobs.ErrDigestMismatch):
		e.state, e.failErr = stFailed, err
	default:
		e.pw = nil // retry on a later open
	}
	e.mu.Unlock()
	close(p.done)
	return err
}

func (e *entry) doPromote(ctx context.Context, data dataFile) error {
	if err := data.Sync(); err != nil {
		return diskError{err}
	}
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for off := int64(0); off < e.size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := int64(len(buf))
		if n > e.size-off {
			n = e.size - off
		}
		if _, err := data.ReadAt(buf[:n], off); err != nil {
			return diskError{err}
		}
		h.Write(buf[:n])
		off += n
	}
	if got := blobs.Prefix + hex.EncodeToString(h.Sum(nil)); got != e.digest {
		e.drop()
		return fmt.Errorf("%w: the assembled file hashes to %s; the partial was evicted", blobs.ErrDigestMismatch, got)
	}
	// From here the directory is taken apart: a flush (the periodic flusher, a handle release) that
	// wrote meta.tmp/meta into it concurrently would leave files behind, or recreate the partial.
	// flushMu excludes flushes; dead keeps later ones away.
	e.flushMu.Lock()
	e.setDead(true)
	os.Remove(filepath.Join(e.dir, "meta"))
	os.Remove(filepath.Join(e.dir, "manifest"))
	if err := e.c.cfg.Store.Adopt(e.digest, filepath.Join(e.dir, "data")); err != nil {
		e.mu.Lock()
		e.dead, e.dirty = false, true // still a partial: persist its bitmap again
		e.mu.Unlock()
		e.flushMu.Unlock()
		return err
	}
	e.c.removeAll(e.dir)
	e.flushMu.Unlock()
	e.unlink()
	return nil
}

func (e *entry) setDead(v bool) {
	e.mu.Lock()
	e.dead = v
	e.mu.Unlock()
}

// unlink removes the entry from the cache's map.
func (e *entry) unlink() {
	e.c.mu.Lock()
	if e.c.entries[e.digest] == e {
		delete(e.c.entries, e.digest)
	}
	e.c.mu.Unlock()
}

// removeDir deletes the directory (not the map entry) with flushes excluded. GC calls it with
// c.mu held, so it must never be called by code that holds flushMu.
func (e *entry) removeDir() {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()
	e.setDead(true)
	e.c.removeAll(e.dir)
}

// drop removes the entry from the cache and deletes its directory.
func (e *entry) drop() {
	e.removeDir()
	e.unlink()
}

// ---------- background fill ----------

func (e *entry) fillLoop() {
	defer e.c.wg.Done()
	defer func() {
		e.mu.Lock()
		e.fill = false
		e.act--
		e.maybeCloseLocked()
		e.mu.Unlock()
	}()
	fails := 0
	for {
		if e.c.ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		if e.refs == 0 || e.state != stOK || e.presentN == e.nblocks {
			e.mu.Unlock()
			return
		}
		var wait *flight
		for b := int64(0); b < e.nblocks; b++ {
			if e.hasLocked(b) {
				continue
			}
			if f := e.inflight[b]; f != nil {
				wait = f
				break
			}
			e.scheduleLocked(b, b+int64(e.c.cfg.MaxRun)-1, false, nil)
			wait = e.inflight[b]
			break
		}
		e.mu.Unlock()
		if wait == nil {
			return
		}
		select {
		case <-wait.done:
		case <-e.c.ctx.Done():
			return
		}
		switch {
		case wait.err == nil:
			fails = 0
		case errors.Is(wait.err, errSkipped):
			if !sleepCtx(e.c.ctx, 100*time.Millisecond) {
				return
			}
		default:
			if fails++; fails >= 5 {
				e.c.cfg.Log.Warn("background fill gave up", "digest", e.digest, "err", wait.err)
				return
			}
			if !sleepCtx(e.c.ctx, jitter(e.c.cfg.MinBackoff)) {
				return
			}
		}
	}
}
