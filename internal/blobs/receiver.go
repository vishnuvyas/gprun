package blobs

import (
	"errors"
	"fmt"
	"io"
	"math"

	"gpurun/internal/pb"
)

// Receiver assembles a stream of BlobChunks (a Put stream, or a Get response) into a Store,
// verifying digest and size. One Receiver handles one blob.
//
// If the first chunk has offset > 0 the store's partial upload must already hold exactly that
// many bytes (resume), else ErrOffsetMismatch. A first chunk at offset 0 restarts any partial.
// If NewWriter reports ErrBusy on the first chunk, the Receiver stays unstarted: Add may be retried.
type Receiver struct {
	store   Store
	w       Writer
	digest  string
	total   uint64
	next    uint64
	started bool
	done    bool
}

func NewReceiver(store Store) *Receiver { return &Receiver{store: store} }

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadChunk, fmt.Sprintf(format, a...))
}

// Add consumes the next chunk. done is true after the chunk with eof=true was verified and the
// blob committed (ref is then set). Errors: ErrDigestMismatch, ErrBadDigest, ErrBadChunk
// (out-of-order offsets, oversize chunks > MaxChunk, more data than total_size, early eof),
// ErrOffsetMismatch, ErrBusy.
func (r *Receiver) Add(c *pb.BlobChunk) (ref *pb.BlobRef, done bool, err error) {
	if r.done {
		return nil, false, bad("chunk after eof")
	}
	if c == nil {
		return nil, false, bad("nil chunk")
	}
	if len(c.Data) > MaxChunk {
		return nil, false, bad("chunk of %d bytes exceeds %d", len(c.Data), MaxChunk)
	}
	if !r.started {
		if err := r.start(c); err != nil {
			return nil, false, err
		}
	} else {
		if c.Digest != "" && c.Digest != r.digest {
			return nil, false, bad("digest changed mid-stream")
		}
		if c.TotalSize != 0 && c.TotalSize != r.total {
			return nil, false, bad("total_size changed mid-stream")
		}
	}
	if c.Offset != r.next {
		return nil, false, bad("offset %d, expected %d", c.Offset, r.next)
	}
	end := r.next + uint64(len(c.Data))
	if end > r.total {
		return nil, false, bad("data past total_size %d", r.total)
	}
	if c.Eof && end != r.total {
		return nil, false, bad("eof at %d of %d bytes", end, r.total)
	}
	if len(c.Data) > 0 {
		if _, err := r.w.Write(c.Data); err != nil {
			return nil, false, err
		}
		r.next = end
	}
	if !c.Eof {
		return nil, false, nil
	}
	w := r.w
	r.w = nil
	r.done = true
	if err := w.Commit(); err != nil {
		return nil, false, err
	}
	return &pb.BlobRef{Digest: r.digest, Size: r.total}, true, nil
}

func (r *Receiver) start(c *pb.BlobChunk) error {
	if !ValidDigest(c.Digest) {
		return ErrBadDigest
	}
	if c.TotalSize > math.MaxInt64 {
		return bad("total_size too large")
	}
	w, err := r.store.NewWriter(c.Digest, int64(c.TotalSize))
	if err != nil {
		return err
	}
	if c.Offset == 0 && w.Offset() > 0 {
		// The sender restarts from the beginning: drop the stale partial.
		w.Abort()
		if w, err = r.store.NewWriter(c.Digest, int64(c.TotalSize)); err != nil {
			return err
		}
	}
	if uint64(w.Offset()) != c.Offset {
		r.w = w
		r.digest, r.total, r.started = c.Digest, c.TotalSize, true
		r.next = uint64(w.Offset())
		return fmt.Errorf("%w: chunk at %d, partial at %d", ErrOffsetMismatch, c.Offset, w.Offset())
	}
	r.w, r.digest, r.total, r.started = w, c.Digest, c.TotalSize, true
	r.next = uint64(w.Offset())
	return nil
}

// Abort discards any partial data.
func (r *Receiver) Abort() {
	if r.w != nil {
		r.w.Abort()
		r.w = nil
	}
	r.done = true
}

// Close releases the Receiver but keeps the partial data so a retry can resume.
func (r *Receiver) Close() {
	if r.w != nil {
		CloseWriter(r.w)
		r.w = nil
	}
	r.done = true
}

// Send streams blob `digest` from `offset` to the end to send() in ChunkSize pieces; the first chunk
// carries digest and total_size, the last has eof=true. An empty blob (or offset == size) yields one
// empty eof chunk. offset > size is an error; a missing blob is ErrNotFound.
func Send(store Store, digest string, offset uint64, send func(*pb.BlobChunk) error) error {
	return SendRange(store, digest, offset, 0, send)
}

// ErrRange is returned (wrapped) for a byte range that lies beyond the blob.
var ErrRange = errors.New("blobs: range out of bounds")

// SendRange is Send for the bytes [offset, offset+length) (length 0 = to the end). Only that range
// is read from the store. The last chunk of the range has eof=true; total_size on the first chunk is
// always the whole blob's size.
func SendRange(store Store, digest string, offset, length uint64, send func(*pb.BlobChunk) error) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	size, err := store.Stat(digest)
	if err != nil {
		return err
	}
	total := uint64(size)
	if offset > total || length > total-offset {
		return fmt.Errorf("%w: offset %d length %d, blob is %d bytes", ErrRange, offset, length, total)
	}
	end := total
	if length > 0 {
		end = offset + length
	}
	f, err := store.Open(digest)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(int64(offset), io.SeekStart); err != nil {
		return err
	}
	pos := offset
	first := true
	for {
		n := end - pos
		if n > ChunkSize {
			n = ChunkSize
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(f, buf); err != nil {
			return fmt.Errorf("blobs: read %s at %d: %w", digest, pos, err)
		}
		c := &pb.BlobChunk{Offset: pos, Data: buf, Eof: pos+n == end}
		if first {
			c.Digest, c.TotalSize = digest, total
			first = false
		}
		if err := send(c); err != nil {
			return err
		}
		pos += n
		if c.Eof {
			return nil
		}
	}
}
