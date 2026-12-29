// Package blobs is the content-addressed blob store used by the server and by workers, plus the
// helpers that move blobs over the gRPC Blobs service. See DIST.md.
//
// A digest is "sha256:" followed by 64 lowercase hex characters. Blobs are immutable.
package blobs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
)

const (
	Prefix    = "sha256:"
	ChunkSize = 256 << 10 // size senders use
	MaxChunk  = 1 << 20   // receivers reject larger chunks
)

var (
	ErrNotFound       = errors.New("blobs: not found")
	ErrDigestMismatch = errors.New("blobs: digest or size mismatch")
	ErrBadDigest      = errors.New("blobs: malformed digest")
)

// Store is a local content-addressed store. Safe for concurrent use.
type Store interface {
	Has(digest string) bool
	// Stat returns the size, or ErrNotFound.
	Stat(digest string) (size int64, err error)
	// Open returns a reader for the blob (ErrNotFound if absent). Reading marks it recently used.
	Open(digest string) (io.ReadSeekCloser, error)
	// Put hashes r while storing it and returns the digest and size. Idempotent.
	Put(r io.Reader) (digest string, size int64, err error)
	// PutFile is Put for a file on disk (may hardlink or copy).
	PutFile(path string) (digest string, size int64, err error)
	// NewWriter starts (or resumes) a verified chunked write of the blob `digest` whose total
	// size is `size`. If a partial upload exists, the writer continues at Offset().
	NewWriter(digest string, size int64) (Writer, error)
	// Link makes dst a read-only (0444) file with the blob's content: a hardlink when on the same
	// filesystem, else a copy. dst must not exist.
	Link(digest, dst string) error
	Remove(digest string) error
	// TotalSize is the number of bytes stored (committed blobs only).
	TotalSize() int64
	// GC evicts least-recently-used blobs not in protect until TotalSize() <= maxBytes.
	// It returns how many blobs were removed.
	GC(maxBytes int64, protect map[string]bool) (int, error)
	// Manifest returns the per-granule sha256 hashes of a stored blob (ErrNotFound if absent). They
	// are computed while the blob is written and kept beside it; a blob stored without them is
	// hashed once on first request.
	Manifest(digest string) (Manifest, error)
	// Adopt moves the regular file src, whose content the caller has already verified to be the blob
	// `digest`, into the store (rename; src is consumed on success and left alone on error).
	Adopt(digest, src string) error
}

// Granule is the unit of the per-blob hash manifest (DIST.md section 10).
const Granule = 1 << 20

// Manifest is the sha256 of each consecutive Granule-sized piece of a blob (the last may be
// shorter), concatenated: len(Hashes) == 32 * ceil(Size/Granule).
type Manifest struct {
	Size   int64
	Hashes []byte
}

// Granules is the number of granules of a blob of `size` bytes.
func Granules(size int64) int64 { return (size + Granule - 1) / Granule }

// Writer assembles one blob. Not safe for concurrent use.
type Writer interface {
	io.Writer
	// Offset is how many bytes have been written (including a resumed partial).
	Offset() int64
	// Commit verifies size and sha256 against what NewWriter was given and publishes the blob
	// atomically; ErrDigestMismatch (and the partial is discarded) on a mismatch.
	Commit() error
	// Abort discards the partial data.
	Abort() error
}

// ValidDigest reports whether s is a well-formed digest.
func ValidDigest(s string) bool {
	if !strings.HasPrefix(s, Prefix) || len(s) != len(Prefix)+64 {
		return false
	}
	for _, c := range s[len(Prefix):] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// DigestBytes returns the digest of b.
func DigestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return Prefix + hex.EncodeToString(sum[:])
}

// HashFile returns the digest and size of the file at path.
func HashFile(path string) (digest string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return Prefix + hex.EncodeToString(h.Sum(nil)), n, nil
}
