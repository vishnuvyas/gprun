package blobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"gpurun/internal/pb"
)

func startServer(t *testing.T, store Store, opts ...grpc.ServerOption) pb.BlobsClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(opts...)
	pb.RegisterBlobsServer(srv, &Service{Store: store})
	go srv.Serve(lis)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); srv.Stop() })
	return pb.NewBlobsClient(conn)
}

func randBytes(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func TestGRPCRoundtripSmall(t *testing.T) {
	srvStore, _ := openStore(t)
	cli := startServer(t, srvStore)
	local, _ := openStore(t)
	ctx := context.Background()
	for _, n := range []int{0, 1, ChunkSize, ChunkSize + 1, 1 << 20} {
		data := randBytes(int64(n), n)
		d := mustPut(t, local, data)
		if err := Upload(ctx, cli, local, d); err != nil {
			t.Fatalf("n=%d upload: %v", n, err)
		}
		if !srvStore.Has(d) {
			t.Fatalf("n=%d not on server", n)
		}
		other, _ := openStore(t)
		if err := Download(ctx, cli, other, d); err != nil {
			t.Fatalf("n=%d download: %v", n, err)
		}
		if sz, err := other.Stat(d); err != nil || sz != int64(n) {
			t.Fatal(sz, err)
		}
	}
}

func TestServiceHasAndErrors(t *testing.T) {
	srvStore, _ := openStore(t)
	cli := startServer(t, srvStore)
	ctx := context.Background()
	d := mustPut(t, srvStore, []byte("present"))
	m := DigestBytes([]byte("absent"))
	resp, err := cli.Has(ctx, &pb.HasRequest{Digests: []string{d, m}})
	if err != nil || len(resp.Missing) != 1 || resp.Missing[0] != m {
		t.Fatal(resp, err)
	}
	if _, err := cli.Has(ctx, &pb.HasRequest{Digests: []string{d, "sha256:../../etc/passwd"}}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	get := func(req *pb.GetRequest) error {
		s, err := cli.Get(ctx, req)
		if err != nil {
			return err
		}
		_, err = s.Recv()
		return err
	}
	if err := get(&pb.GetRequest{Digest: m}); status.Code(err) != codes.NotFound {
		t.Fatal(err)
	}
	if err := get(&pb.GetRequest{Digest: "../x"}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	if err := get(&pb.GetRequest{Digest: d, Offset: 8}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	// offset == size: one empty eof chunk
	s, _ := cli.Get(ctx, &pb.GetRequest{Digest: d, Offset: 7})
	c, err := s.Recv()
	if err != nil || !c.Eof || len(c.Data) != 0 || c.Offset != 7 {
		t.Fatal(c, err)
	}
	// Put: bad digest, mismatch, no eof
	put := func(chunks ...*pb.BlobChunk) (*pb.BlobRef, error) {
		ps, err := cli.Put(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range chunks {
			if err := ps.Send(c); err != nil {
				break
			}
		}
		return ps.CloseAndRecv()
	}
	if _, err := put(&pb.BlobChunk{Digest: "sha256:zz", Eof: true}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	if _, err := put(&pb.BlobChunk{Digest: m, TotalSize: 3, Data: []byte("abc"), Eof: true}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	if srvStore.Has(m) {
		t.Fatal("corrupt blob stored")
	}
	if _, err := put(&pb.BlobChunk{Digest: DigestBytes([]byte("abc")), TotalSize: 3, Data: []byte("abc")}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	if _, err := put(); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	// existing blob with a lying total_size
	if _, err := put(&pb.BlobChunk{Digest: d, TotalSize: 99, Eof: true}); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	// idempotent put of an existing blob
	ref, err := put(&pb.BlobChunk{Digest: d, TotalSize: 7, Data: []byte("present"), Eof: true})
	if err != nil || ref.Digest != d || ref.Size != 7 {
		t.Fatal(ref, err)
	}
}

func TestPutCancel(t *testing.T) {
	srvStore, dir := openStore(t)
	cli := startServer(t, srvStore)
	data := randBytes(1, 1<<20)
	d := DigestBytes(data)
	ctx, cancel := context.WithCancel(context.Background())
	ps, _ := cli.Put(ctx)
	ps.Send(&pb.BlobChunk{Digest: d, TotalSize: uint64(len(data)), Data: data[:1000]})
	cancel()
	_, err := ps.CloseAndRecv()
	if status.Code(err) != codes.Canceled {
		t.Fatal(err)
	}
	// server releases the digest: a fresh upload works
	deadline := time.Now().Add(5 * time.Second)
	for srvStore.(PartialSizer).PartialSize(d) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	local, _ := openStore(t)
	local.Put(bytes.NewReader(data))
	if err := Upload(context.Background(), cli, local, d); err != nil {
		t.Fatal(err, dir)
	}
}

func TestConcurrentPutSameDigest(t *testing.T) {
	srvStore, _ := openStore(t)
	cli := startServer(t, srvStore)
	data := randBytes(9, 2<<20)
	local, _ := openStore(t)
	d := mustPut(t, local, data)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Upload(context.Background(), cli, local, d); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if !srvStore.Has(d) || srvStore.TotalSize() != int64(len(data)) {
		t.Fatal("server state", srvStore.TotalSize())
	}
}

type zeroish struct {
	seed int64
	n    int64
	r    *rand.Rand
}

func (z *zeroish) Read(p []byte) (int, error) {
	if z.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.n {
		p = p[:z.n]
	}
	z.r.Read(p)
	z.n -= int64(len(p))
	return len(p), nil
}

func TestLargeBlobStreaming(t *testing.T) {
	const size = 64 << 20
	local, _ := openStore(t)
	d, n, err := local.Put(&zeroish{n: size, r: rand.New(rand.NewSource(5))})
	if err != nil || n != size {
		t.Fatal(n, err)
	}
	srvStore, _ := openStore(t)
	cli := startServer(t, srvStore)

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var ms runtime.MemStats
		for {
			runtime.GC() // measure live data, not garbage
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peak.Load() {
				peak.Store(ms.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	ctx := context.Background()
	if err := Upload(ctx, cli, local, d); err != nil {
		t.Fatal(err)
	}
	dl, _ := openStore(t)
	if err := Download(ctx, cli, dl, d); err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-done
	if sz, _ := srvStore.Stat(d); sz != size {
		t.Fatal(sz)
	}
	if sz, _ := dl.Stat(d); sz != size {
		t.Fatal(sz)
	}
	used := peak.Load() - min(peak.Load(), base.HeapAlloc)
	t.Logf("peak live heap %d MiB over a %d MiB baseline", used>>20, base.HeapAlloc>>20)
	if used > 32<<20 {
		t.Fatalf("live heap grew by %d MiB for a 64 MiB blob: not streaming", used>>20)
	}
}

// flaky wraps a BlobsClient so Get streams die after N chunks (once per Arm).
type flaky struct {
	pb.BlobsClient
	failAfter atomic.Int32 // chunks to deliver before failing; <0 disabled
	offsets   []uint64
	mu        sync.Mutex
}

type flakyStream struct {
	pb.Blobs_GetClient
	left *atomic.Int32
	f    *flaky
}

func (f *flaky) Get(ctx context.Context, in *pb.GetRequest, opts ...grpc.CallOption) (pb.Blobs_GetClient, error) {
	f.mu.Lock()
	f.offsets = append(f.offsets, in.Offset)
	f.mu.Unlock()
	s, err := f.BlobsClient.Get(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	return &flakyStream{Blobs_GetClient: s, left: &f.failAfter, f: f}, nil
}

func (s *flakyStream) Recv() (*pb.BlobChunk, error) {
	if s.left.Load() == 0 {
		s.left.Store(-1) // fail once
		return nil, status.Error(codes.Unavailable, "injected failure")
	}
	if s.left.Load() > 0 {
		s.left.Add(-1)
	}
	return s.Blobs_GetClient.Recv()
}

func TestDownloadResumeAfterFailure(t *testing.T) {
	srvStore, _ := openStore(t)
	data := randBytes(3, ChunkSize*10+777)
	d := mustPut(t, srvStore, data)
	cli := &flaky{BlobsClient: startServer(t, srvStore)}
	cli.failAfter.Store(4)
	dl, _ := openStore(t)
	ctx := context.Background()
	err := Download(ctx, cli, dl, d)
	if status.Code(errors.Unwrap(err)) != codes.Unavailable && status.Code(err) != codes.Unavailable {
		t.Fatalf("expected injected failure, got %v", err)
	}
	if dl.Has(d) {
		t.Fatal("blob visible after failed download")
	}
	ps := dl.(PartialSizer).PartialSize(d)
	if ps != 4*ChunkSize {
		t.Fatalf("partial %d", ps)
	}
	if err := Download(ctx, cli, dl, d); err != nil {
		t.Fatal(err)
	}
	if cli.offsets[len(cli.offsets)-1] != uint64(ps) {
		t.Fatalf("resume offset %v", cli.offsets)
	}
	r, _ := dl.Open(d)
	got, _ := io.ReadAll(r)
	if !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
	// no-op when present
	n := len(cli.offsets)
	if err := Download(ctx, cli, dl, d); err != nil || len(cli.offsets) != n {
		t.Fatal("not a no-op", err)
	}
}

func TestDownloadCorruptPartialAndOddPartials(t *testing.T) {
	srvStore, _ := openStore(t)
	data := randBytes(4, ChunkSize*3)
	d := mustPut(t, srvStore, data)
	cli := &flaky{BlobsClient: startServer(t, srvStore)}
	cli.failAfter.Store(-1)
	ctx := context.Background()

	// corrupt partial (right length, wrong bytes): mismatch, discarded, retry succeeds
	dl, _ := openStore(t)
	w, _ := dl.NewWriter(d, int64(len(data)))
	w.Write(bytes.Repeat([]byte{1}, ChunkSize))
	CloseWriter(w)
	if err := Download(ctx, cli, dl, d); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("got %v", err)
	}
	if err := Download(ctx, cli, dl, d); err != nil {
		t.Fatal(err)
	}

	// partial larger than the blob: server rejects the offset, client restarts from zero
	dl2, _ := openStore(t)
	pp := filepath.Join(dl2.(*store).dir, "partial", d[7:])
	if err := os.WriteFile(pp, make([]byte, len(data)+10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Download(ctx, cli, dl2, d); err != nil {
		t.Fatal(err)
	}
	if !dl2.Has(d) {
		t.Fatal("not downloaded")
	}
}

func TestDownloadNotFoundAndBad(t *testing.T) {
	srvStore, _ := openStore(t)
	cli := startServer(t, srvStore)
	dl, _ := openStore(t)
	err := Download(context.Background(), cli, dl, DigestBytes([]byte("nope")))
	if !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := Download(context.Background(), cli, dl, "sha256:..%2f"); !errors.Is(err, ErrBadDigest) {
		t.Fatal(err)
	}
	if err := Upload(context.Background(), cli, dl, DigestBytes([]byte("nope"))); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

// countingClient counts Put calls and tracks concurrency of Get.
type countingClient struct {
	pb.BlobsClient
	puts     atomic.Int32
	gets     atomic.Int32
	inflight atomic.Int32
	maxSeen  atomic.Int32

	// rendezvous > 0: the first N Get calls all wait until N of them are in flight at once (so the
	// test observes the parallelism deterministically instead of hoping sleeps overlap).
	rendezvous int32
	arrived    atomic.Int32
	met        chan struct{}
	// onlyPass != "": Get calls for any other digest block until their context is cancelled.
	onlyPass string
}

func (c *countingClient) Put(ctx context.Context, opts ...grpc.CallOption) (pb.Blobs_PutClient, error) {
	c.puts.Add(1)
	return c.BlobsClient.Put(ctx, opts...)
}

func (c *countingClient) Get(ctx context.Context, in *pb.GetRequest, opts ...grpc.CallOption) (pb.Blobs_GetClient, error) {
	c.gets.Add(1)
	n := c.inflight.Add(1)
	for {
		m := c.maxSeen.Load()
		if n <= m || c.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	defer c.inflight.Add(-1)
	if c.rendezvous > 0 && c.arrived.Add(1) <= c.rendezvous {
		if c.arrived.Load() == c.rendezvous {
			close(c.met)
		}
		select {
		case <-c.met:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if c.onlyPass != "" && in.Digest != c.onlyPass {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.BlobsClient.Get(ctx, in, opts...)
}

func TestUploadSkipWhenHas(t *testing.T) {
	srvStore, _ := openStore(t)
	cli := &countingClient{BlobsClient: startServer(t, srvStore)}
	local, _ := openStore(t)
	d := mustPut(t, local, []byte("have me"))
	srvStore.Put(bytes.NewReader([]byte("have me")))
	if err := Upload(context.Background(), cli, local, d); err != nil || cli.puts.Load() != 0 {
		t.Fatal(err, cli.puts.Load())
	}
	d2 := mustPut(t, local, []byte("new one"))
	if err := UploadMissing(context.Background(), cli, local, []string{d, d2, d2}, 3); err != nil {
		t.Fatal(err)
	}
	if cli.puts.Load() != 1 || !srvStore.Has(d2) {
		t.Fatal(cli.puts.Load())
	}
	if err := UploadMissing(context.Background(), cli, local, []string{d, "bad"}, 3); !errors.Is(err, ErrBadDigest) {
		t.Fatal(err)
	}
	if err := UploadMissing(context.Background(), cli, local, []string{DigestBytes([]byte("not local"))}, 3); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := UploadMissing(context.Background(), cli, local, nil, 3); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadAllParallelism(t *testing.T) {
	srvStore, _ := openStore(t)
	cli := &countingClient{BlobsClient: startServer(t, srvStore), rendezvous: 3, met: make(chan struct{})}
	var ds []string
	for i := 0; i < 12; i++ {
		ds = append(ds, mustPut(t, srvStore, randBytes(int64(100+i), 1000+i)))
	}
	dl, _ := openStore(t)
	pre := ds[0]
	mustPut(t, dl, randBytes(100, 1000)) // already local: skipped
	if err := DownloadAll(context.Background(), cli, dl, append(ds, ds[1], pre), 3); err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if !dl.Has(d) {
			t.Fatal("missing", d)
		}
	}
	if cli.gets.Load() != 11 {
		t.Fatalf("gets %d", cli.gets.Load())
	}
	if m := cli.maxSeen.Load(); m != 3 {
		t.Fatalf("max concurrency %d", m)
	}
}

func TestDownloadAllErrorPropagation(t *testing.T) {
	srvStore, _ := openStore(t)
	missing := DigestBytes([]byte("missing blob"))
	// every Get except the one for the missing blob hangs until the first failure cancels it
	cli := &countingClient{BlobsClient: startServer(t, srvStore), onlyPass: missing}
	var ds []string
	for i := 0; i < 20; i++ {
		ds = append(ds, mustPut(t, srvStore, randBytes(int64(500+i), 100)))
	}
	list := append([]string{ds[0], missing}, ds[1:]...)
	dl, _ := openStore(t)
	err := DownloadAll(context.Background(), cli, dl, list, 2)
	if err == nil || !errors.Is(err, ErrNotFound) || !contains(err.Error(), missing) {
		t.Fatalf("err %v", err)
	}
	if cli.gets.Load() > 2 { // ds[0] and the missing blob were running; nothing else may start
		t.Fatalf("remaining downloads not canceled: %d gets", cli.gets.Load())
	}
	if err := DownloadAll(context.Background(), cli, dl, []string{"nope"}, 2); !errors.Is(err, ErrBadDigest) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := DownloadAll(ctx, cli, dl, ds[5:8], 2); err == nil {
		t.Fatal("canceled ctx accepted")
	}
}

func contains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

func TestServiceStoreErrorString(t *testing.T) {
	// toStatus mapping sanity
	for err, want := range map[error]codes.Code{
		ErrNotFound:                      codes.NotFound,
		fmt.Errorf("x: %w", ErrBadChunk): codes.InvalidArgument,
		ErrDigestMismatch:                codes.InvalidArgument,
		context.Canceled:                 codes.Canceled,
		errors.New("disk on fire"):       codes.Internal,
	} {
		if got := status.Code(toStatus(nil, err)); got != want {
			t.Errorf("%v: %v != %v", err, got, want)
		}
	}
}
