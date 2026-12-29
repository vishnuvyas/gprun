package blobs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Additional errors (additive to api.go).
var (
	// ErrBusy: another writer currently holds the partial upload of the same digest.
	ErrBusy = errors.New("blobs: upload of this digest already in progress")
	// ErrBadChunk: a BlobChunk stream violated the protocol (gap, overlap, oversize, extra data ...).
	ErrBadChunk = errors.New("blobs: bad chunk")
	// ErrOffsetMismatch: the first chunk's offset does not match the resumable partial.
	ErrOffsetMismatch = errors.New("blobs: chunk offset does not match partial")
)

const (
	partialMaxAge = 24 * time.Hour
	tmpMaxAge     = time.Hour
	touchEvery    = time.Minute
)

type entry struct {
	size      int64
	seq       uint64    // LRU order (higher = more recent)
	persisted time.Time // last mtime written to disk
}

type store struct {
	dir string

	mu      sync.Mutex
	idx     map[string]*entry // digest -> entry
	total   int64
	seq     uint64
	writers map[string]bool // digests with an active Writer

	mmu sync.Mutex // serializes manifest recomputation
}

// PartialSizer is implemented by stores that can report an in-progress (resumable) upload size.
type PartialSizer interface {
	PartialSize(digest string) int64
}

// PartialDiscarder is implemented by stores that can drop a resumable partial.
type PartialDiscarder interface {
	DiscardPartial(digest string) error
}

// Open opens (creating if needed) a store rooted at dir.
func Open(dir string) (Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	s := &store{dir: abs, idx: map[string]*entry{}, writers: map[string]bool{}}
	for _, d := range []string{s.dir, s.blobRoot(), s.partialDir(), s.tmpDir(), s.manifestDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := s.scan(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *store) blobRoot() string    { return filepath.Join(s.dir, "sha256") }
func (s *store) manifestDir() string { return filepath.Join(s.dir, "manifest") }
func (s *store) manifestPath(digest string) string {
	return filepath.Join(s.manifestDir(), hexOf(digest))
}
func (s *store) partialDir() string { return filepath.Join(s.dir, "partial") }
func (s *store) tmpDir() string     { return filepath.Join(s.dir, "tmp") }

// hexOf returns the 64 hex chars of a (validated) digest.
func hexOf(digest string) string { return digest[len(Prefix):] }

func (s *store) blobPath(digest string) string {
	h := hexOf(digest)
	return filepath.Join(s.blobRoot(), h[:2], h)
}
func (s *store) partialPath(digest string) string {
	return filepath.Join(s.partialDir(), hexOf(digest))
}

func (s *store) scan() error {
	type found struct {
		digest string
		size   int64
		mtime  time.Time
	}
	var all []found
	subs, err := os.ReadDir(s.blobRoot())
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if !sub.IsDir() || len(sub.Name()) != 2 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(s.blobRoot(), sub.Name()))
		if err != nil {
			return err
		}
		for _, f := range files {
			d := Prefix + f.Name()
			if !ValidDigest(d) || d[len(Prefix):len(Prefix)+2] != sub.Name() {
				continue
			}
			info, err := f.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			all = append(all, found{d, info.Size(), info.ModTime()})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].mtime.Equal(all[j].mtime) {
			return all[i].mtime.Before(all[j].mtime)
		}
		return all[i].digest < all[j].digest
	})
	for _, f := range all {
		s.seq++
		s.idx[f.digest] = &entry{size: f.size, seq: s.seq, persisted: f.mtime}
		s.total += f.size
	}
	// manifests of blobs that are gone
	if ms, err := os.ReadDir(s.manifestDir()); err == nil {
		for _, m := range ms {
			if d := Prefix + m.Name(); !ValidDigest(d) || s.idx[d] == nil {
				os.Remove(filepath.Join(s.manifestDir(), m.Name()))
			}
		}
	}
	// stale temp files
	tmps, _ := os.ReadDir(s.tmpDir())
	for _, t := range tmps {
		if info, err := t.Info(); err == nil && time.Since(info.ModTime()) > tmpMaxAge {
			os.Remove(filepath.Join(s.tmpDir(), t.Name()))
		}
	}
	return nil
}

// touchLocked marks digest as most recently used. s.mu must be held.
func (s *store) touchLocked(digest string) {
	e := s.idx[digest]
	if e == nil {
		return
	}
	s.seq++
	e.seq = s.seq
	if now := time.Now(); now.Sub(e.persisted) > touchEvery {
		if os.Chtimes(s.blobPath(digest), now, now) == nil {
			e.persisted = now
		}
	}
}

func (s *store) Has(digest string) bool {
	if !ValidDigest(digest) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.idx[digest]
	return ok
}

func (s *store) Stat(digest string) (int64, error) {
	if !ValidDigest(digest) {
		return 0, ErrBadDigest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.idx[digest]
	if e == nil {
		return 0, ErrNotFound
	}
	return e.size, nil
}

func (s *store) Open(digest string) (io.ReadSeekCloser, error) {
	if !ValidDigest(digest) {
		return nil, ErrBadDigest
	}
	s.mu.Lock()
	e := s.idx[digest]
	if e == nil {
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	s.touchLocked(digest)
	s.mu.Unlock()
	f, err := os.Open(s.blobPath(digest))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.forget(digest)
			return nil, ErrNotFound
		}
		return nil, err
	}
	return f, nil
}

// forget drops an index entry whose file vanished.
func (s *store) forget(digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.idx[digest]; e != nil {
		s.total -= e.size
		delete(s.idx, digest)
	}
}

// publish moves the fully written, verified file src into the store as digest. src is consumed.
func (s *store) publish(digest, src string, size int64, hashes []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.idx[digest]; ok {
		os.Remove(src)
		s.touchLocked(digest)
		return nil
	}
	dst := s.blobPath(digest)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(src)
		return err
	}
	if err := os.Chmod(src, 0o444); err != nil {
		os.Remove(src)
		return err
	}
	if hashes != nil && int64(len(hashes)) == 32*Granules(size) {
		s.writeManifest(digest, hashes) // best effort: Manifest() recomputes a missing one
	}
	if err := os.Rename(src, dst); err != nil {
		os.Remove(src)
		return err
	}
	s.seq++
	s.idx[digest] = &entry{size: size, seq: s.seq, persisted: time.Now()}
	s.total += size
	return nil
}

func (s *store) writeManifest(digest string, hashes []byte) error {
	tmp, err := os.CreateTemp(s.tmpDir(), "mf-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(hashes)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.manifestPath(digest))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// Adopt implements Store.
func (s *store) Adopt(digest, src string) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("blobs: adopt %s: not a regular file", src)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.idx[digest]; ok {
		s.touchLocked(digest)
		return nil // already there; the caller keeps (and removes) src
	}
	dst := s.blobPath(digest)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(src, 0o444); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	s.seq++
	s.idx[digest] = &entry{size: st.Size(), seq: s.seq, persisted: time.Now()}
	s.total += st.Size()
	return nil
}

// granuleHasher computes the Granule-wise manifest of a byte stream.
type granuleHasher struct {
	cur hash.Hash
	n   int
	out []byte
}

func newGranuleHasher() *granuleHasher { return &granuleHasher{cur: sha256.New()} }

func (g *granuleHasher) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		k := Granule - g.n
		if k > len(p) {
			k = len(p)
		}
		g.cur.Write(p[:k])
		g.n += k
		p = p[k:]
		if g.n == Granule {
			g.out = g.cur.Sum(g.out)
			g.cur.Reset()
			g.n = 0
		}
	}
	return total, nil
}

func (g *granuleHasher) Sum() []byte {
	if g.n > 0 {
		return g.cur.Sum(append([]byte(nil), g.out...))
	}
	return append([]byte(nil), g.out...)
}

// Manifest implements Store.
func (s *store) Manifest(digest string) (Manifest, error) {
	size, err := s.Stat(digest)
	if err != nil {
		return Manifest{}, err
	}
	want := 32 * Granules(size)
	if b, err := os.ReadFile(s.manifestPath(digest)); err == nil && int64(len(b)) == want {
		return Manifest{Size: size, Hashes: b}, nil
	}
	s.mmu.Lock() // one recomputation at a time
	defer s.mmu.Unlock()
	if b, err := os.ReadFile(s.manifestPath(digest)); err == nil && int64(len(b)) == want {
		return Manifest{Size: size, Hashes: b}, nil
	}
	f, err := os.Open(s.blobPath(digest))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.forget(digest)
			return Manifest{}, ErrNotFound
		}
		return Manifest{}, err
	}
	defer f.Close()
	gh := newGranuleHasher()
	n, err := io.CopyBuffer(gh, struct{ io.Reader }{f}, make([]byte, 256<<10))
	if err != nil {
		return Manifest{}, err
	}
	if n != size {
		return Manifest{}, fmt.Errorf("blobs: %s is %d bytes on disk, index says %d", digest, n, size)
	}
	hashes := gh.Sum()
	s.writeManifest(digest, hashes)
	return Manifest{Size: size, Hashes: hashes}, nil
}

func (s *store) Put(r io.Reader) (string, int64, error) {
	f, err := os.CreateTemp(s.tmpDir(), "put-*")
	if err != nil {
		return "", 0, err
	}
	name := f.Name()
	h := sha256.New()
	gh := newGranuleHasher()
	n, err := io.CopyBuffer(io.MultiWriter(f, h, gh), struct{ io.Reader }{r}, make([]byte, 128<<10))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return "", 0, err
	}
	digest := Prefix + hex.EncodeToString(h.Sum(nil))
	if err := s.publish(digest, name, n, gh.Sum()); err != nil {
		return "", 0, err
	}
	return digest, n, nil
}

func (s *store) PutFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return s.Put(f)
}

func (s *store) Link(digest, dst string) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	s.mu.Lock()
	e := s.idx[digest]
	if e != nil {
		s.touchLocked(digest)
	}
	s.mu.Unlock()
	if e == nil {
		return ErrNotFound
	}
	src := s.blobPath(digest)
	// os.Link never follows a symlink at dst and fails with EEXIST if anything is there.
	err := os.Link(src, dst)
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	if errors.Is(err, fs.ErrNotExist) {
		if _, serr := os.Stat(src); serr != nil {
			s.forget(digest)
			return ErrNotFound
		}
	}
	return copyExcl(src, dst)
}

// copyExcl copies src to a new file dst (O_EXCL: refuses existing files and symlinks), mode 0444.
func copyExcl(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(dst, 0o444)
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// Remove deletes the blob; removing an absent blob is not an error.
func (s *store) Remove(digest string) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeLocked(digest)
}

func (s *store) removeLocked(digest string) error {
	e := s.idx[digest]
	if e == nil {
		return nil
	}
	if err := os.Remove(s.blobPath(digest)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	os.Remove(s.manifestPath(digest))
	s.total -= e.size
	delete(s.idx, digest)
	return nil
}

func (s *store) TotalSize() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func (s *store) GC(maxBytes int64, protect map[string]bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// stale partials
	if ents, err := os.ReadDir(s.partialDir()); err == nil {
		for _, p := range ents {
			if s.writers[Prefix+p.Name()] {
				continue
			}
			if info, err := p.Info(); err == nil && time.Since(info.ModTime()) > partialMaxAge {
				os.Remove(filepath.Join(s.partialDir(), p.Name()))
			}
		}
	}
	if s.total <= maxBytes {
		return 0, nil
	}
	type cand struct {
		digest string
		seq    uint64
	}
	var cands []cand
	for d, e := range s.idx {
		if !protect[d] {
			cands = append(cands, cand{d, e.seq})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].seq < cands[j].seq })
	n := 0
	for _, c := range cands {
		if s.total <= maxBytes {
			break
		}
		if err := s.removeLocked(c.digest); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// PartialSize returns the size of the resumable partial for digest (0 if none or invalid).
func (s *store) PartialSize(digest string) int64 {
	if !ValidDigest(digest) {
		return 0
	}
	info, err := os.Stat(s.partialPath(digest))
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	return info.Size()
}

// DiscardPartial removes the partial for digest unless a writer is active.
func (s *store) DiscardPartial(digest string) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writers[digest] {
		return ErrBusy
	}
	if err := os.Remove(s.partialPath(digest)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ---- Writer ----

type writer struct {
	s      *store
	digest string
	size   int64
	f      *os.File
	off    int64
	h      hash.Hash // running hash; nil when resumed (re-hash at Commit)
	gh     *granuleHasher
	closed bool
}

func (s *store) NewWriter(digest string, size int64) (Writer, error) {
	if !ValidDigest(digest) {
		return nil, ErrBadDigest
	}
	if size < 0 {
		return nil, fmt.Errorf("blobs: negative size %d", size)
	}
	s.mu.Lock()
	if s.writers[digest] {
		s.mu.Unlock()
		return nil, ErrBusy
	}
	s.writers[digest] = true
	s.mu.Unlock()
	w, err := s.openWriter(digest, size)
	if err != nil {
		s.release(digest)
		return nil, err
	}
	return w, nil
}

func (s *store) openWriter(digest string, size int64) (*writer, error) {
	p := s.partialPath(digest)
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		os.Remove(p)
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	off := info.Size()
	if off > size {
		if err := f.Truncate(0); err != nil {
			f.Close()
			return nil, err
		}
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	w := &writer{s: s, digest: digest, size: size, f: f, off: off}
	if off == 0 {
		w.h = sha256.New()
		w.gh = newGranuleHasher()
	}
	return w, nil
}

func (s *store) release(digest string) {
	s.mu.Lock()
	delete(s.writers, digest)
	s.mu.Unlock()
}

var errWriterClosed = errors.New("blobs: writer closed")

func (w *writer) Offset() int64 { return w.off }

func (w *writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errWriterClosed
	}
	if w.off+int64(len(p)) > w.size {
		return 0, fmt.Errorf("%w: write of %d bytes at %d exceeds size %d", ErrBadChunk, len(p), w.off, w.size)
	}
	n, err := w.f.Write(p)
	w.off += int64(n)
	if w.h != nil {
		w.h.Write(p[:n])
		w.gh.Write(p[:n])
	}
	return n, err
}

func (w *writer) finish() {
	w.closed = true
	w.f.Close()
	w.s.release(w.digest)
}

func (w *writer) discard() {
	w.finish()
	os.Remove(w.s.partialPath(w.digest))
}

func (w *writer) Commit() error {
	if w.closed {
		return errWriterClosed
	}
	if w.off != w.size {
		w.discard()
		return fmt.Errorf("%w: have %d bytes, want %d", ErrDigestMismatch, w.off, w.size)
	}
	h, gh := w.h, w.gh
	if h == nil {
		h, gh = sha256.New(), newGranuleHasher()
		if _, err := w.f.Seek(0, io.SeekStart); err != nil {
			w.discard()
			return err
		}
		if _, err := io.Copy(io.MultiWriter(h, gh), w.f); err != nil {
			w.discard()
			return err
		}
	}
	if Prefix+hex.EncodeToString(h.Sum(nil)) != w.digest {
		w.discard()
		return ErrDigestMismatch
	}
	if err := w.f.Sync(); err != nil {
		w.discard()
		return err
	}
	w.finish()
	return w.s.publish(w.digest, w.s.partialPath(w.digest), w.size, gh.Sum())
}

func (w *writer) Abort() error {
	if w.closed {
		return nil
	}
	w.discard()
	return nil
}

// Close flushes and releases the writer but KEEPS the partial so a later NewWriter resumes it.
func (w *writer) Close() error {
	if w.closed {
		return nil
	}
	err := w.f.Sync()
	w.finish()
	return err
}

// CloseWriter releases w, keeping its partial data for a later resume. Writers must end in
// exactly one of Commit, Abort or CloseWriter (otherwise the digest stays locked as busy).
func CloseWriter(w Writer) error {
	if c, ok := w.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}
