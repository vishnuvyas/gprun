package submit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/pb"
)

const (
	digestPrefix = "sha256:"
	chunkSize    = 256 << 10
)

// ValidRelPath checks a guest-visible relative path (InputFile.path / OutputFile.path):
// slash-separated, no empty/"."/".." elements, not absolute, no NUL or backslash, valid UTF-8.
func ValidRelPath(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if !utf8.ValidString(p) {
		return errors.New("path is not valid UTF-8")
	}
	if strings.ContainsAny(p, "\x00\\") {
		return errors.New("path contains NUL or backslash")
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("path is absolute")
	}
	for _, el := range strings.Split(p, "/") {
		switch el {
		case "":
			return errors.New("path has an empty element")
		case ".", "..":
			return fmt.Errorf("path has a %q element", el)
		}
	}
	return nil
}

func validDigest(s string) bool {
	if !strings.HasPrefix(s, digestPrefix) || len(s) != len(digestPrefix)+64 {
		return false
	}
	for _, c := range s[len(digestPrefix):] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func sumString(h hash.Hash) string { return digestPrefix + hex.EncodeToString(h.Sum(nil)) }

// HashFile returns the blob reference (digest + size) of a regular file.
func HashFile(path string) (*pb.BlobRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	return &pb.BlobRef{Digest: sumString(h), Size: uint64(n)}, nil
}

// UploadFile hashes the file, asks the server whether it has it, and sends it only if not.
// It verifies that the bytes sent are the bytes hashed (the file must not change meanwhile).
func (c *Client) UploadFile(ctx context.Context, path string) (*pb.BlobRef, error) {
	ref, err := HashFile(path)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	open := func() (io.ReadCloser, error) { return os.Open(path) }
	return c.upload(ctx, name, ref, open)
}

// UploadBytes is UploadFile for in-memory data.
func (c *Client) UploadBytes(ctx context.Context, name string, data []byte) (*pb.BlobRef, error) {
	sum := sha256.Sum256(data)
	ref := &pb.BlobRef{Digest: digestPrefix + hex.EncodeToString(sum[:]), Size: uint64(len(data))}
	open := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	return c.upload(ctx, name, ref, open)
}

func (c *Client) upload(ctx context.Context, name string, ref *pb.BlobRef, open func() (io.ReadCloser, error)) (*pb.BlobRef, error) {
	var has *pb.HasResponse
	err := retry(ctx, func() (err error) {
		has, err = c.blobs.Has(ctx, &pb.HasRequest{Digests: []string{ref.Digest}})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("checking %s on server: %w", name, err)
	}
	missing := false
	for _, d := range has.GetMissing() {
		if d == ref.Digest {
			missing = true
		}
	}
	if !missing {
		if c.OnUpload != nil {
			c.OnUpload(name, ref, false)
		}
		return ref, nil
	}
	// Put is idempotent, so a transient failure restarts the whole stream.
	err = retry(ctx, func() error {
		r, err := open()
		if err != nil {
			return err
		}
		defer r.Close()
		return c.putStream(ctx, name, ref, r)
	})
	if err != nil {
		return nil, fmt.Errorf("uploading %s: %w", name, err)
	}
	if c.OnUpload != nil {
		c.OnUpload(name, ref, true)
	}
	return ref, nil
}

func (c *Client) putStream(ctx context.Context, name string, ref *pb.BlobRef, r io.Reader) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := c.blobs.Put(sctx)
	if err != nil {
		return err
	}
	h := sha256.New()
	buf := make([]byte, chunkSize)
	var off uint64
	first := true
	for {
		n, rerr := io.ReadFull(r, buf)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return rerr
		}
		eof := rerr != nil // short read or EOF: this is the last chunk
		h.Write(buf[:n])
		ch := &pb.BlobChunk{Offset: off, Data: buf[:n], Eof: eof}
		if first {
			ch.Digest, ch.TotalSize = ref.Digest, ref.Size
			first = false
		}
		off += uint64(n)
		if off > ref.Size {
			return fmt.Errorf("%s changed while uploading (more than the declared %d bytes)", name, ref.Size)
		}
		if eof {
			if off != ref.Size || sumString(h) != ref.Digest {
				return fmt.Errorf("%s changed while uploading (digest or size differs from what was hashed)", name)
			}
		}
		if err := st.Send(ch); err != nil {
			if errors.Is(err, io.EOF) { // server closed the stream: the real status is in CloseAndRecv
				_, rerr := st.CloseAndRecv()
				if rerr != nil {
					return rerr
				}
			}
			return err
		}
		if c.OnProgress != nil {
			c.OnProgress(name, off, ref.Size)
		}
		if eof {
			break
		}
	}
	got, err := st.CloseAndRecv()
	if err != nil {
		return err
	}
	if got.GetDigest() != ref.Digest || got.GetSize() != ref.Size {
		return fmt.Errorf("server stored %s (%d bytes), expected %s (%d bytes)", got.GetDigest(), got.GetSize(), ref.Digest, ref.Size)
	}
	return nil
}

// Download streams the blob into w, verifying size and digest. A broken stream is resumed from
// the byte offset reached so far (bytes already written to w are never rewritten).
func (c *Client) Download(ctx context.Context, ref *pb.BlobRef, w io.Writer) error {
	if !validDigest(ref.GetDigest()) {
		return fmt.Errorf("malformed digest %q", ref.GetDigest())
	}
	h := sha256.New()
	var off uint64
	fails := 0
	for {
		progressed, err := c.getOnce(ctx, ref, &off, h, w)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if status.Code(err) != codes.Unavailable {
			return err
		}
		if progressed {
			fails = 0
		}
		fails++
		if fails > retryMax {
			return err
		}
		if err := sleepCtx(ctx, backoff(fails)); err != nil {
			return err
		}
	}
	if off != ref.Size {
		return fmt.Errorf("download of %s: got %d bytes, expected %d", ref.Digest, off, ref.Size)
	}
	if got := sumString(h); got != ref.Digest {
		return fmt.Errorf("download of %s: digest mismatch (got %s)", ref.Digest, got)
	}
	return nil
}

func (c *Client) getOnce(ctx context.Context, ref *pb.BlobRef, off *uint64, h hash.Hash, w io.Writer) (progressed bool, err error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := c.blobs.Get(sctx, &pb.GetRequest{Digest: ref.Digest, Offset: *off})
	if err != nil {
		return false, err
	}
	for {
		ch, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return progressed, nil
		}
		if err != nil {
			return progressed, err
		}
		if ch.GetOffset() != *off {
			return progressed, fmt.Errorf("download of %s: chunk at offset %d, expected %d", ref.Digest, ch.GetOffset(), *off)
		}
		if ch.GetTotalSize() != 0 && ch.GetTotalSize() != ref.Size {
			return progressed, fmt.Errorf("download of %s: server reports size %d, expected %d", ref.Digest, ch.GetTotalSize(), ref.Size)
		}
		if *off+uint64(len(ch.GetData())) > ref.Size {
			return progressed, fmt.Errorf("download of %s: more data than the declared %d bytes", ref.Digest, ref.Size)
		}
		if _, err := w.Write(ch.GetData()); err != nil {
			return progressed, err
		}
		h.Write(ch.GetData())
		*off += uint64(len(ch.GetData()))
		progressed = true
		if c.OnProgress != nil {
			c.OnProgress(ref.Digest, *off, ref.Size)
		}
	}
}
