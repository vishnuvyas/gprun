package blobs

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/pb"
)

// FetchRange streams the bytes [off, off+length) of blob `digest` with one Blobs.Get call and hands
// them to fn in order (off is the absolute offset of p; p is only valid during the call). length
// must be > 0. The response is validated: right digest, consecutive offsets, exactly `length` bytes,
// eof on the last chunk. fn returning an error stops the stream with that error.
func FetchRange(ctx context.Context, c pb.BlobsClient, digest string, off, length uint64, fn func(off uint64, p []byte) error) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	if length == 0 {
		return errors.New("blobs: FetchRange needs a positive length")
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.Get(cctx, &pb.GetRequest{Digest: digest, Offset: off, Length: length})
	if err != nil {
		return err
	}
	next, end := off, off+length
	first := true
	for {
		ch, err := stream.Recv()
		if err == io.EOF {
			if next != end {
				return fmt.Errorf("%w: stream ended at %d, want %d", io.ErrUnexpectedEOF, next, end)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if first {
			first = false
			if ch.Digest != digest {
				return fmt.Errorf("%w: server sent digest %q", ErrBadChunk, ch.Digest)
			}
		}
		if len(ch.Data) > MaxChunk {
			return bad("chunk of %d bytes exceeds %d", len(ch.Data), MaxChunk)
		}
		if ch.Offset != next {
			return bad("offset %d, expected %d", ch.Offset, next)
		}
		if next+uint64(len(ch.Data)) > end {
			return bad("data past the requested range")
		}
		if len(ch.Data) > 0 {
			if err := fn(next, ch.Data); err != nil {
				return err
			}
			next += uint64(len(ch.Data))
		}
		if ch.Eof {
			if next != end {
				return bad("eof at %d, want %d", next, end)
			}
			return nil
		}
	}
}

// FetchManifest downloads a blob's whole granule-hash manifest (paged). A server that does not
// implement Manifest yields an UNIMPLEMENTED status error.
func FetchManifest(ctx context.Context, c pb.BlobsClient, digest string) (Manifest, error) {
	if !ValidDigest(digest) {
		return Manifest{}, ErrBadDigest
	}
	var m Manifest
	var total uint64
	for first := uint64(0); ; {
		r, err := c.Manifest(ctx, &pb.ManifestRequest{Digest: digest, First: first})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				err = fmt.Errorf("%w (%v)", ErrNotFound, err)
			}
			return Manifest{}, err
		}
		if r.Granule != Granule {
			return Manifest{}, fmt.Errorf("blobs: server uses a %d byte manifest granule, want %d", r.Granule, Granule)
		}
		if first == 0 {
			m.Size, total = int64(r.Size), r.Total
			if uint64(Granules(m.Size)) != total {
				return Manifest{}, fmt.Errorf("blobs: manifest of %s: %d granules for %d bytes", digest, total, r.Size)
			}
			m.Hashes = make([]byte, 0, total*32)
		} else if int64(r.Size) != m.Size || r.Total != total {
			return Manifest{}, fmt.Errorf("blobs: manifest of %s changed between pages", digest)
		}
		if r.First != first || len(r.Hashes)%32 != 0 {
			return Manifest{}, fmt.Errorf("blobs: malformed manifest page of %s", digest)
		}
		m.Hashes = append(m.Hashes, r.Hashes...)
		first += uint64(len(r.Hashes) / 32)
		if first >= total {
			return m, nil
		}
		if len(r.Hashes) == 0 {
			return Manifest{}, fmt.Errorf("blobs: empty manifest page of %s at %d/%d", digest, first, total)
		}
	}
}
