package blobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"gpurun/internal/pb"
)

func getRange(t *testing.T, cli pb.BlobsClient, d string, off, length uint64) ([]byte, []*pb.BlobChunk, error) {
	t.Helper()
	st, err := cli.Get(context.Background(), &pb.GetRequest{Digest: d, Offset: off, Length: length})
	if err != nil {
		return nil, nil, err
	}
	var out []byte
	var chunks []*pb.BlobChunk
	for {
		c, err := st.Recv()
		if err != nil {
			if err.Error() == "EOF" {
				return out, chunks, nil
			}
			return out, chunks, err
		}
		chunks = append(chunks, c)
		out = append(out, c.Data...)
	}
}

func TestGetRange(t *testing.T) {
	store, _ := openStore(t)
	svc := &Service{Store: store}
	cli := startServerSvc(t, svc)
	data := randBytes(7, 3*Granule+12345)
	d := mustPut(t, store, data)
	size := uint64(len(data))
	cases := []struct {
		name        string
		off, length uint64
		code        codes.Code
	}{
		{"middle", 1000, 5000, codes.OK},
		{"first byte", 0, 1, codes.OK},
		{"last byte", size - 1, 1, codes.OK},
		{"whole via length", 0, size, codes.OK},
		{"granule boundary start", Granule, 1000, codes.OK},
		{"ends exactly at a granule", Granule - 10, 10, codes.OK},
		{"crosses a granule", Granule - 10, 20, codes.OK},
		{"spans chunk sizes", 100, ChunkSize*2 + 7, codes.OK},
		{"to the end (length 0)", size - 100, 0, codes.OK},
		{"offset at EOF, length 0", size, 0, codes.OK},
		{"offset beyond EOF", size + 1, 0, codes.InvalidArgument},
		{"range runs past EOF by one", size - 10, 11, codes.InvalidArgument},
		{"offset at EOF with length", size, 1, codes.InvalidArgument},
		{"huge length (overflow)", 10, ^uint64(0), codes.InvalidArgument},
		{"huge offset (overflow)", ^uint64(0), 5, codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, chunks, err := getRange(t, cli, d, tc.off, tc.length)
			if tc.code != codes.OK {
				if status.Code(err) != tc.code {
					t.Fatalf("err = %v, want %v", err, tc.code)
				}
				if len(got) != 0 {
					t.Fatalf("data sent before the error: %d bytes", len(got))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			end := size
			if tc.length > 0 {
				end = tc.off + tc.length
			}
			if !bytes.Equal(got, data[tc.off:end]) {
				t.Fatalf("wrong bytes (%d, want %d)", len(got), end-tc.off)
			}
			if chunks[0].Digest != d || chunks[0].TotalSize != size {
				t.Errorf("first chunk: digest %q total %d", chunks[0].Digest, chunks[0].TotalSize)
			}
			if !chunks[len(chunks)-1].Eof {
				t.Error("last chunk of a range has no eof")
			}
			for i, c := range chunks {
				if i > 0 && c.Offset != chunks[i-1].Offset+uint64(len(chunks[i-1].Data)) {
					t.Errorf("chunk %d offset %d", i, c.Offset)
				}
				if i < len(chunks)-1 && c.Eof {
					t.Error("eof before the last chunk")
				}
				if len(c.Data) > ChunkSize {
					t.Errorf("chunk of %d bytes", len(c.Data))
				}
			}
		})
	}
	// a range reads only the range: counters see exactly the requested bytes
	before := svc.Stats()
	if _, _, err := getRange(t, cli, d, 2*Granule, 4096); err != nil {
		t.Fatal(err)
	}
	after := svc.Stats()
	if after.BytesSent-before.BytesSent != 4096 || after.RangeGets-before.RangeGets != 1 || after.Gets-before.Gets != 1 {
		t.Errorf("stats %+v -> %+v", before, after)
	}
}

func TestGetRangeDoesNotReadTheWholeBlob(t *testing.T) {
	// A store whose Open returns a reader that fails if anything outside the range is read.
	base, _ := openStore(t)
	data := randBytes(9, 5*Granule)
	d := mustPut(t, base, data)
	rs := &watchStore{Store: base}
	if err := SendRange(rs, d, 3*Granule, 100, func(*pb.BlobChunk) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if rs.read != 100 || rs.maxPos != 3*Granule+100 {
		t.Fatalf("read %d bytes, max position %d", rs.read, rs.maxPos)
	}
}

type watchStore struct {
	Store
	read   int64
	maxPos int64
}

func (w *watchStore) Open(d string) (io.ReadSeekCloser, error) {
	f, err := w.Store.Open(d)
	if err != nil {
		return nil, err
	}
	return &watchFile{ReadSeekCloser: f, w: w}, nil
}

type watchFile struct {
	io.ReadSeekCloser
	w   *watchStore
	pos int64
}

func (f *watchFile) Seek(off int64, whence int) (int64, error) {
	n, err := f.ReadSeekCloser.Seek(off, whence)
	f.pos = n
	return n, err
}

func (f *watchFile) Read(p []byte) (int, error) {
	n, err := f.ReadSeekCloser.Read(p)
	f.pos += int64(n)
	f.w.read += int64(n)
	if f.pos > f.w.maxPos {
		f.w.maxPos = f.pos
	}
	return n, err
}

func startServerSvc(t *testing.T, svc pb.BlobsServer) pb.BlobsClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	pb.RegisterBlobsServer(srv, svc)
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

func TestManifest(t *testing.T) {
	store, dir := openStore(t)
	cli := startServerSvc(t, &Service{Store: store})
	for _, n := range []int{0, 1, Granule - 1, Granule, Granule + 1, 5*Granule + 17} {
		data := randBytes(int64(n)+1, n)
		d := mustPut(t, store, data)
		m, err := FetchManifest(context.Background(), cli, d)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if m.Size != int64(n) || int64(len(m.Hashes)) != 32*Granules(int64(n)) {
			t.Fatalf("n=%d: size %d, %d hash bytes", n, m.Size, len(m.Hashes))
		}
		for g := 0; g*Granule < n; g++ {
			end := (g + 1) * Granule
			if end > n {
				end = n
			}
			want := sha256.Sum256(data[g*Granule : end])
			if !bytes.Equal(m.Hashes[g*32:(g+1)*32], want[:]) {
				t.Fatalf("n=%d: granule %d hash wrong", n, g)
			}
		}
	}
	// a blob stored before manifests existed (sidecar missing) is hashed on first request
	data := randBytes(99, 3*Granule+5)
	d := mustPut(t, store, data)
	os.Remove(filepath.Join(dir, "manifest", d[len(Prefix):]))
	m, err := FetchManifest(context.Background(), cli, d)
	if err != nil || int64(len(m.Hashes)) != 32*4 {
		t.Fatalf("recomputed manifest: %v (%d bytes)", err, len(m.Hashes))
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest", d[len(Prefix):])); err != nil {
		t.Error("recomputed manifest was not persisted")
	}
	// a corrupt sidecar (wrong length) is replaced
	os.WriteFile(filepath.Join(dir, "manifest", d[len(Prefix):]), []byte("junk"), 0o600)
	if m2, err := FetchManifest(context.Background(), cli, d); err != nil || !bytes.Equal(m2.Hashes, m.Hashes) {
		t.Fatalf("after corrupt sidecar: %v", err)
	}
	// unknown blob, bad digest, paging bounds
	if _, err := FetchManifest(context.Background(), cli, DigestBytes([]byte("nope"))); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown blob: %v", err)
	}
	if _, err := cli.Manifest(context.Background(), &pb.ManifestRequest{Digest: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad digest: %v", err)
	}
	if _, err := cli.Manifest(context.Background(), &pb.ManifestRequest{Digest: d, First: 99}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("first beyond total: %v", err)
	}
	r, err := cli.Manifest(context.Background(), &pb.ManifestRequest{Digest: d, First: 1, Max: 2})
	if err != nil || len(r.Hashes) != 64 || r.First != 1 || r.Total != 4 {
		t.Errorf("page: %v %+v", err, r)
	}
}

// Resumed uploads recompute the manifest at commit; hardlink-free Adopt consumes the file.
func TestManifestFromResumedWriterAndAdopt(t *testing.T) {
	store, dir := openStore(t)
	data := randBytes(3, 2*Granule+99)
	d := DigestBytes(data)
	w, err := store.NewWriter(d, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data[:Granule+5])
	CloseWriter(w)
	w, err = store.NewWriter(d, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data[Granule+5:])
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	m, err := store.Manifest(d)
	if err != nil || int64(len(m.Hashes)) != 96 {
		t.Fatalf("%v %d", err, len(m.Hashes))
	}
	want := sha256.Sum256(data[2*Granule:])
	if !bytes.Equal(m.Hashes[64:], want[:]) {
		t.Fatal("resumed writer produced a wrong manifest")
	}

	// Adopt
	tmp := filepath.Join(t.TempDir(), "f")
	other := randBytes(4, 1000)
	os.WriteFile(tmp, other, 0o644)
	od := DigestBytes(other)
	if err := store.Adopt(od, tmp); err != nil {
		t.Fatal(err)
	}
	if !store.Has(od) {
		t.Fatal("adopted blob missing")
	}
	if _, err := os.Stat(tmp); err == nil {
		t.Fatal("adopted file not consumed")
	}
	if sz, _ := store.Stat(od); sz != 1000 {
		t.Fatalf("size %d", sz)
	}
	if err := store.Adopt("bad", tmp); !errors.Is(err, ErrBadDigest) {
		t.Fatal(err)
	}
	if err := store.Adopt(od, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing source accepted")
	}
	if m, err := store.Manifest(od); err != nil || len(m.Hashes) != 32 {
		t.Fatalf("manifest of adopted blob: %v", err)
	}
	// GC removes the manifest sidecar with the blob
	store.Remove(od)
	if _, err := os.Stat(filepath.Join(dir, "manifest", od[len(Prefix):])); err == nil {
		t.Fatal("manifest sidecar outlived its blob")
	}
}

func TestFetchRangeValidatesTheStream(t *testing.T) {
	store, _ := openStore(t)
	data := randBytes(5, 3*Granule)
	d := mustPut(t, store, data)
	good := startServerSvc(t, &Service{Store: store})
	var got []byte
	err := FetchRange(context.Background(), good, d, 100, 2*Granule, func(off uint64, p []byte) error {
		if off != 100+uint64(len(got)) {
			t.Fatalf("offset %d", off)
		}
		got = append(got, p...)
		return nil
	})
	if err != nil || !bytes.Equal(got, data[100:100+2*Granule]) {
		t.Fatalf("%v", err)
	}
	if err := FetchRange(context.Background(), good, d, 0, 0, nil); err == nil {
		t.Error("zero length accepted")
	}
	if err := FetchRange(context.Background(), good, d, 5, 3*Granule, nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("out of range: %v", err)
	}
	cbErr := errors.New("stop")
	if err := FetchRange(context.Background(), good, d, 0, 2*Granule, func(uint64, []byte) error { return cbErr }); !errors.Is(err, cbErr) {
		t.Errorf("callback error: %v", err)
	}
	// misbehaving servers
	for name, mk := range map[string]func() []*pb.BlobChunk{
		"short": func() []*pb.BlobChunk {
			return []*pb.BlobChunk{{Digest: d, Offset: 0, Data: make([]byte, 5), Eof: true, TotalSize: 100}}
		},
		"gap": func() []*pb.BlobChunk {
			return []*pb.BlobChunk{{Digest: d, Offset: 0, Data: make([]byte, 4)}, {Offset: 9, Data: make([]byte, 6), Eof: true}}
		},
		"wrong digest": func() []*pb.BlobChunk {
			return []*pb.BlobChunk{{Digest: DigestBytes([]byte("other")), Offset: 0, Data: make([]byte, 10), Eof: true}}
		},
		"too much": func() []*pb.BlobChunk {
			return []*pb.BlobChunk{{Digest: d, Offset: 0, Data: make([]byte, 11), Eof: true}}
		},
		"no eof, stream just ends": func() []*pb.BlobChunk {
			return []*pb.BlobChunk{{Digest: d, Offset: 0, Data: make([]byte, 4)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := startServerSvc(t, &scriptedBlobs{chunks: mk()})
			err := FetchRange(context.Background(), bad, d, 0, 10, func(uint64, []byte) error { return nil })
			if err == nil {
				t.Fatal("accepted a bad stream")
			}
		})
	}
}

type scriptedBlobs struct {
	pb.UnimplementedBlobsServer
	chunks []*pb.BlobChunk
}

func (s *scriptedBlobs) Get(_ *pb.GetRequest, st pb.Blobs_GetServer) error {
	for _, c := range s.chunks {
		if err := st.Send(c); err != nil {
			return err
		}
	}
	return nil
}
