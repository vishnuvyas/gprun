package blobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/pb"
)

// Service implements pb.BlobsServer on a Store (the server registers it). Put verifies the
// stream against its digest; Get honours offset; Has returns the missing digests.
//
// Put semantics: if the blob already exists the call returns its BlobRef right after the first
// chunk without reading the rest (the client sees Send fail with io.EOF and gets the ref from
// CloseAndRecv; Upload handles this). A concurrent Put of the same digest waits (up to BusyWait)
// for the other to finish. Any failed or canceled Put discards its partial data; uploads always
// restart from offset 0.
type Service struct {
	pb.UnimplementedBlobsServer
	Store Store

	gets, rangeGets, manifests, bytesSent atomic.Uint64
}

// ServiceStats are cumulative counters of what the service has served (tests, observability).
type ServiceStats struct {
	Gets      uint64 // Get calls that started streaming (ranged or not)
	RangeGets uint64 // of which with length > 0
	Manifests uint64 // Manifest calls
	BytesSent uint64 // blob bytes sent by Get
}

// Stats returns the counters.
func (s *Service) Stats() ServiceStats {
	return ServiceStats{s.gets.Load(), s.rangeGets.Load(), s.manifests.Load(), s.bytesSent.Load()}
}

// MaxManifestPage bounds one Manifest response (granules).
const MaxManifestPage = 1 << 16

// BusyWait bounds how long Put waits for a concurrent upload of the same digest.
var BusyWait = 30 * time.Second

func toStatus(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok && status.Code(err) != codes.Unknown {
		return err
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, ErrBadDigest), errors.Is(err, ErrDigestMismatch), errors.Is(err, ErrBadChunk), errors.Is(err, ErrOffsetMismatch):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrBusy):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	if ctx != nil && ctx.Err() != nil {
		return toStatus(nil, ctx.Err())
	}
	return status.Error(codes.Internal, err.Error())
}

func (s *Service) Has(ctx context.Context, req *pb.HasRequest) (*pb.HasResponse, error) {
	resp := &pb.HasResponse{}
	for _, d := range req.GetDigests() {
		if !ValidDigest(d) {
			return nil, status.Errorf(codes.InvalidArgument, "malformed digest %q", d)
		}
		if !s.Store.Has(d) {
			resp.Missing = append(resp.Missing, d)
		}
	}
	return resp, nil
}

func (s *Service) Get(req *pb.GetRequest, stream pb.Blobs_GetServer) error {
	d := req.GetDigest()
	if !ValidDigest(d) {
		return status.Errorf(codes.InvalidArgument, "malformed digest %q", d)
	}
	size, err := s.Store.Stat(d)
	if err != nil {
		return toStatus(stream.Context(), err)
	}
	if req.GetOffset() > uint64(size) {
		return status.Errorf(codes.InvalidArgument, "offset %d beyond size %d", req.GetOffset(), size)
	}
	if req.GetLength() > uint64(size)-req.GetOffset() {
		return status.Errorf(codes.InvalidArgument, "range [%d, +%d) beyond size %d", req.GetOffset(), req.GetLength(), size)
	}
	ctx := stream.Context()
	s.gets.Add(1)
	if req.GetLength() > 0 {
		s.rangeGets.Add(1)
	}
	err = SendRange(s.Store, d, req.GetOffset(), req.GetLength(), func(c *pb.BlobChunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := stream.Send(c); err != nil {
			return err
		}
		s.bytesSent.Add(uint64(len(c.Data)))
		return nil
	})
	return toStatus(ctx, err)
}

func (s *Service) Manifest(ctx context.Context, req *pb.ManifestRequest) (*pb.ManifestResponse, error) {
	d := req.GetDigest()
	if !ValidDigest(d) {
		return nil, status.Errorf(codes.InvalidArgument, "malformed digest %q", d)
	}
	m, err := s.Store.Manifest(d)
	if err != nil {
		return nil, toStatus(ctx, err)
	}
	s.manifests.Add(1)
	total := uint64(len(m.Hashes) / 32)
	first := req.GetFirst()
	if first > total {
		return nil, status.Errorf(codes.InvalidArgument, "first granule %d beyond %d", first, total)
	}
	n := uint64(req.GetMax())
	if n == 0 || n > MaxManifestPage {
		n = MaxManifestPage
	}
	if n > total-first {
		n = total - first
	}
	return &pb.ManifestResponse{
		Size: uint64(m.Size), Granule: Granule, Total: total, First: first,
		Hashes: m.Hashes[first*32 : (first+n)*32],
	}, nil
}

func (s *Service) Put(stream pb.Blobs_PutServer) error {
	ctx := stream.Context()
	rcv := NewReceiver(s.Store)
	defer rcv.Abort() // no-op once committed
	first := true
	for {
		ch, err := stream.Recv()
		if err == io.EOF {
			return status.Error(codes.InvalidArgument, "stream ended before eof chunk")
		}
		if err != nil {
			return toStatus(ctx, err)
		}
		if first {
			if !ValidDigest(ch.GetDigest()) {
				return status.Error(codes.InvalidArgument, ErrBadDigest.Error())
			}
			if ref, ok, err := s.existing(ch); ok || err != nil {
				if err != nil {
					return err
				}
				return stream.SendAndClose(ref)
			}
		}
		ref, done, err := rcv.Add(ch)
		if first {
			first = false
			deadline := time.Now().Add(BusyWait)
			for errors.Is(err, ErrBusy) && time.Now().Before(deadline) {
				if ref, ok, serr := s.existing(ch); ok || serr != nil {
					if serr != nil {
						return serr
					}
					return stream.SendAndClose(ref)
				}
				select {
				case <-ctx.Done():
					return toStatus(ctx, ctx.Err())
				case <-time.After(25 * time.Millisecond):
				}
				ref, done, err = rcv.Add(ch)
			}
		}
		if err != nil {
			return toStatus(ctx, err)
		}
		if done {
			return stream.SendAndClose(ref)
		}
	}
}

// existing reports whether the blob named by the first chunk is already stored.
func (s *Service) existing(ch *pb.BlobChunk) (*pb.BlobRef, bool, error) {
	size, err := s.Store.Stat(ch.Digest)
	if err != nil {
		return nil, false, nil
	}
	if uint64(size) != ch.TotalSize {
		return nil, false, status.Errorf(codes.InvalidArgument, "total_size %d does not match stored size %d", ch.TotalSize, size)
	}
	return &pb.BlobRef{Digest: ch.Digest, Size: uint64(size)}, true, nil
}

// ---- client helpers ----

var errRestart = errors.New("restart from zero")

// Download fetches `digest` from the server into store via Blobs.Get, resuming a partial one;
// a no-op if store already has it. Partial progress is kept on failure so a retry resumes.
// Errors wrap the digest; ErrNotFound if the server lacks it, ErrDigestMismatch if corrupted.
func Download(ctx context.Context, c pb.BlobsClient, store Store, digest string) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	if store.Has(digest) {
		return nil
	}
	var off uint64
	if ps, ok := store.(PartialSizer); ok {
		off = uint64(ps.PartialSize(digest))
	}
	err := download(ctx, c, store, digest, off)
	if errors.Is(err, errRestart) {
		if pd, ok := store.(PartialDiscarder); ok {
			pd.DiscardPartial(digest)
		}
		err = download(ctx, c, store, digest, 0)
	}
	if err != nil {
		if status.Code(err) == codes.NotFound {
			err = fmt.Errorf("%w (%v)", ErrNotFound, err)
		}
		return fmt.Errorf("blobs: download %s: %w", digest, err)
	}
	return nil
}

func download(ctx context.Context, c pb.BlobsClient, store Store, digest string, off uint64) error {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.Get(cctx, &pb.GetRequest{Digest: digest, Offset: off})
	if err != nil {
		return err
	}
	rcv := NewReceiver(store)
	first := true
	for {
		ch, err := stream.Recv()
		if err == io.EOF {
			rcv.Close()
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			rcv.Close()
			if off > 0 && status.Code(err) == codes.InvalidArgument {
				return errRestart
			}
			return err
		}
		if first {
			first = false
			if ch.Digest != digest {
				rcv.Close()
				return fmt.Errorf("%w: server sent digest %q", ErrBadChunk, ch.Digest)
			}
		}
		_, done, err := rcv.Add(ch)
		if err != nil {
			if errors.Is(err, ErrOffsetMismatch) {
				rcv.Abort()
				if off > 0 {
					return errRestart
				}
				return err
			}
			if errors.Is(err, ErrDigestMismatch) || errors.Is(err, ErrBusy) {
				return err
			}
			rcv.Close()
			return err
		}
		if done {
			return nil
		}
	}
}

// Upload sends `digest` from store with Blobs.Put (a no-op if the server Has it).
func Upload(ctx context.Context, c pb.BlobsClient, store Store, digest string) error {
	if !ValidDigest(digest) {
		return ErrBadDigest
	}
	if _, err := store.Stat(digest); err != nil {
		return fmt.Errorf("blobs: upload %s: %w", digest, err)
	}
	resp, err := c.Has(ctx, &pb.HasRequest{Digests: []string{digest}})
	if err != nil {
		return fmt.Errorf("blobs: upload %s: %w", digest, err)
	}
	if len(resp.Missing) == 0 {
		return nil
	}
	return upload(ctx, c, store, digest)
}

func upload(ctx context.Context, c pb.BlobsClient, store Store, digest string) error {
	wrap := func(err error) error { return fmt.Errorf("blobs: upload %s: %w", digest, err) }
	size, err := store.Stat(digest)
	if err != nil {
		return wrap(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.Put(cctx)
	if err != nil {
		return wrap(err)
	}
	serr := Send(store, digest, 0, stream.Send)
	if serr != nil && !errors.Is(serr, io.EOF) {
		return wrap(serr)
	}
	// io.EOF from Send means the server ended the call early (blob already present, or an error):
	// CloseAndRecv returns which.
	ref, err := stream.CloseAndRecv()
	if err != nil {
		return wrap(err)
	}
	if ref.GetDigest() != digest || ref.GetSize() != uint64(size) {
		return wrap(fmt.Errorf("server returned ref %s/%d", ref.GetDigest(), ref.GetSize()))
	}
	return nil
}

// runParallel runs fn over items with bounded parallelism; the first error cancels the rest.
func runParallel(ctx context.Context, parallel int, items []string, fn func(context.Context, string) error) error {
	if parallel <= 0 {
		parallel = 4
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	sem := make(chan struct{}, parallel)
loop:
	for _, it := range items {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		wg.Add(1)
		go func(it string) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			if err := fn(ctx, it); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
			}
		}(it)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func dedupeValid(digests []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, d := range digests {
		if !ValidDigest(d) {
			return nil, fmt.Errorf("%w: %q", ErrBadDigest, d)
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out, nil
}

// DownloadAll fetches the missing ones of digests with up to `parallel` concurrent Gets.
func DownloadAll(ctx context.Context, c pb.BlobsClient, store Store, digests []string, parallel int) error {
	return DownloadAllReport(ctx, c, store, digests, parallel, nil)
}

// DownloadAllReport is DownloadAll that calls done(digest, bytes, elapsed) after each blob it had
// to fetch (blobs already in store are not reported and cause no Blobs.Get call).
func DownloadAllReport(ctx context.Context, c pb.BlobsClient, store Store, digests []string, parallel int, done func(digest string, size int64, elapsed time.Duration)) error {
	ds, err := dedupeValid(digests)
	if err != nil {
		return err
	}
	var need []string
	for _, d := range ds {
		if !store.Has(d) {
			need = append(need, d)
		}
	}
	return runParallel(ctx, parallel, need, func(ctx context.Context, d string) error {
		start := time.Now()
		if err := Download(ctx, c, store, d); err != nil {
			return err
		}
		if done != nil {
			size, _ := store.Stat(d)
			done(d, size, time.Since(start))
		}
		return nil
	})
}

// UploadMissing uploads whichever of digests the server lacks (one Has call), up to `parallel` at a time.
func UploadMissing(ctx context.Context, c pb.BlobsClient, store Store, digests []string, parallel int) error {
	ds, err := dedupeValid(digests)
	if err != nil {
		return err
	}
	if len(ds) == 0 {
		return nil
	}
	for _, d := range ds {
		if _, err := store.Stat(d); err != nil {
			return fmt.Errorf("blobs: upload %s: %w", d, err)
		}
	}
	resp, err := c.Has(ctx, &pb.HasRequest{Digests: ds})
	if err != nil {
		return fmt.Errorf("blobs: has: %w", err)
	}
	return runParallel(ctx, parallel, resp.Missing, func(ctx context.Context, d string) error {
		return upload(ctx, c, store, d)
	})
}
