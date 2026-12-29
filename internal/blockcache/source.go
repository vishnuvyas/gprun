package blockcache

import (
	"context"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

// GRPCSource is a Source backed by the server's Blobs service.
type GRPCSource struct{ C pb.BlobsClient }

func (g GRPCSource) Manifest(ctx context.Context, digest string) (blobs.Manifest, error) {
	return blobs.FetchManifest(ctx, g.C, digest)
}

func (g GRPCSource) FetchRange(ctx context.Context, digest string, off, length uint64, fn func(off uint64, p []byte) error) error {
	return blobs.FetchRange(ctx, g.C, digest, off, length, fn)
}
