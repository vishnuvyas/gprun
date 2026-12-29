package submit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"gpurun/internal/pb"
)

func init() {
	retryInitial = time.Millisecond
	retryCap = 5 * time.Millisecond
}

func dig(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

type fakeServer struct {
	pb.UnimplementedBlobsServer

	mu    sync.Mutex
	blobs map[string][]byte
	puts  int
	hasN  int

	hasFailures int // Has fails UNAVAILABLE this many times first
	getBreakAt  int // first Get stream breaks (UNAVAILABLE) after this many bytes (0 = never)
	getCalls    []uint64
	getCorrupt  bool // Get serves flipped bytes

	events      []*pb.JobEvent
	watchBreak  int // first Watch breaks after this many events
	watchFroms  []uint64
	watchBroken bool

	submitted *pb.JobSpec
	info      *pb.JobInfo
}

func (f *fakeServer) Has(ctx context.Context, r *pb.HasRequest) (*pb.HasResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hasN++
	if f.hasFailures > 0 {
		f.hasFailures--
		return nil, status.Error(codes.Unavailable, "flaky")
	}
	var missing []string
	for _, d := range r.Digests {
		if _, ok := f.blobs[d]; !ok {
			missing = append(missing, d)
		}
	}
	return &pb.HasResponse{Missing: missing}, nil
}

func (f *fakeServer) Put(st grpc.ClientStreamingServer[pb.BlobChunk, pb.BlobRef]) error {
	var data []byte
	var digest string
	var total uint64
	for {
		ch, err := st.Recv()
		if err != nil {
			return err
		}
		if digest == "" {
			digest, total = ch.Digest, ch.TotalSize
		}
		if ch.Offset != uint64(len(data)) {
			return status.Error(codes.InvalidArgument, "bad offset")
		}
		if len(ch.Data) > 1<<20 {
			return status.Error(codes.InvalidArgument, "chunk too large")
		}
		data = append(data, ch.Data...)
		if ch.Eof {
			break
		}
	}
	if uint64(len(data)) != total || dig(data) != digest {
		return status.Error(codes.InvalidArgument, "digest or size mismatch")
	}
	f.mu.Lock()
	f.blobs[digest] = data
	f.puts++
	f.mu.Unlock()
	return st.SendAndClose(&pb.BlobRef{Digest: digest, Size: uint64(len(data))})
}

func (f *fakeServer) Get(r *pb.GetRequest, st grpc.ServerStreamingServer[pb.BlobChunk]) error {
	f.mu.Lock()
	data, ok := f.blobs[r.Digest]
	first := len(f.getCalls) == 0
	f.getCalls = append(f.getCalls, r.Offset)
	f.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "no such blob")
	}
	out := append([]byte(nil), data...)
	if f.getCorrupt && len(out) > 0 {
		out[0] ^= 0xff
	}
	const piece = 1000
	sent := 0
	for off := int(r.Offset); off < len(out) || off == 0 && len(out) == 0; {
		end := off + piece
		if end > len(out) {
			end = len(out)
		}
		ch := &pb.BlobChunk{Digest: r.Digest, Offset: uint64(off), Data: out[off:end], Eof: end == len(out), TotalSize: uint64(len(out))}
		if err := st.Send(ch); err != nil {
			return err
		}
		sent += end - off
		off = end
		if first && f.getBreakAt > 0 && sent >= f.getBreakAt && off < len(out) {
			return status.Error(codes.Unavailable, "connection dropped")
		}
		if off >= len(out) {
			break
		}
	}
	return nil
}

func (f *fakeServer) Submit(ctx context.Context, r *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	f.mu.Lock()
	f.submitted = r.Spec
	f.mu.Unlock()
	return &pb.SubmitResponse{JobId: "j-1"}, nil
}

func (f *fakeServer) GetJob(ctx context.Context, r *pb.JobRef) (*pb.JobInfo, error) {
	return f.info, nil
}

func (f *fakeServer) Watch(r *pb.WatchRequest, st grpc.ServerStreamingServer[pb.JobEvent]) error {
	f.mu.Lock()
	f.watchFroms = append(f.watchFroms, r.FromSeq)
	broken := f.watchBroken
	f.watchBroken = true
	f.mu.Unlock()
	n := 0
	for _, ev := range f.events {
		if ev.Seq <= r.FromSeq {
			continue
		}
		if !broken && f.watchBreak > 0 && n == f.watchBreak {
			return status.Error(codes.Unavailable, "stream broke")
		}
		if err := st.Send(ev); err != nil {
			return err
		}
		n++
	}
	return nil
}

type env struct {
	f *fakeServer
	c *Client
}

func newEnv(t *testing.T) *env {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	f := &fakeServer{blobs: map[string][]byte{}}
	gs := grpc.NewServer()
	pb.RegisterJobsServer(gs, &jobsAdapter{f: f})
	pb.RegisterBlobsServer(gs, f)
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	c := New(conn)
	t.Cleanup(func() { c.Close() })
	return &env{f, c}
}

// jobsAdapter maps the fake's Get (blob) vs Get (job) name clash: Jobs.Get is separate.
type jobsAdapter struct {
	pb.UnimplementedJobsServer
	f *fakeServer
}

func (j *jobsAdapter) Submit(ctx context.Context, r *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	return j.f.Submit(ctx, r)
}
func (j *jobsAdapter) Get(ctx context.Context, r *pb.JobRef) (*pb.JobInfo, error) {
	return j.f.GetJob(ctx, r)
}
func (j *jobsAdapter) List(context.Context, *pb.ListRequest) (*pb.ListResponse, error) {
	return &pb.ListResponse{Jobs: []*pb.JobInfo{j.f.info}}, nil
}
func (j *jobsAdapter) Watch(r *pb.WatchRequest, st grpc.ServerStreamingServer[pb.JobEvent]) error {
	return j.f.Watch(r, st)
}
func (j *jobsAdapter) Cancel(context.Context, *pb.JobRef) (*pb.CancelResponse, error) {
	return &pb.CancelResponse{Status: pb.JobStatus_CANCELED}, nil
}
func (j *jobsAdapter) Workers(context.Context, *pb.WorkersRequest) (*pb.WorkersResponse, error) {
	return &pb.WorkersResponse{Workers: []*pb.WorkerInfo{{Name: "w1"}}}, nil
}

func TestUploadDedupeAndVerify(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	big := bytes.Repeat([]byte("abcdefgh"), 100_000) // 800 KB: multiple chunks
	var events []bool
	e.c.OnUpload = func(_ string, _ *pb.BlobRef, up bool) { events = append(events, up) }

	for _, data := range [][]byte{big, {}, []byte("x"), bytes.Repeat([]byte("z"), chunkSize)} {
		ref, err := e.c.UploadBytes(ctx, "b", data)
		if err != nil {
			t.Fatal(err)
		}
		if ref.Digest != dig(data) || ref.Size != uint64(len(data)) {
			t.Fatalf("ref %v", ref)
		}
		if !bytes.Equal(e.f.blobs[ref.Digest], data) {
			t.Fatalf("stored bytes differ (len %d)", len(data))
		}
	}
	puts := e.f.puts
	// Same bytes again: Has says present, no Put.
	if _, err := e.c.UploadBytes(ctx, "again", big); err != nil {
		t.Fatal(err)
	}
	if e.f.puts != puts {
		t.Fatalf("re-upload did Put again (%d -> %d)", puts, e.f.puts)
	}
	if got := events[len(events)-1]; got {
		t.Fatalf("expected uploaded=false on dedupe, events=%v", events)
	}

	// UploadFile
	p := filepath.Join(t.TempDir(), "f.bin")
	os.WriteFile(p, []byte("file contents"), 0o644)
	ref, err := e.c.UploadFile(ctx, p)
	if err != nil || ref.Digest != dig([]byte("file contents")) {
		t.Fatalf("UploadFile: %v %v", ref, err)
	}
	if _, err := e.c.UploadFile(ctx, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestUploadRetriesHas(t *testing.T) {
	e := newEnv(t)
	e.f.hasFailures = 2
	if _, err := e.c.UploadBytes(context.Background(), "x", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if e.f.hasN != 3 {
		t.Fatalf("Has calls: %d", e.f.hasN)
	}
}

func TestUploadRejectsWrongServerRef(t *testing.T) {
	// A server answering Put with a different ref must be detected.
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	pb.RegisterBlobsServer(gs, &liarBlobs{})
	go gs.Serve(lis)
	defer gs.Stop()
	conn, _ := grpc.NewClient("passthrough:///x",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	c := New(conn)
	defer c.Close()
	_, err := c.UploadBytes(context.Background(), "x", []byte("data"))
	if err == nil || !strings.Contains(err.Error(), "server stored") {
		t.Fatalf("err=%v", err)
	}
}

type liarBlobs struct{ pb.UnimplementedBlobsServer }

func (liarBlobs) Has(_ context.Context, r *pb.HasRequest) (*pb.HasResponse, error) {
	return &pb.HasResponse{Missing: r.Digests}, nil
}
func (liarBlobs) Put(st grpc.ClientStreamingServer[pb.BlobChunk, pb.BlobRef]) error {
	for {
		ch, err := st.Recv()
		if err != nil {
			return err
		}
		if ch.Eof {
			return st.SendAndClose(&pb.BlobRef{Digest: dig([]byte("other")), Size: 5})
		}
	}
}

func TestSubmitGetListCancelWorkers(t *testing.T) {
	e := newEnv(t)
	e.f.info = &pb.JobInfo{JobId: "j-1", Status: pb.JobStatus_RUNNING}
	ctx := context.Background()
	id, err := e.c.Submit(ctx, &pb.JobSpec{Name: "n"})
	if err != nil || id != "j-1" || e.f.submitted.Name != "n" {
		t.Fatalf("submit %q %v", id, err)
	}
	if i, err := e.c.Get(ctx, id); err != nil || i.Status != pb.JobStatus_RUNNING {
		t.Fatalf("get %v %v", i, err)
	}
	if l, err := e.c.List(ctx, nil, 0, ""); err != nil || len(l) != 1 {
		t.Fatalf("list %v %v", l, err)
	}
	if s, err := e.c.Cancel(ctx, id); err != nil || s != pb.JobStatus_CANCELED {
		t.Fatalf("cancel %v %v", s, err)
	}
	if w, err := e.c.Workers(ctx); err != nil || len(w) != 1 || w[0].Name != "w1" {
		t.Fatalf("workers %v %v", w, err)
	}
}

func TestWatchResume(t *testing.T) {
	e := newEnv(t)
	for i := uint64(1); i <= 7; i++ {
		e.f.events = append(e.f.events, &pb.JobEvent{JobId: "j", Seq: i, Json: []byte(`{"type":"x"}`)})
	}
	e.f.watchBreak = 3
	var seqs []uint64
	err := e.c.Watch(context.Background(), "j", 0, true, func(ev *pb.JobEvent) error {
		seqs = append(seqs, ev.Seq)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{1, 2, 3, 4, 5, 6, 7}
	if len(seqs) != len(want) {
		t.Fatalf("seqs %v", seqs)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("seqs %v", seqs)
		}
	}
	if len(e.f.watchFroms) != 2 || e.f.watchFroms[0] != 0 || e.f.watchFroms[1] != 3 {
		t.Fatalf("from_seq per attempt: %v", e.f.watchFroms)
	}
}

func TestWatchCallbackError(t *testing.T) {
	e := newEnv(t)
	e.f.events = []*pb.JobEvent{{Seq: 1}, {Seq: 2}}
	boom := errors.New("boom")
	err := e.c.Watch(context.Background(), "j", 0, false, func(ev *pb.JobEvent) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
}

func TestDownloadResume(t *testing.T) {
	e := newEnv(t)
	data := bytes.Repeat([]byte("0123456789"), 500) // 5000 bytes, 1000-byte pieces
	ref, err := e.c.UploadBytes(context.Background(), "d", data)
	if err != nil {
		t.Fatal(err)
	}
	e.f.getBreakAt = 2000
	var buf bytes.Buffer
	if err := e.c.Download(context.Background(), ref, &buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), data) {
		t.Fatal("content differs after resume")
	}
	if len(e.f.getCalls) != 2 || e.f.getCalls[0] != 0 || e.f.getCalls[1] != 2000 {
		t.Fatalf("Get offsets: %v", e.f.getCalls)
	}
}

func TestDownloadDigestMismatch(t *testing.T) {
	e := newEnv(t)
	ref, _ := e.c.UploadBytes(context.Background(), "d", []byte("hello world"))
	e.f.getCorrupt = true
	var buf bytes.Buffer
	err := e.c.Download(context.Background(), ref, &buf)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("err=%v", err)
	}
	// wrong declared size
	e.f.getCorrupt = false
	bad := &pb.BlobRef{Digest: ref.Digest, Size: ref.Size + 1}
	if err := e.c.Download(context.Background(), bad, io.Discard); err == nil {
		t.Fatal("size mismatch accepted")
	}
}

func TestFetchOutputsSafe(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.c.UploadBytes(ctx, "a", []byte("AAA"))
	b, _ := e.c.UploadBytes(ctx, "b", []byte("BBB"))

	dir := filepath.Join(t.TempDir(), "out")
	info := &pb.JobInfo{Outputs: []*pb.OutputFile{{Path: "r.txt", Blob: a}, {Path: "sub/dir/x.bin", Blob: b}}}
	if err := e.c.FetchOutputs(ctx, info, dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "r.txt")); string(got) != "AAA" {
		t.Fatalf("r.txt=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "sub/dir/x.bin")); string(got) != "BBB" {
		t.Fatalf("x.bin=%q", got)
	}
	// overwriting an existing file works
	if err := e.c.FetchOutputs(ctx, info, dir); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"../evil", "a/../../evil", "/etc/evil", "", "a//b", "./a", "a/.", "x\x00y", `a\b`} {
		parent := t.TempDir()
		d := filepath.Join(parent, "out")
		err := e.c.FetchOutputs(ctx, &pb.JobInfo{Outputs: []*pb.OutputFile{{Path: "ok.txt", Blob: a}, {Path: bad, Blob: b}}}, d)
		if err == nil {
			t.Errorf("path %q accepted", bad)
			continue
		}
		// validation happens before any download: nothing written, nothing escaped
		if _, serr := os.Stat(filepath.Join(d, "ok.txt")); serr == nil {
			t.Errorf("path %q: partial write before validation", bad)
		}
		if ents, _ := os.ReadDir(parent); len(ents) > 1 {
			t.Errorf("path %q: stray files in parent: %v", bad, ents)
		}
	}
	if _, err := os.Stat("/etc/evil"); err == nil {
		t.Fatal("wrote /etc/evil")
	}

	// duplicates and file/dir clashes
	for _, outs := range [][]*pb.OutputFile{
		{{Path: "a", Blob: a}, {Path: "a", Blob: b}},
		{{Path: "a", Blob: a}, {Path: "a/b", Blob: b}},
		{{Path: "x", Blob: &pb.BlobRef{Digest: "sha256:zz", Size: 1}}},
	} {
		if err := e.c.FetchOutputs(ctx, &pb.JobInfo{Outputs: outs}, filepath.Join(t.TempDir(), "o")); err == nil {
			t.Errorf("accepted %v", outs)
		}
	}
}

func TestFetchOutputsSymlinkInDir(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.c.UploadBytes(ctx, "a", []byte("AAA"))
	outside := t.TempDir()
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	err := e.c.FetchOutputs(ctx, &pb.JobInfo{Outputs: []*pb.OutputFile{{Path: "link/x", Blob: a}}}, dir)
	if err == nil {
		t.Fatal("followed a symlinked directory")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Fatalf("wrote outside: %v", ents)
	}
	// a symlink at the file target is replaced, not followed
	victim := filepath.Join(outside, "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	os.Symlink(victim, filepath.Join(dir, "f"))
	if err := e.c.FetchOutputs(ctx, &pb.JobInfo{Outputs: []*pb.OutputFile{{Path: "f", Blob: a}}}, dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep" {
		t.Fatalf("victim overwritten: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "f")); string(got) != "AAA" {
		t.Fatalf("f=%q", got)
	}
}

func TestFetchOutputsDigestMismatchLeavesNoFile(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.c.UploadBytes(ctx, "a", []byte("AAA"))
	e.f.getCorrupt = true
	dir := t.TempDir()
	if err := e.c.FetchOutputs(ctx, &pb.JobInfo{Outputs: []*pb.OutputFile{{Path: "r", Blob: a}}}, dir); err == nil {
		t.Fatal("mismatch accepted")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("leftover files: %v", ents)
	}
}

func TestDialValidation(t *testing.T) {
	if _, err := Dial(context.Background(), Options{}); err == nil {
		t.Fatal("empty addr accepted")
	}
	c, err := Dial(context.Background(), Options{Addr: "127.0.0.1:1", Insecure: true, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}
