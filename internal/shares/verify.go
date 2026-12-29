package shares

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

// RacyWindow: an index entry is trusted only if the file's mtime is older than this at the time
// it was hashed (same idea as git's "racy" index entries: a write right after hashing could
// leave size and a coarse mtime unchanged). Variable so tests can shrink it.
var RacyWindow = 2 * time.Second

// MaxIndexEntries bounds the persistent index (oldest entries are dropped on save).
const MaxIndexEntries = 50000

// Method is how a shared input was verified.
type Method string

const (
	MethodHash  Method = "hash"  // full sha256 computed now
	MethodIndex Method = "index" // stat matched an index entry recorded after a full hash
	MethodStat  Method = "stat"  // stat only
	MethodNone  Method = "none"  // trusted
)

// Expect is what the job spec says about one shared input.
type Expect struct {
	Digest string // "" = unknown
	Size   uint64 // 0 with Digest == "" = unknown
	Policy pb.VerifyPolicy
}

// Result describes a successful verification.
type Result struct {
	Method Method
	Hashed int64 // bytes read to hash (0 unless Method == MethodHash)
}

// ErrMismatch is wrapped when a file does not match the expected digest or size.
var ErrMismatch = fmt.Errorf("shares: file does not match the job's digest or size")

type entry struct {
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	MtimeNs  int64  `json:"mtime_ns"`
	Inode    uint64 `json:"inode,omitempty"`
	HashedAt int64  `json:"hashed_at_ns"`
}

// Index remembers the sha256 of shared files by (root, path, size, mtime, inode) so repeat uses
// only stat. It is persisted as one small JSON file. Safe for concurrent use.
type Index struct {
	path string

	mu      sync.Mutex
	entries map[string]entry
	dirty   bool

	// Hashes counts full-file hashes computed (tests and diagnostics).
	Hashes atomic.Int64
}

// OpenIndex loads the index at path (missing or corrupt = empty; it is a cache). path == "" makes
// an in-memory index.
func OpenIndex(path string) *Index {
	ix := &Index{path: path, entries: map[string]entry{}}
	if path == "" {
		return ix
	}
	if b, err := os.ReadFile(path); err == nil {
		var f struct {
			Version int              `json:"version"`
			Entries map[string]entry `json:"entries"`
		}
		if json.Unmarshal(b, &f) == nil && f.Version == 1 && f.Entries != nil {
			ix.entries = f.Entries
		}
	}
	return ix
}

func key(root, rel string) string { return root + "\x00" + rel }

// Flush writes the index if it changed.
func (ix *Index) Flush() error {
	ix.mu.Lock()
	if !ix.dirty || ix.path == "" {
		ix.mu.Unlock()
		return nil
	}
	if len(ix.entries) > MaxIndexEntries {
		type kv struct {
			k string
			t int64
		}
		all := make([]kv, 0, len(ix.entries))
		for k, e := range ix.entries {
			all = append(all, kv{k, e.HashedAt})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t < all[j].t })
		for _, x := range all[:len(all)-MaxIndexEntries] {
			delete(ix.entries, x.k)
		}
	}
	b, err := json.Marshal(struct {
		Version int              `json:"version"`
		Entries map[string]entry `json:"entries"`
	}{1, ix.entries})
	ix.dirty = false
	ix.mu.Unlock()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(ix.path), ".shares-index-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), ix.path)
}

// Len is the number of entries.
func (ix *Index) Len() int {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return len(ix.entries)
}

// Verify checks the resolved file against exp under the policy. It never writes to the share.
// The index may be nil (then AUTO always hashes when a digest is expected).
func (ix *Index) Verify(ctx context.Context, r *Resolved, exp Expect) (Result, error) {
	size := r.Info.Size()
	if exp.Digest != "" && !blobs.ValidDigest(exp.Digest) {
		return Result{}, fmt.Errorf("malformed digest %q", exp.Digest)
	}
	policy := exp.Policy
	if policy == pb.VerifyPolicy_VERIFY_FULL && exp.Digest == "" {
		return Result{}, fmt.Errorf("verify=full needs a digest")
	}
	if policy == pb.VerifyPolicy_VERIFY_AUTO && exp.Digest == "" {
		policy = pb.VerifyPolicy_VERIFY_STAT // nothing to hash against
	}
	if policy != pb.VerifyPolicy_VERIFY_NONE && exp.Size > 0 && uint64(size) != exp.Size {
		return Result{}, fmt.Errorf("%w: size %d, expected %d", ErrMismatch, size, exp.Size)
	}
	switch policy {
	case pb.VerifyPolicy_VERIFY_NONE:
		return Result{Method: MethodNone}, nil
	case pb.VerifyPolicy_VERIFY_STAT:
		return Result{Method: MethodStat}, nil
	case pb.VerifyPolicy_VERIFY_FULL:
		return ix.hashAndCheck(ctx, r, exp, false)
	default: // AUTO with a digest
		if ix != nil {
			if e, ok := ix.lookup(r); ok {
				if e.Digest != exp.Digest {
					return Result{}, fmt.Errorf("%w: file digest %s (indexed), expected %s", ErrMismatch, short(e.Digest), short(exp.Digest))
				}
				return Result{Method: MethodIndex}, nil
			}
		}
		return ix.hashAndCheck(ctx, r, exp, true)
	}
}

func short(d string) string {
	if len(d) > 19 {
		return d[:19]
	}
	return d
}

func (ix *Index) lookup(r *Resolved) (entry, bool) {
	ix.mu.Lock()
	e, ok := ix.entries[key(r.Root, r.Rel)]
	ix.mu.Unlock()
	if !ok {
		return entry{}, false
	}
	mt := r.Info.ModTime().UnixNano()
	if e.Size != r.Info.Size() || e.MtimeNs != mt || e.Inode != inodeOf(r.Info) {
		return entry{}, false
	}
	if e.HashedAt-e.MtimeNs < int64(RacyWindow) { // racy: modified too close to the hash
		return entry{}, false
	}
	return e, true
}

func (ix *Index) hashAndCheck(ctx context.Context, r *Resolved, exp Expect, record bool) (Result, error) {
	d, n, err := hashFile(ctx, r.Abs)
	if err != nil {
		return Result{}, err
	}
	if ix != nil {
		ix.Hashes.Add(1)
	}
	// The file may have changed between the stat and the read; record against what was hashed.
	if st, err := os.Stat(r.Abs); err == nil && ix != nil && record {
		if st.Size() == r.Info.Size() && st.ModTime().Equal(r.Info.ModTime()) && n == r.Info.Size() {
			ix.mu.Lock()
			ix.entries[key(r.Root, r.Rel)] = entry{Digest: d, Size: n, MtimeNs: st.ModTime().UnixNano(),
				Inode: inodeOf(st), HashedAt: time.Now().UnixNano()}
			ix.dirty = true
			ix.mu.Unlock()
		}
	}
	if d != exp.Digest {
		return Result{}, fmt.Errorf("%w: file digest %s, expected %s", ErrMismatch, short(d), short(exp.Digest))
	}
	return Result{Method: MethodHash, Hashed: n}, nil
}

func hashFile(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, unwrapPathErr(err)
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		m, err := f.Read(buf)
		h.Write(buf[:m])
		n += int64(m)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", 0, unwrapPathErr(err)
		}
	}
	return blobs.Prefix + hex.EncodeToString(h.Sum(nil)), n, nil
}

// HashFile hashes a resolved file (the submitter side uses it to compute the digest it sends).
func HashFile(ctx context.Context, r *Resolved) (*pb.BlobRef, error) {
	d, n, err := hashFile(ctx, r.Abs)
	if err != nil {
		return nil, err
	}
	return &pb.BlobRef{Digest: d, Size: uint64(n)}, nil
}
