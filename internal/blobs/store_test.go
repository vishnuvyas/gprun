package blobs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/pb"
)

func openStore(t *testing.T) (Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "blobs")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func mustPut(t *testing.T, s Store, data []byte) string {
	t.Helper()
	d, n, err := s.Put(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(data)) || d != DigestBytes(data) {
		t.Fatalf("put result %s %d", d, n)
	}
	return d
}

func TestPutGetHasStat(t *testing.T) {
	s, _ := openStore(t)
	data := []byte("hello blobs")
	d := mustPut(t, s, data)
	if !s.Has(d) {
		t.Fatal("not has")
	}
	if n, err := s.Stat(d); err != nil || n != int64(len(data)) {
		t.Fatal(n, err)
	}
	r, err := s.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("content")
	}
	if s.TotalSize() != int64(len(data)) {
		t.Fatal(s.TotalSize())
	}
	missing := DigestBytes([]byte("nope"))
	if s.Has(missing) {
		t.Fatal("has missing")
	}
	if _, err := s.Stat(missing); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Open(missing); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	// PutFile
	p := filepath.Join(t.TempDir(), "f")
	os.WriteFile(p, data, 0o644)
	d2, n, err := s.PutFile(p)
	if err != nil || d2 != d || n != int64(len(data)) {
		t.Fatal(d2, n, err)
	}
	if s.TotalSize() != int64(len(data)) {
		t.Fatal("dedupe total")
	}
}

func TestPutIdempotentAndConcurrent(t *testing.T) {
	s, dir := openStore(t)
	data := bytes.Repeat([]byte("x"), 3<<20)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, n, err := s.Put(bytes.NewReader(data))
			if err != nil || n != int64(len(data)) || d != DigestBytes(data) {
				t.Error(d, n, err)
			}
		}()
	}
	wg.Wait()
	if s.TotalSize() != int64(len(data)) {
		t.Fatal("total", s.TotalSize())
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(ents) != 0 {
		t.Fatalf("leftover tmp %v", ents)
	}
	// file is 0444
	d := DigestBytes(data)
	fi, err := os.Stat(filepath.Join(dir, "sha256", d[7:9], d[7:]))
	if err != nil || fi.Mode().Perm() != 0o444 {
		t.Fatal(fi, err)
	}
}

func TestEmptyAndOneByte(t *testing.T) {
	s, _ := openStore(t)
	e := mustPut(t, s, nil)
	o := mustPut(t, s, []byte{7})
	if n, _ := s.Stat(e); n != 0 {
		t.Fatal(n)
	}
	if n, _ := s.Stat(o); n != 1 {
		t.Fatal(n)
	}
	w, err := s.NewWriter(DigestBytes([]byte("zz")), 2)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("zz"))
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestBadDigests(t *testing.T) {
	s, dir := openStore(t)
	outside := filepath.Join(filepath.Dir(dir), "secret")
	os.WriteFile(outside, []byte("s"), 0o644)
	bads := []string{
		"", "sha256:", "sha256:../../secret", "sha256:" + strings.Repeat("A", 64),
		"sha256:" + strings.Repeat("a", 63), "sha256:" + strings.Repeat("a", 65),
		"md5:" + strings.Repeat("a", 64), "../" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("a", 60) + "/../", "sha256:" + strings.Repeat("a", 63) + "\x00",
		strings.Repeat("a", 64),
	}
	for _, d := range bads {
		if ValidDigest(d) || s.Has(d) {
			t.Errorf("%q valid", d)
		}
		if _, err := s.Stat(d); !errors.Is(err, ErrBadDigest) {
			t.Errorf("stat %q: %v", d, err)
		}
		if _, err := s.Open(d); !errors.Is(err, ErrBadDigest) {
			t.Errorf("open %q: %v", d, err)
		}
		if _, err := s.NewWriter(d, 1); !errors.Is(err, ErrBadDigest) {
			t.Errorf("writer %q: %v", d, err)
		}
		if err := s.Link(d, filepath.Join(t.TempDir(), "x")); !errors.Is(err, ErrBadDigest) {
			t.Errorf("link %q: %v", d, err)
		}
		if err := s.Remove(d); !errors.Is(err, ErrBadDigest) {
			t.Errorf("remove %q: %v", d, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("outside file touched")
	}
}

func TestWriterResume(t *testing.T) {
	s, _ := openStore(t)
	data := bytes.Repeat([]byte("0123456789"), 1000)
	d := DigestBytes(data)
	w, err := s.NewWriter(d, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data[:4321])
	if _, err := s.NewWriter(d, int64(len(data))); !errors.Is(err, ErrBusy) {
		t.Fatalf("second writer: %v", err)
	}
	CloseWriter(w) // "crash"
	if s.Has(d) {
		t.Fatal("partial exposed")
	}
	if s.(PartialSizer).PartialSize(d) != 4321 {
		t.Fatal("partial size")
	}
	w2, err := s.NewWriter(d, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if w2.Offset() != 4321 {
		t.Fatal(w2.Offset())
	}
	w2.Write(data[4321:])
	if err := w2.Commit(); err != nil {
		t.Fatal(err)
	}
	if !s.Has(d) {
		t.Fatal("not committed")
	}
	// reopen after crash without Close (fresh process): partial resumes too
	data2 := bytes.Repeat([]byte("ab"), 500)
	d2 := DigestBytes(data2)
	w3, _ := s.NewWriter(d2, int64(len(data2)))
	w3.Write(data2[:300])
	s2, err := Open(s.(*store).dir)
	if err != nil {
		t.Fatal(err)
	}
	w4, err := s2.NewWriter(d2, int64(len(data2)))
	if err != nil || w4.Offset() != 300 {
		t.Fatal(err)
	}
	w4.Write(data2[300:])
	if err := w4.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestWriterMismatch(t *testing.T) {
	s, dir := openStore(t)
	d := DigestBytes([]byte("good"))
	w, _ := s.NewWriter(d, 4)
	w.Write([]byte("evil"))
	if err := w.Commit(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatal(err)
	}
	if s.Has(d) || s.(PartialSizer).PartialSize(d) != 0 {
		t.Fatal("not discarded")
	}
	// short
	w, _ = s.NewWriter(d, 4)
	w.Write([]byte("go"))
	if err := w.Commit(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatal(err)
	}
	// too much
	w, _ = s.NewWriter(d, 4)
	if _, err := w.Write([]byte("goodx")); err == nil {
		t.Fatal("oversize write accepted")
	}
	w.Abort()
	// resumed partial with wrong content is detected via re-hash
	w, _ = s.NewWriter(d, 4)
	w.Write([]byte("ev"))
	CloseWriter(w)
	w, _ = s.NewWriter(d, 4)
	w.Write([]byte("il"))
	if err := w.Commit(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "partial")); len(ents) != 0 {
		t.Fatal("partials left", ents)
	}
	// partial larger than declared size is dropped
	big, _ := s.NewWriter(d, 4)
	big.Write([]byte("good"))
	CloseWriter(big)
	d2 := DigestBytes([]byte("go"))
	os.Rename(filepath.Join(dir, "partial", d[7:]), filepath.Join(dir, "partial", d2[7:]))
	w, _ = s.NewWriter(d2, 2)
	if w.Offset() != 0 {
		t.Fatal(w.Offset())
	}
	w.Abort()
}

func TestLink(t *testing.T) {
	s, _ := openStore(t)
	d := mustPut(t, s, []byte("linked"))
	dst := filepath.Join(t.TempDir(), "in.bin")
	if err := s.Link(d, dst); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(dst)
	if fi.Mode().Perm() != 0o444 {
		t.Fatal(fi.Mode())
	}
	if b, _ := os.ReadFile(dst); string(b) != "linked" {
		t.Fatal(string(b))
	}
	if err := s.Link(d, dst); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("existing dst: %v", err)
	}
	// symlink at dst, even dangling, is refused and not followed
	victim := filepath.Join(t.TempDir(), "victim")
	sl := filepath.Join(t.TempDir(), "sl")
	os.Symlink(victim, sl)
	if err := s.Link(d, sl); err == nil {
		t.Fatal("link over symlink")
	}
	if _, err := os.Stat(victim); err == nil {
		t.Fatal("followed symlink")
	}
	if err := s.Link(DigestBytes([]byte("missing")), filepath.Join(t.TempDir(), "m")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	// link survives removal of the blob
	s.Remove(d)
	if b, _ := os.ReadFile(dst); string(b) != "linked" {
		t.Fatal("link lost")
	}
}

func TestCopyExclFallback(t *testing.T) {
	s, dir := openStore(t)
	d := mustPut(t, s, []byte("copyme"))
	dst := filepath.Join(t.TempDir(), "c")
	if err := copyExcl(filepath.Join(dir, "sha256", d[7:9], d[7:]), dst); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(dst)
	if fi.Mode().Perm() != 0o444 {
		t.Fatal(fi.Mode())
	}
	if err := copyExcl(filepath.Join(dir, "sha256", d[7:9], d[7:]), dst); err == nil {
		t.Fatal("overwrote")
	}
}

func TestGCLRUAndProtect(t *testing.T) {
	s, _ := openStore(t)
	mk := func(c byte) string { return mustPut(t, s, bytes.Repeat([]byte{c}, 100)) }
	a, b, c, d := mk('a'), mk('b'), mk('c'), mk('d')
	// recency: a oldest ... d newest; touch a, so order is b, c, d, a
	r, _ := s.Open(a)
	r.Close()
	if s.TotalSize() != 400 {
		t.Fatal(s.TotalSize())
	}
	n, err := s.GC(250, map[string]bool{c: true})
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	// evicted b then d (c protected), a kept
	if s.Has(b) || s.Has(d) || !s.Has(a) || !s.Has(c) {
		t.Fatal("wrong eviction", s.Has(a), s.Has(b), s.Has(c), s.Has(d))
	}
	if s.TotalSize() != 200 {
		t.Fatal(s.TotalSize())
	}
	// everything protected: nothing evicted even over budget
	n, _ = s.GC(0, map[string]bool{a: true, c: true})
	if n != 0 || s.TotalSize() != 200 {
		t.Fatal(n)
	}
	n, _ = s.GC(0, nil)
	if n != 2 || s.TotalSize() != 0 {
		t.Fatal(n, s.TotalSize())
	}
}

func TestGCStalePartials(t *testing.T) {
	s, dir := openStore(t)
	d := DigestBytes([]byte("abcd"))
	w, _ := s.NewWriter(d, 4)
	w.Write([]byte("ab"))
	CloseWriter(w)
	p := filepath.Join(dir, "partial", d[7:])
	s.GC(1<<30, nil)
	if _, err := os.Stat(p); err != nil {
		t.Fatal("fresh partial removed")
	}
	old := time.Now().Add(-25 * time.Hour)
	os.Chtimes(p, old, old)
	s.GC(1<<30, nil)
	if _, err := os.Stat(p); err == nil {
		t.Fatal("stale partial kept")
	}
}

func TestReopenTotalAndLRU(t *testing.T) {
	s, dir := openStore(t)
	a := mustPut(t, s, bytes.Repeat([]byte("a"), 10))
	b := mustPut(t, s, bytes.Repeat([]byte("b"), 20))
	c := mustPut(t, s, bytes.Repeat([]byte("c"), 30))
	base := time.Now().Add(-time.Hour)
	for i, d := range []string{b, c, a} { // LRU order on disk: b, c, a
		ts := base.Add(time.Duration(i) * time.Minute)
		os.Chtimes(filepath.Join(dir, "sha256", d[7:9], d[7:]), ts, ts)
	}
	// stale tmp is cleaned, fresh kept
	stale := filepath.Join(dir, "tmp", "stale")
	fresh := filepath.Join(dir, "tmp", "fresh")
	os.WriteFile(stale, []byte("x"), 0o644)
	os.WriteFile(fresh, []byte("x"), 0o644)
	os.Chtimes(stale, base.Add(-5*time.Hour), base.Add(-5*time.Hour))
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s2.TotalSize() != 60 {
		t.Fatal(s2.TotalSize())
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("stale tmp kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("fresh tmp removed")
	}
	n, _ := s2.GC(40, nil) // evict b (20) -> 40
	if n != 1 || s2.Has(b) || !s2.Has(c) || !s2.Has(a) {
		t.Fatal("lru after reopen", n)
	}
	if err := s2.Remove(c); err != nil || s2.TotalSize() != 10 {
		t.Fatal(err, s2.TotalSize())
	}
	if err := s2.Remove(c); err != nil {
		t.Fatal("remove absent", err)
	}
}

func TestReceiverErrors(t *testing.T) {
	data := []byte("0123456789")
	d := DigestBytes(data)
	first := func() *pb.BlobChunk {
		return &pb.BlobChunk{Digest: d, TotalSize: 10, Data: data[:4]}
	}
	cases := []struct {
		name   string
		chunks []*pb.BlobChunk
		want   error
	}{
		{"no digest", []*pb.BlobChunk{{TotalSize: 10, Data: data[:4]}}, ErrBadDigest},
		{"bad digest", []*pb.BlobChunk{{Digest: "sha256:../x", TotalSize: 10}}, ErrBadDigest},
		{"gap", []*pb.BlobChunk{first(), {Offset: 5, Data: data[5:]}}, ErrBadChunk},
		{"overlap", []*pb.BlobChunk{first(), {Offset: 2, Data: data[2:]}}, ErrBadChunk},
		{"oversize chunk", []*pb.BlobChunk{{Digest: d, TotalSize: 10, Data: make([]byte, MaxChunk+1)}}, ErrBadChunk},
		{"extra data", []*pb.BlobChunk{first(), {Offset: 4, Data: append(append([]byte{}, data[4:]...), 'x')}}, ErrBadChunk},
		{"early eof", []*pb.BlobChunk{first(), {Offset: 4, Data: data[4:8], Eof: true}}, ErrBadChunk},
		{"wrong digest content", []*pb.BlobChunk{{Digest: d, TotalSize: 10, Data: []byte("0123456780"), Eof: true}}, ErrDigestMismatch},
		{"digest changed", []*pb.BlobChunk{first(), {Digest: DigestBytes([]byte("o")), Offset: 4}}, ErrBadChunk},
		{"total changed", []*pb.BlobChunk{first(), {TotalSize: 11, Offset: 4}}, ErrBadChunk},
		{"after eof", []*pb.BlobChunk{{Digest: d, TotalSize: 10, Data: data, Eof: true}, {Offset: 10}}, ErrBadChunk},
		{"first offset beyond partial", []*pb.BlobChunk{{Digest: d, TotalSize: 10, Offset: 3, Data: data[3:5]}}, ErrOffsetMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := openStore(t)
			r := NewReceiver(s)
			var err error
			for _, c := range tc.chunks {
				if _, _, err = r.Add(c); err != nil {
					break
				}
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if tc.name == "after eof" {
				if !s.Has(d) {
					t.Fatal("first part should have committed")
				}
				return
			}
			r.Abort()
			if s.Has(d) {
				t.Fatal("blob exposed")
			}
			if ents, _ := os.ReadDir(filepath.Join(dir, "partial")); len(ents) != 0 {
				t.Fatal("partial left", ents)
			}
		})
	}
}

func TestReceiverHappyAndResume(t *testing.T) {
	s, _ := openStore(t)
	data := bytes.Repeat([]byte("xyz"), 5000)
	d := DigestBytes(data)
	r := NewReceiver(s)
	if _, done, err := r.Add(&pb.BlobChunk{Digest: d, TotalSize: uint64(len(data)), Data: data[:7000]}); err != nil || done {
		t.Fatal(err)
	}
	r.Close() // keep partial
	r2 := NewReceiver(s)
	ref, done, err := r2.Add(&pb.BlobChunk{Digest: d, TotalSize: uint64(len(data)), Offset: 7000, Data: data[7000:], Eof: true})
	if err != nil || !done || ref.Digest != d || ref.Size != uint64(len(data)) {
		t.Fatal(ref, done, err)
	}
	// restart at offset 0 over an existing partial
	data3 := bytes.Repeat([]byte("q"), 100)
	d3 := DigestBytes(data3)
	r3 := NewReceiver(s)
	r3.Add(&pb.BlobChunk{Digest: d3, TotalSize: 100, Data: data3[:50]})
	r3.Close()
	r4 := NewReceiver(s)
	if _, done, err := r4.Add(&pb.BlobChunk{Digest: d3, TotalSize: 100, Data: data3, Eof: true}); err != nil || !done {
		t.Fatal(err)
	}
	// already-present blob accepted again
	r5 := NewReceiver(s)
	if _, done, err := r5.Add(&pb.BlobChunk{Digest: d3, TotalSize: 100, Data: data3, Eof: true}); err != nil || !done {
		t.Fatal(err)
	}
	if s.TotalSize() != int64(len(data)+100) {
		t.Fatal(s.TotalSize())
	}
	// empty blob
	r6 := NewReceiver(s)
	if _, done, err := r6.Add(&pb.BlobChunk{Digest: DigestBytes(nil), Eof: true}); err != nil || !done {
		t.Fatal(err)
	}
}

func TestSend(t *testing.T) {
	s, _ := openStore(t)
	data := make([]byte, ChunkSize*2+123)
	for i := range data {
		data[i] = byte(i * 7)
	}
	d := mustPut(t, s, data)
	collect := func(off uint64) ([]*pb.BlobChunk, error) {
		var cs []*pb.BlobChunk
		err := Send(s, d, off, func(c *pb.BlobChunk) error { cs = append(cs, c); return nil })
		return cs, err
	}
	cs, err := collect(0)
	if err != nil || len(cs) != 3 {
		t.Fatal(len(cs), err)
	}
	if cs[0].Digest != d || cs[0].TotalSize != uint64(len(data)) || cs[1].Digest != "" || cs[0].Eof || !cs[2].Eof {
		t.Fatal("chunk metadata")
	}
	cs, err = collect(uint64(len(data)) - 5)
	if err != nil || len(cs) != 1 || cs[0].Offset != uint64(len(data))-5 || !bytes.Equal(cs[0].Data, data[len(data)-5:]) || cs[0].Digest != d {
		t.Fatal(cs, err)
	}
	cs, err = collect(uint64(len(data)))
	if err != nil || len(cs) != 1 || !cs[0].Eof || len(cs[0].Data) != 0 {
		t.Fatal(cs, err)
	}
	if _, err = collect(uint64(len(data)) + 1); err == nil {
		t.Fatal("offset beyond size accepted")
	}
	e := mustPut(t, s, nil)
	var n int
	Send(s, e, 0, func(c *pb.BlobChunk) error {
		n++
		if !c.Eof || c.Digest != e || c.TotalSize != 0 {
			t.Error("empty chunk", c)
		}
		return nil
	})
	if n != 1 {
		t.Fatal(n)
	}
	if err := Send(s, DigestBytes([]byte("none")), 0, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := Send(s, "sha256:../..", 0, nil); !errors.Is(err, ErrBadDigest) {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	if err := Send(s, d, 0, func(*pb.BlobChunk) error { return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
}
