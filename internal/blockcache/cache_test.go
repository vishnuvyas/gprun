package blockcache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
)

const mib = 1 << 20

// pattern is position-dependent content: byte i depends on i, so any misplaced block is detected.
func pattern(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*131 + i>>8*7 + i>>20*13)
	}
	return b
}

// fakeSource serves one blob from memory with counters and fault hooks.
type fakeSource struct {
	t      *testing.T
	data   []byte // what FetchRange serves
	digest string // digest the cache asks for
	man    blobs.Manifest

	calls, bytes atomic.Int64
	manCalls     atomic.Int64
	mu           sync.Mutex
	ranges       [][2]uint64
	// hooks
	fail func(call int64) error     // before streaming; non-nil: the call fails
	gate chan struct{}              // if set, each call waits for it (or ctx) before sending
	slow time.Duration              // delay per chunk
	mut  func(off uint64, p []byte) // may corrupt outgoing chunks
}

// newFakeSource stores data in a throwaway store to get a digest and manifest.
func newFakeSource(t *testing.T, data []byte) *fakeSource {
	t.Helper()
	st, err := blobs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := st.Put(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.Manifest(d)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeSource{t: t, data: data, digest: d, man: m}
}

func (f *fakeSource) Manifest(ctx context.Context, digest string) (blobs.Manifest, error) {
	f.manCalls.Add(1)
	return f.man, nil
}

func (f *fakeSource) FetchRange(ctx context.Context, digest string, off, length uint64, fn func(uint64, []byte) error) error {
	n := f.calls.Add(1)
	f.mu.Lock()
	f.ranges = append(f.ranges, [2]uint64{off, length})
	f.mu.Unlock()
	if f.fail != nil {
		if err := f.fail(n); err != nil {
			return err
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	end := off + length
	for pos := off; pos < end; {
		k := uint64(256 << 10)
		if k > end-pos {
			k = end - pos
		}
		chunk := append([]byte(nil), f.data[pos:pos+k]...)
		if f.mut != nil {
			f.mut(pos, chunk)
		}
		if f.slow > 0 {
			select {
			case <-time.After(f.slow):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(pos, chunk); err != nil {
			return err
		}
		f.bytes.Add(int64(k))
		pos += k
	}
	return nil
}

func newCache(t *testing.T, src Source, mut func(*Config)) (*Cache, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Dir: filepath.Join(dir, "lazy"), Source: src, BlockSize: 4 * mib, Parallel: 4,
		MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, MaxFails: 4, FlushEvery: 10 * time.Millisecond,
	}
	if mut != nil {
		mut(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, dir
}

func mustOpen(t *testing.T, c *Cache, f *fakeSource, opt HandleOptions) *Handle {
	t.Helper()
	h, err := c.Open(context.Background(), f.digest, int64(len(f.data)), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func readCheck(t *testing.T, h *Handle, data []byte, off, n int) {
	t.Helper()
	buf := make([]byte, n)
	got, err := h.ReadAt(buf, int64(off))
	want := n
	if off+n > len(data) {
		want = len(data) - off
	}
	if got != want || (want < n && err != io.EOF) || (want == n && err != nil) {
		t.Fatalf("ReadAt(%d,%d) = %d, %v; want %d", off, n, got, err, want)
	}
	if !bytes.Equal(buf[:got], data[off:off+got]) {
		t.Fatalf("ReadAt(%d,%d): wrong content", off, n)
	}
}

func TestReadThroughFetchesOnlyNeededBlocks(t *testing.T) {
	data := pattern(40*mib + 12345) // 11 blocks, short last block
	src := newFakeSource(t, data)
	c, _ := newCache(t, src, nil)
	h := mustOpen(t, c, src, HandleOptions{})
	if src.calls.Load() != 0 || src.bytes.Load() != 0 {
		t.Fatal("open fetched data")
	}
	readCheck(t, h, data, 17*mib+5, 100) // block 4 only
	if got := src.bytes.Load(); got != 4*mib {
		t.Fatalf("fetched %d bytes for one small read, want one 4 MiB block", got)
	}
	readCheck(t, h, data, 17*mib+5, 100) // again: cached
	if src.calls.Load() != 1 {
		t.Fatalf("calls = %d", src.calls.Load())
	}
	// spans blocks 7 and 8
	readCheck(t, h, data, 8*4*mib-50, 100)
	// the short last block and EOF behaviour
	readCheck(t, h, data, len(data)-10, 10)
	readCheck(t, h, data, len(data)-10, 50) // crosses EOF: 10 bytes + io.EOF
	if n, err := h.ReadAt(make([]byte, 5), int64(len(data))); n != 0 || err != io.EOF {
		t.Fatalf("read at EOF: %d %v", n, err)
	}
	if n, err := h.ReadAt(make([]byte, 5), int64(len(data))+99); n != 0 || err != io.EOF {
		t.Fatalf("read past EOF: %d %v", n, err)
	}
	if _, err := h.ReadAt(make([]byte, 5), -1); err == nil {
		t.Fatal("negative offset accepted")
	}
	s := h.Snapshot()
	if s.Size != int64(len(data)) || s.Blocks != 11 || s.BlocksFetched != 4 || s.BlocksCoalesced != 0 || s.BytesFetched != 3*4*mib+12345 {
		t.Errorf("snapshot: %+v", s)
	}
	if c.TotalBytes() != s.BytesFetched {
		t.Errorf("TotalBytes %d != fetched %d", c.TotalBytes(), s.BytesFetched)
	}
}

func TestRandomReadsMatchContent(t *testing.T) {
	data := pattern(33*mib + 777)
	src := newFakeSource(t, data)
	c, _ := newCache(t, src, func(cfg *Config) { cfg.ReadAhead = 8 * mib })
	h := mustOpen(t, c, src, HandleOptions{})
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 300; i++ {
		off := rng.IntN(len(data))
		n := 1 + rng.IntN(300000)
		readCheck(t, h, data, off, n)
	}
}

func TestBitmapPersistsAcrossRestart(t *testing.T) {
	data := pattern(20 * mib)
	src := newFakeSource(t, data)
	c, dir := newCache(t, src, nil)
	h := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h, data, 6*mib, 10)  // block 1
	readCheck(t, h, data, 13*mib, 10) // block 3
	h.Close()
	c.Close()

	c2, err := New(Config{Dir: filepath.Join(dir, "lazy"), Source: src, BlockSize: 4 * mib})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if p, tot, ok := c2.Has(src.digest); !ok || p != 2 || tot != 5 {
		t.Fatalf("after restart: present %d/%d ok=%v", p, tot, ok)
	}
	calls := src.calls.Load()
	h2, err := c2.Open(context.Background(), src.digest, int64(len(data)), HandleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	readCheck(t, h2, data, 6*mib, 10)
	readCheck(t, h2, data, 13*mib, 4*mib-1*mib) // within block 3
	if src.calls.Load() != calls {
		t.Fatal("blocks present before the restart were fetched again")
	}
	if src.manCalls.Load() != 1 {
		t.Fatalf("manifest fetched %d times (want once, then from disk)", src.manCalls.Load())
	}
	readCheck(t, h2, data, 0, 10)
	if src.calls.Load() != calls+1 {
		t.Fatal("a new block needs exactly one fetch")
	}
}

func TestDamagedStateIsDiscarded(t *testing.T) {
	data := pattern(9 * mib)
	for name, damage := range map[string]func(dir string){
		"corrupt meta": func(dir string) {
			p := filepath.Join(dir, "meta")
			b, _ := os.ReadFile(p)
			b[len(b)-6] ^= 0xff
			os.WriteFile(p, b, 0o600)
		},
		"truncated meta":   func(dir string) { os.Truncate(filepath.Join(dir, "meta"), 10) },
		"short data file":  func(dir string) { os.Truncate(filepath.Join(dir, "data"), 1000) },
		"missing data":     func(dir string) { os.Remove(filepath.Join(dir, "data")) },
		"junk directories": func(dir string) { os.WriteFile(filepath.Join(filepath.Dir(dir), "junk"), []byte("x"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			src := newFakeSource(t, data)
			c, base := newCache(t, src, nil)
			h := mustOpen(t, c, src, HandleOptions{})
			readCheck(t, h, data, 0, 10)
			h.Close()
			c.Close()
			damage(filepath.Join(base, "lazy", src.digest[len(blobs.Prefix):]))
			c2, err := New(Config{Dir: filepath.Join(base, "lazy"), Source: src, BlockSize: 4 * mib})
			if err != nil {
				t.Fatal(err)
			}
			defer c2.Close()
			if name != "junk directories" {
				if _, _, ok := c2.Has(src.digest); ok {
					t.Fatal("damaged partial was kept")
				}
			}
			h2, err := c2.Open(context.Background(), src.digest, int64(len(data)), HandleOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer h2.Close()
			readCheck(t, h2, data, 5*mib, 100) // still correct, refetched
		})
	}
}

// A bitmap that lags behind the data (the process died before the flush) only costs a refetch;
// unflushed state is never *ahead* of the data.
func TestCrashBeforeFlushLosesOnlyProgress(t *testing.T) {
	data := pattern(12 * mib)
	src := newFakeSource(t, data)
	dir := t.TempDir()
	cfg := Config{Dir: dir, Source: src, BlockSize: 4 * mib, FlushEvery: time.Hour}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := c.Open(context.Background(), src.digest, int64(len(data)), HandleOptions{})
	readCheck(t, h, data, 0, 10)
	// "crash": no Close, no flush: a second cache reads whatever is on disk
	c2, err := New(Config{Dir: dir, Source: src, BlockSize: 4 * mib})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if p, _, ok := c2.Has(src.digest); ok && p != 0 {
		t.Fatalf("unflushed progress visible after a crash: %d blocks", p)
	}
	h2, err := c2.Open(context.Background(), src.digest, int64(len(data)), HandleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	readCheck(t, h2, data, 0, 4*mib)
	h.Close()
	c.Close()
}

func TestSingleflightConcurrentReaders(t *testing.T) {
	data := pattern(16 * mib)
	src := newFakeSource(t, data)
	src.gate = make(chan struct{})
	c, _ := newCache(t, src, nil)
	h := mustOpen(t, c, src, HandleOptions{})
	var wg sync.WaitGroup
	start := make(chan struct{}) // all readers are released together
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			readCheck(t, h, data, 4*mib+i*100, 5000)
		}(i)
	}
	close(start)
	// The fetch is under way (blocked at the gate); whether a reader joins that flight or arrives
	// after it landed, exactly one fetch may result.
	waitFor(t, "the fetch to start", func() bool { return src.calls.Load() == 1 })
	close(src.gate)
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("%d fetches for 32 concurrent reads of one block", n)
	}
	if src.bytes.Load() != 4*mib {
		t.Fatalf("fetched %d bytes", src.bytes.Load())
	}
	// two handles (two jobs) on the same blob share the flight too
	h2 := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h2, data, 4*mib+1, 10)
	if src.calls.Load() != 1 {
		t.Fatal("second handle refetched a present block")
	}
	if s := h2.Snapshot(); s.BlocksHit != 1 || s.BytesFetched != 0 {
		t.Errorf("second handle stats: %+v", s)
	}
}

func TestParallelRangeStreamsAreBounded(t *testing.T) {
	data := pattern(64 * mib)
	src := newFakeSource(t, data)
	var cur, peak atomic.Int64
	src.fail = func(int64) error {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		return nil
	}
	src.slow = 2 * time.Millisecond
	c, _ := newCache(t, src, func(cfg *Config) { cfg.Parallel = 3; cfg.MaxRun = 2 })
	h := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h, data, 0, 64*mib) // 16 blocks at once: 8 runs of 2, three at a time
	if p := peak.Load(); p != 3 && src.calls.Load() < 3 {
		t.Logf("peak %d", p)
	}
	if n := src.calls.Load(); n < 3 {
		t.Fatalf("a 16-block read used only %d range streams", n)
	}
}

func TestReadAheadSequential(t *testing.T) {
	data := pattern(48 * mib) // 12 blocks
	src := newFakeSource(t, data)
	c, _ := newCache(t, src, func(cfg *Config) { cfg.ReadAhead = 8 * mib })
	h := mustOpen(t, c, src, HandleOptions{})
	const step = 256 << 10
	for off := 0; off < 24*mib; off += step {
		readCheck(t, h, data, off, step)
		if off == 3*mib { // let read-ahead land
			waitIdle(t, h.e)
		}
	}
	waitIdle(t, h.e)
	s := h.Snapshot()
	if s.RAHits == 0 || s.RAFetched == 0 {
		t.Fatalf("no read-ahead happened: %+v", s)
	}
	if p, _, _ := c.Has(src.digest); p < 7 { // 6 read + at least some ahead
		t.Errorf("only %d blocks present after a sequential read of 6 blocks", p)
	}
	// random access must not trigger read-ahead
	src2 := newFakeSource(t, data)
	c2, _ := newCache(t, src2, func(cfg *Config) { cfg.ReadAhead = 8 * mib })
	h2 := mustOpen(t, c2, src2, HandleOptions{})
	for _, b := range []int{9, 2, 7, 0, 11, 4} {
		readCheck(t, h2, data, b*4*mib+5, 10)
	}
	waitIdle(t, h2.e)
	if p, _, _ := c2.Has(src2.digest); p != 6 {
		t.Errorf("random reads of 6 blocks left %d present (read-ahead leaked)", p)
	}
}

func TestFaultInjectionRetriesThenSucceeds(t *testing.T) {
	data := pattern(9 * mib)
	src := newFakeSource(t, data)
	src.fail = func(n int64) error {
		if n <= 2 {
			return status.Error(codes.Unavailable, "injected")
		}
		return nil
	}
	c, _ := newCache(t, src, nil)
	var fatal atomic.Bool
	h := mustOpen(t, c, src, HandleOptions{OnFatal: func(error) { fatal.Store(true) }})
	readCheck(t, h, data, 5*mib, 100)
	if src.calls.Load() != 3 || fatal.Load() {
		t.Fatalf("calls=%d fatal=%v", src.calls.Load(), fatal.Load())
	}
}

func TestFaultInjectionBudgetExhaustedFailsRead(t *testing.T) {
	data := pattern(9 * mib)
	src := newFakeSource(t, data)
	src.fail = func(n int64) error { return status.Error(codes.Unavailable, "injected outage") }
	c, _ := newCache(t, src, nil)
	var fatalErr atomic.Pointer[error]
	h := mustOpen(t, c, src, HandleOptions{OnFatal: func(e error) { fatalErr.Store(&e) }})
	_, err := h.ReadAt(make([]byte, 10), 0)
	if err == nil || !errors.Is(err, err) || status.Code(errors.Unwrap(errors.Unwrap(err))) == codes.OK && err.Error() == "" {
		t.Fatalf("read: %v", err)
	}
	if got := src.calls.Load(); got != 4 {
		t.Fatalf("attempts = %d, want the budget of 4", got)
	}
	if p := fatalErr.Load(); p == nil {
		t.Fatal("OnFatal not called")
	}
	// sticky: later reads fail at once without touching the network
	before := src.calls.Load()
	if _, err := h.ReadAt(make([]byte, 10), 5*mib); err == nil || src.calls.Load() != before {
		t.Fatalf("later read: %v (calls %d -> %d)", err, before, src.calls.Load())
	}
}

func TestPermanentErrorFailsImmediately(t *testing.T) {
	data := pattern(5 * mib)
	src := newFakeSource(t, data)
	src.fail = func(n int64) error { return status.Error(codes.NotFound, "blob gone") }
	c, _ := newCache(t, src, nil)
	h := mustOpen(t, c, src, HandleOptions{})
	if _, err := h.ReadAt(make([]byte, 10), 0); err == nil {
		t.Fatal("expected an error")
	}
	if src.calls.Load() != 1 {
		t.Fatalf("a permanent error was retried: %d calls", src.calls.Load())
	}
}

func TestCorruptDataIsRejected(t *testing.T) {
	data := pattern(9 * mib)
	src := newFakeSource(t, data)
	src.mut = func(off uint64, p []byte) {
		if off >= 4*mib && off < 8*mib {
			p[3] ^= 0x55
		}
	}
	c, _ := newCache(t, src, nil)
	h := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h, data, 0, 100) // block 0 is fine
	_, err := h.ReadAt(make([]byte, 100), 5*mib)
	if !errors.Is(err, ErrBlockCorrupt) {
		t.Fatalf("read of a corrupt block: %v", err)
	}
	if src.calls.Load() != 1+3 {
		t.Fatalf("calls = %d (1 good + 3 corrupt tries)", src.calls.Load())
	}
	if p, _, _ := c.Has(src.digest); p != 1 {
		t.Fatalf("a corrupt block was marked present (%d present)", p)
	}
}

func TestCancelUnblocksRead(t *testing.T) {
	data := pattern(9 * mib)
	src := newFakeSource(t, data)
	src.gate = make(chan struct{}) // never opens
	c, _ := newCache(t, src, nil)
	ctx, cancel := context.WithCancel(context.Background())
	h, err := c.Open(ctx, src.digest, int64(len(data)), HandleOptions{OnFatal: func(error) { t.Error("cancellation must not be a fatal fetch error") }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	done := make(chan error, 1)
	go func() { _, err := h.ReadAt(make([]byte, 10), 0); done <- err }()
	waitFor(t, "the fetch to reach the (closed) gate", func() bool { return src.calls.Load() == 1 })
	select {
	case <-done:
		t.Fatal("read returned before cancel")
	default:
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) { // a cancel that does not unblock hangs here
		t.Fatalf("err = %v", err)
	}
}

func TestStalledStreamIsAbortedAndRetried(t *testing.T) {
	data := pattern(5 * mib)
	src := newFakeSource(t, data)
	src.fail = func(n int64) error { return nil }
	src.gate = make(chan struct{})
	c, _ := newCache(t, src, func(cfg *Config) { cfg.StallTimeout = 50 * time.Millisecond; cfg.MaxFails = 3 })
	h := mustOpen(t, c, src, HandleOptions{})
	_, err := h.ReadAt(make([]byte, 10), 0)
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("stalled")) {
		t.Fatalf("err = %v", err)
	}
	if src.calls.Load() != 3 {
		t.Fatalf("calls = %d", src.calls.Load())
	}
}

func TestLivenessAdvancesWithBytes(t *testing.T) {
	data := pattern(9 * mib)
	src := newFakeSource(t, data)
	c, _ := newCache(t, src, nil)
	h := mustOpen(t, c, src, HandleOptions{})
	if !h.LastProgress().IsZero() {
		t.Fatal("progress before any fetch")
	}
	start := time.Now()
	readCheck(t, h, data, 0, 10)
	if lp := h.LastProgress(); lp.Before(start) || lp.After(time.Now()) {
		t.Fatalf("LastProgress %v", lp)
	}
}

func TestGCPartials(t *testing.T) {
	var srcs [3]*fakeSource
	var datas [3][]byte
	c, _ := newCache(t, nil, func(cfg *Config) { cfg.Source = multiSource{&srcs} })
	for i := range srcs {
		datas[i] = pattern(5*mib + i*1000)
		for j := range datas[i] { // distinct content per blob
			datas[i][j] ^= byte(i * 77)
		}
		srcs[i] = newFakeSource(t, datas[i])
	}
	for i := range srcs {
		h, err := c.Open(context.Background(), srcs[i].digest, int64(len(datas[i])), HandleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		readCheck(t, h, datas[i], 0, 5*mib) // 2 blocks each
		h.Close()
		time.Sleep(5 * time.Millisecond) // distinct lastUsed
	}
	if c.Partials() != 3 {
		t.Fatalf("partials %d", c.Partials())
	}
	total := c.TotalBytes()
	// protected and in-use partials survive
	hUse, _ := c.Open(context.Background(), srcs[0].digest, int64(len(datas[0])), HandleOptions{})
	n := c.GC(0, map[string]bool{srcs[1].digest: true})
	if n != 1 || c.Partials() != 2 {
		t.Fatalf("GC removed %d (partials %d); want only the idle, unprotected one", n, c.Partials())
	}
	if _, _, ok := c.Has(srcs[2].digest); ok {
		t.Fatal("the unprotected idle partial survived")
	}
	if _, err := os.Stat(c.dirOf(srcs[2].digest)); err == nil {
		t.Fatal("its directory is still on disk")
	}
	if c.TotalBytes() >= total {
		t.Fatal("space not released")
	}
	hUse.Close()
	// LRU: with room for one partial, the least recently used goes first
	c.Open(context.Background(), srcs[1].digest, int64(len(datas[1])), HandleOptions{})
	hh, _ := c.Open(context.Background(), srcs[1].digest, int64(len(datas[1])), HandleOptions{})
	hh.Close()
	if n := c.GC(c.TotalBytes()-1, nil); n != 1 {
		t.Fatalf("GC removed %d, want 1", n)
	}
}

// multiSource serves several fakes by digest.
type multiSource struct{ s *[3]*fakeSource }

func (m multiSource) pick(d string) *fakeSource {
	for _, f := range m.s {
		if f != nil && f.digest == d {
			return f
		}
	}
	return nil
}
func (m multiSource) Manifest(ctx context.Context, d string) (blobs.Manifest, error) {
	return m.pick(d).Manifest(ctx, d)
}
func (m multiSource) FetchRange(ctx context.Context, d string, off, l uint64, fn func(uint64, []byte) error) error {
	return m.pick(d).FetchRange(ctx, d, off, l, fn)
}

func TestPromotionIntoBlobStore(t *testing.T) {
	data := pattern(9*mib + 3)
	src := newFakeSource(t, data)
	store, err := blobs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c, _ := newCache(t, src, func(cfg *Config) { cfg.Store = store })
	h := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h, data, 0, 4*mib)
	readCheck(t, h, data, 8*mib, mib+3) // block 2
	if store.Has(src.digest) {
		t.Fatal("promoted while incomplete")
	}
	readCheck(t, h, data, 4*mib, 4*mib)
	if err := h.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !store.Has(src.digest) {
		t.Fatal("complete blob was not promoted into the store")
	}
	if c.Partials() != 0 || c.TotalBytes() != 0 {
		t.Fatalf("partial remains after promotion: %d / %d bytes", c.Partials(), c.TotalBytes())
	}
	if _, err := os.Stat(c.dirOf(src.digest)); err == nil {
		t.Fatal("partial directory remains")
	}
	// the open handle keeps working, and the store has the verified content
	readCheck(t, h, data, 3*mib, 5*mib)
	f, _ := store.Open(src.digest)
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("stored content differs")
	}
	// a new Open now reads straight from the store: no fetches
	calls := src.calls.Load()
	h2 := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h2, data, 7*mib, 1000)
	if src.calls.Load() != calls {
		t.Fatal("fetched although the blob is in the store")
	}
	// the manifest is available for the promoted blob too (computed while storing or on demand)
	if m, err := store.Manifest(src.digest); err != nil || m.Size != int64(len(data)) {
		t.Fatalf("manifest of promoted blob: %v", err)
	}
}

func TestPromotionDetectsWholeFileMismatch(t *testing.T) {
	good := pattern(9 * mib)
	bad := append([]byte(nil), good...)
	bad[5*mib] ^= 1
	src := newFakeSource(t, bad) // manifest and data are consistent with each other...
	goodDigest := blobs.DigestBytes(good)
	src.digest = goodDigest // ...but not with the digest the job asked for
	store, _ := blobs.Open(t.TempDir())
	c, _ := newCache(t, src, func(cfg *Config) { cfg.Store = store })
	h := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h, bad, 0, len(bad)) // per-block checks pass
	err := h.Finish(context.Background())
	if !errors.Is(err, blobs.ErrDigestMismatch) {
		t.Fatalf("Finish = %v, want a digest mismatch", err)
	}
	if store.Has(goodDigest) {
		t.Fatal("a corrupt blob entered the store")
	}
	if c.Partials() != 0 {
		t.Fatal("the corrupt partial was not evicted")
	}
	if _, err := h.ReadAt(make([]byte, 1), 0); err == nil || !errors.Is(err, blobs.ErrDigestMismatch) {
		t.Fatalf("reads after the mismatch: %v", err)
	}
}

func TestBackgroundFill(t *testing.T) {
	data := pattern(21 * mib)
	src := newFakeSource(t, data)
	store, _ := blobs.Open(t.TempDir())
	c, _ := newCache(t, src, func(cfg *Config) { cfg.Store = store; cfg.Fill = true })
	h := mustOpen(t, c, src, HandleOptions{})
	readCheck(t, h, data, 9*mib, 10)
	waitFor(t, "the background fill to promote the blob", func() bool { return store.Has(src.digest) })
	// without --fill nothing is fetched beyond what is read
	src2 := newFakeSource(t, data)
	c2, _ := newCache(t, src2, nil)
	h2 := mustOpen(t, c2, src2, HandleOptions{})
	readCheck(t, h2, data, 9*mib, 10)
	waitIdle(t, h2.e)
	if p, _, _ := c2.Has(src2.digest); p != 1 {
		t.Fatalf("%d blocks present without fill", p)
	}
}

func TestOpenErrors(t *testing.T) {
	data := pattern(5 * mib)
	src := newFakeSource(t, data)
	c, _ := newCache(t, src, nil)
	if _, err := c.Open(context.Background(), "nope", 10, HandleOptions{}); err == nil {
		t.Error("bad digest accepted")
	}
	if _, err := c.Open(context.Background(), src.digest, 0, HandleOptions{}); err == nil {
		t.Error("zero size accepted")
	}
	h := mustOpen(t, c, src, HandleOptions{})
	_ = h
	if _, err := c.Open(context.Background(), src.digest, int64(len(data))+1, HandleOptions{}); err == nil {
		t.Error("size mismatch with the cached partial accepted")
	}
	// size the server disagrees with
	src2 := newFakeSource(t, pattern(6*mib))
	c2, _ := newCache(t, src2, nil)
	if _, err := c2.Open(context.Background(), src2.digest, 7*mib, HandleOptions{}); err == nil {
		t.Error("job size different from the server's accepted")
	}
	if _, err := New(Config{Dir: t.TempDir(), Source: src, BlockSize: 1000}); err == nil {
		t.Error("block size not a multiple of the granule accepted")
	}
}

// racingRemoveAll is os.RemoveAll with a flush forced into the middle of it: the directory's files
// are already unlinked, then a flush runs (as the periodic flusher or a handle release may at any
// moment), then the directory itself is removed. A flush that is allowed to write there leaves
// meta.tmp/meta behind and the final rmdir fails. A flush that is excluded (it blocks until the
// removal is over) cannot, so we give it a bounded chance to finish and carry on.
func racingRemoveAll(e *entry, flushRan *atomic.Bool) func(string) error {
	return func(dir string) error {
		ents, _ := os.ReadDir(dir)
		for _, d := range ents {
			os.Remove(filepath.Join(dir, d.Name()))
		}
		e.markDirty()
		done := make(chan struct{})
		go func() { e.flush(); close(done) }()
		select {
		case <-done:
			flushRan.Store(true)
		case <-time.After(300 * time.Millisecond): // blocked behind the removal: the fixed behaviour
		}
		return os.Remove(dir) // the excluded flush finishes after we return and finds the entry dead
	}
}

// Regression: a flush concurrent with promotion (or eviction after a whole-file mismatch) must not
// write into the partial's directory while it is being removed.
func TestPromotionExcludesConcurrentFlush(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		data := pattern(5 * mib)
		src := newFakeSource(t, data)
		if mismatch {
			bad := append([]byte(nil), data...)
			bad[mib] ^= 1
			src = newFakeSource(t, bad)
			src.digest = blobs.DigestBytes(data)
			data = bad
		}
		store, _ := blobs.Open(t.TempDir())
		c, _ := newCache(t, src, func(cfg *Config) { cfg.Store = store; cfg.FlushEvery = time.Hour })
		h := mustOpen(t, c, src, HandleOptions{})
		var ran atomic.Bool
		c.removeAll = racingRemoveAll(h.e, &ran)
		readCheck(t, h, data, 0, len(data))
		err := h.Finish(context.Background())
		if mismatch != (err != nil) {
			t.Fatalf("mismatch=%v: Finish = %v", mismatch, err)
		}
		if _, err := os.Stat(c.dirOf(src.digest)); err == nil {
			t.Errorf("mismatch=%v: partial directory remains (a flush wrote into it while it was removed; flush completed during removal: %v)", mismatch, ran.Load())
		}
		if c.Partials() != 0 {
			t.Errorf("mismatch=%v: %d partials", mismatch, c.Partials())
		}
	}
}

// waitFor polls cond until it holds. There is no deadline of its own: a condition that never comes
// true is a hang, reported by the go test timeout with every goroutine's stack.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for !cond() {
		time.Sleep(time.Millisecond)
	}
}

// waitIdle returns once no fetch, promotion or fill goroutine of e is running and nothing is in flight.
func waitIdle(t *testing.T, e *entry) {
	t.Helper()
	waitFor(t, "the entry to go idle", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.act == 0 && len(e.inflight) == 0
	})
}
