package web

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"gpurun/internal/abi"
	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
	"gpurun/internal/server"
	"gpurun/internal/web/api"
)

// Preview support (WEB.md section 4/7): the API tells the browser runtime where to fetch the job's
// package and inputs; /blobs/{digest} serves them. Nothing here changes server state.

const (
	// maxPreviewPackage: the browser loads the package into memory.
	maxPreviewPackage = 256 << 20
	// previewInputCap is the runtime's default total input cap, repeated here only for the note.
	previewInputCap = 256 << 20
	maxManifestSize = 1 << 20
)

type previewer struct {
	s    *Server
	mu   sync.Mutex
	man  map[string]*manifestEntry
	keys []string
}

type manifestEntry struct {
	m    *pkg.Manifest
	size int64
	err  error
}

func newPreviewer(s *Server) *previewer { return &previewer{s: s, man: map[string]*manifestEntry{}} }

// manifest reads manifest.json out of the package tar by walking the headers only (the blob is
// seekable, so file bodies are skipped, not read). Results are cached by digest (blobs are immutable).
func (p *previewer) manifest(digest string) (*pkg.Manifest, int64, error) {
	p.mu.Lock()
	if e := p.man[digest]; e != nil {
		p.mu.Unlock()
		return e.m, e.size, e.err
	}
	p.mu.Unlock()
	m, size, err := p.readManifest(digest)
	if err != nil && errors.Is(err, blobs.ErrNotFound) {
		return nil, 0, err // not cached: the blob may be uploaded later
	}
	p.mu.Lock()
	p.man[digest] = &manifestEntry{m, size, err}
	p.keys = append(p.keys, digest)
	if len(p.keys) > 256 {
		delete(p.man, p.keys[0])
		p.keys = p.keys[1:]
	}
	p.mu.Unlock()
	return m, size, err
}

func (p *previewer) readManifest(digest string) (*pkg.Manifest, int64, error) {
	rs, err := p.s.srv.OpenViewBlob(digest)
	if err != nil {
		return nil, 0, err
	}
	defer rs.Close()
	size, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, 0, err
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	tr := tar.NewReader(rs)
	for i := 0; i < 100000; i++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, size, fmt.Errorf("not a tar archive: %v", err)
		}
		if h.Typeflag == tar.TypeReg && path.Clean(h.Name) == pkg.ManifestName {
			if h.Size > maxManifestSize {
				return nil, size, errors.New("manifest.json is too large")
			}
			b, err := io.ReadAll(io.LimitReader(tr, maxManifestSize))
			if err != nil {
				return nil, size, err
			}
			m, err := pkg.ParseManifest(b)
			return m, size, err
		}
	}
	return nil, size, errors.New("the archive has no manifest.json")
}

// resolved is everything the preview of one job needs.
type resolved struct {
	ok       bool
	reason   string
	manifest *pkg.Manifest
	pkgSize  int64
	notes    []string
	inputs   []previewInput
}

type previewInput struct {
	Path string `json:"path"`
	URL  string `json:"url"`
	Size uint64 `json:"size"`
}

func (p *previewer) resolve(spec *pb.JobSpec) resolved {
	d := spec.GetPackage().GetDigest()
	if d == "" {
		return resolved{reason: "the job has no package"}
	}
	if !p.s.srv.HasBlob(d) {
		return resolved{reason: "the job's package is no longer in the server's store (it was garbage-collected, or never uploaded), so it cannot be run in the browser"}
	}
	m, size, err := p.manifest(d)
	switch {
	case errors.Is(err, server.ErrBlobNotServed):
		return resolved{reason: "the package is not referenced by a stored job, so the server does not serve it"}
	case err != nil:
		return resolved{reason: "the package cannot be read as a gpurun package: " + err.Error()}
	case size > maxPreviewPackage:
		return resolved{reason: fmt.Sprintf("the package is %s, more than the %s a browser preview loads into memory", humanBytes(uint64(size)), humanBytes(maxPreviewPackage))}
	}
	r := resolved{ok: true, manifest: m, pkgSize: size}
	var total uint64
	for _, in := range spec.GetInputs() {
		b := in.GetBlob()
		switch {
		case b.GetDigest() == "":
			r.notes = append(r.notes, fmt.Sprintf("input %s lives on the shared file share %s:%s and cannot be fetched by the browser; the preview runs without it",
				in.GetPath(), in.GetShared().GetRoot(), in.GetShared().GetPath()))
		case !p.s.srv.HasBlob(b.GetDigest()):
			r.notes = append(r.notes, fmt.Sprintf("input %s is no longer in the server's store (garbage-collected, or only on a shared file share); the preview runs without it", in.GetPath()))
		default:
			r.inputs = append(r.inputs, previewInput{Path: in.GetPath(), URL: blobURL(b.GetDigest()), Size: b.GetSize()})
			total += b.GetSize()
		}
	}
	if total > previewInputCap {
		r.notes = append(r.notes, fmt.Sprintf("the inputs total %s, above the %s the preview runtime fetches by default: it will refuse to run unless you raise its cap", humanBytes(total), humanBytes(previewInputCap)))
	}
	if spec.GetRequirements().GetGpu() {
		r.notes = append(r.notes, "this job needs a GPU: the preview needs WebGPU in your browser and runs on YOUR machine's GPU")
	}
	if m.Checkpoint.Supported {
		r.notes = append(r.notes, "the package supports checkpoints: in the preview checkpoint_commit reports 'not enabled' and control_poll always returns 0")
	}
	return r
}

func blobURL(digest string) string { return "/blobs/" + digest }

func humanBytes(n uint64) string {
	const u = 1024.0
	v := float64(n)
	for _, s := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
		if v < u || s == "TiB" {
			if s == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", v, s)
		}
		v /= u
	}
	return fmt.Sprintf("%d B", n)
}

// availability is the `preview` object of the job detail.
func (p *previewer) availability(spec *pb.JobSpec) api.Preview {
	r := p.resolve(spec)
	if r.ok {
		return api.Preview{Available: true}
	}
	return api.Preview{Available: false, Reason: api.S(r.reason)}
}

type previewPackage struct {
	URL     string `json:"url"`
	Size    uint64 `json:"size"`
	SHA256  string `json:"sha256"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Entry   string `json:"entry"`
}

type previewResponse struct {
	Available  bool              `json:"available"`
	Reason     *string           `json:"reason"`
	JobID      string            `json:"job_id"`
	Package    *previewPackage   `json:"package"`
	Inputs     []previewInput    `json:"inputs"`
	Args       []string          `json:"args"`
	Params     map[string]string `json:"params"`
	Limits     map[string]any    `json:"limits"`
	ABIVersion int               `json:"abi_version"`
	Notes      []string          `json:"notes"`
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, spec, ok := s.srv.JobDetail(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such job")
		return
	}
	res := s.pre.resolve(spec)
	out := previewResponse{JobID: id, Inputs: []previewInput{}, Args: []string{}, Params: map[string]string{}, Notes: []string{},
		Limits: map[string]any{}, ABIVersion: abi.Version}
	if !res.ok {
		writeErr(w, http.StatusConflict, "preview_unavailable", res.reason)
		return
	}
	d := spec.GetPackage().GetDigest()
	m := res.manifest
	out.Available = true
	out.Package = &previewPackage{URL: blobURL(d), Size: uint64(res.pkgSize), SHA256: strings.TrimPrefix(d, blobs.Prefix),
		Name: m.Name, Version: m.Version, Entry: m.Entry}
	out.Inputs = append(out.Inputs, res.inputs...)
	out.Args = append(append(out.Args, m.Args...), spec.GetArgs()...)
	for k, v := range spec.GetParams() {
		out.Params[k] = v
	}
	// Limits: the manifest's, overridden by the job's (the same rule the worker applies).
	lim := spec.GetLimits()
	pick := func(job uint32, man int) int {
		if job > 0 {
			return int(job)
		}
		return man
	}
	out.Limits["max_memory_pages"] = m.Limits.MaxMemoryPages
	out.Limits["timeout_seconds"] = pick(lim.GetTimeoutSeconds(), m.Limits.TimeoutSeconds)
	out.Limits["heartbeat_timeout_seconds"] = pick(lim.GetHeartbeatTimeoutSeconds(), m.Limits.HeartbeatTimeoutSeconds)
	maxCk := int64(m.Limits.MaxCheckpointBytes)
	if lim.GetMaxCheckpointBytes() > 0 {
		maxCk = int64(lim.GetMaxCheckpointBytes())
	}
	out.Limits["max_checkpoint_bytes"] = maxCk
	if lim.GetMaxOutputBytes() > 0 {
		out.Limits["max_output_bytes"] = lim.GetMaxOutputBytes()
	}
	out.Notes = append(out.Notes, res.notes...)
	writeJSON(w, http.StatusOK, out)
}

// handleBlob serves a blob that a stored job references, with Range support and immutable caching.
// There is no listing and no way to ask for a digest no job uses.
func (s *Server) handleBlob(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("digest")
	if !blobs.ValidDigest(digest) {
		writeErr(w, http.StatusNotFound, "not_found", "no such blob")
		return
	}
	if strings.Contains(r.Header.Get("Range"), ",") {
		w.Header().Set("Content-Range", "bytes */*")
		writeErr(w, http.StatusRequestedRangeNotSatisfiable, "bad_range", "multiple ranges are not supported")
		return
	}
	select {
	case s.blobSem <- struct{}{}:
		defer func() { <-s.blobSem }()
	default:
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusTooManyRequests, "too_many_downloads", "too many blob downloads in progress")
		return
	}
	rs, err := s.srv.OpenViewBlob(digest)
	switch {
	case errors.Is(err, server.ErrBlobNotServed), errors.Is(err, blobs.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		writeErr(w, http.StatusNotFound, "not_found", "no such blob (it is not referenced by a job, or it was garbage-collected)")
		return
	case err != nil:
		s.log.Error("open blob", "digest", digest, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal", "could not open the blob")
		return
	}
	defer rs.Close()
	h := w.Header()
	h.Set("ETag", `"`+digest+`"`)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="`+strings.TrimPrefix(digest, blobs.Prefix)[:16]+`.bin"`)
	h.Set("Accept-Ranges", "bytes")
	// ServeContent answers Range, If-Range, If-None-Match (304) and HEAD; the zero modtime means no
	// Last-Modified: the digest is the validator.
	http.ServeContent(newDeadlineWriter(w, time.Minute), r, "", time.Time{}, rs)
}
