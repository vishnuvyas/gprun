// Package ckpt implements checkpoints (DIST.md section 14): an immutable, content-addressed snapshot of
// the guest's /ckpt directory. A checkpoint is a set of blobs (one per file) plus a manifest, itself a
// blob, so it can be stored, uploaded, downloaded and restored on any worker with the same
// blobs.Store machinery as packages and inputs.
package ckpt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/blobs"
	"gpurun/internal/ctl"
	"gpurun/internal/pb"
	"gpurun/internal/vfs"
)

// FormatVersion is the manifest format version.
const FormatVersion = 1

// MaxMeta is the largest meta document checkpoint_commit accepts.
const MaxMeta = 64 << 10

// MaxFiles bounds the number of files in one checkpoint.
const MaxFiles = 100000

// Errors.
var (
	ErrTooLarge   = ctl.ErrTooLarge
	ErrBadMeta    = ctl.ErrBadMeta
	ErrNoManifest = errors.New("ckpt: no checkpoint found")
)

// File is one file of a checkpoint.
type File struct {
	Path   string `json:"path"` // relative to /ckpt, slash separated
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Manifest describes one checkpoint. Its canonical JSON (Marshal) is stored as a blob.
type Manifest struct {
	Version      int             `json:"version"`
	CheckpointID string          `json:"checkpoint_id"`
	JobID        string          `json:"job_id"`
	Attempt      uint32          `json:"attempt"`
	Seq          uint64          `json:"seq"`
	Step         uint64          `json:"step"`
	Meta         json.RawMessage `json:"meta,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	Files        []File          `json:"files"`
	TotalSize    uint64          `json:"total_size"`
}

// Marshal is the canonical encoding of m.
func (m *Manifest) Marshal() ([]byte, error) { return json.Marshal(m) }

// Parse decodes and validates a manifest document.
func Parse(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("ckpt: manifest: %w", err)
	}
	if m.Version != FormatVersion {
		return nil, fmt.Errorf("ckpt: unsupported manifest version %d", m.Version)
	}
	if m.CheckpointID == "" {
		return nil, errors.New("ckpt: manifest without checkpoint_id")
	}
	var total uint64
	seen := map[string]bool{}
	for _, f := range m.Files {
		if err := vfs.ValidatePath(f.Path); err != nil {
			return nil, fmt.Errorf("ckpt: manifest file %q: %w", f.Path, err)
		}
		if !blobs.ValidDigest(f.Digest) || f.Size < 0 {
			return nil, fmt.Errorf("ckpt: manifest file %q: bad digest or size", f.Path)
		}
		if seen[f.Path] {
			return nil, fmt.Errorf("ckpt: manifest lists %q twice", f.Path)
		}
		seen[f.Path] = true
		total += uint64(f.Size)
	}
	if total != m.TotalSize {
		return nil, fmt.Errorf("ckpt: manifest total_size %d does not match its files (%d)", m.TotalSize, total)
	}
	return &m, nil
}

// Digests lists every blob the checkpoint needs (its files; the manifest blob is separate).
func (m *Manifest) Digests() []string {
	out := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		out = append(out, f.Digest)
	}
	return out
}

// Ref is the wire form of m; manifest is the digest and size of its manifest blob.
func (m *Manifest) Ref(manifest *pb.BlobRef) *pb.CheckpointRef {
	r := &pb.CheckpointRef{
		CheckpointId: m.CheckpointID, JobId: m.JobID, Attempt: m.Attempt, Seq: m.Seq, Step: m.Step,
		Meta: []byte(m.Meta), Created: timestamppb.New(m.CreatedAt), TotalSize: m.TotalSize, Manifest: manifest,
	}
	for _, f := range m.Files {
		r.Files = append(r.Files, &pb.OutputFile{Path: f.Path, Blob: &pb.BlobRef{Digest: f.Digest, Size: uint64(f.Size)}})
	}
	return r
}

// FromRef is the inverse of Ref (the manifest blob reference is not part of the manifest).
func FromRef(r *pb.CheckpointRef) *Manifest {
	m := &Manifest{
		Version: FormatVersion, CheckpointID: r.GetCheckpointId(), JobID: r.GetJobId(), Attempt: r.GetAttempt(),
		Seq: r.GetSeq(), Step: r.GetStep(), TotalSize: r.GetTotalSize(),
	}
	if len(r.GetMeta()) > 0 {
		m.Meta = json.RawMessage(r.GetMeta())
	}
	if r.GetCreated() != nil {
		m.CreatedAt = r.GetCreated().AsTime()
	}
	for _, f := range r.GetFiles() {
		m.Files = append(m.Files, File{Path: f.GetPath(), Digest: f.GetBlob().GetDigest(), Size: int64(f.GetBlob().GetSize())})
	}
	return m
}

// AllDigests is every blob of a wire checkpoint: files plus the manifest document.
func AllDigests(r *pb.CheckpointRef) []string {
	var out []string
	for _, f := range r.GetFiles() {
		out = append(out, f.GetBlob().GetDigest())
	}
	if d := r.GetManifest().GetDigest(); d != "" {
		out = append(out, d)
	}
	return out
}

// ValidateRef checks a wire checkpoint's syntax (digests, paths, totals).
func ValidateRef(r *pb.CheckpointRef) error {
	if r == nil {
		return errors.New("nil checkpoint")
	}
	if r.CheckpointId == "" || len(r.CheckpointId) > 128 {
		return errors.New("checkpoint without a valid id")
	}
	if !blobs.ValidDigest(r.GetManifest().GetDigest()) {
		return errors.New("checkpoint without a manifest digest")
	}
	var total uint64
	seen := map[string]bool{}
	for _, f := range r.Files {
		if err := vfs.ValidatePath(f.GetPath()); err != nil {
			return fmt.Errorf("checkpoint file %q: %w", f.GetPath(), err)
		}
		if f.GetBlob() == nil || !blobs.ValidDigest(f.Blob.Digest) {
			return fmt.Errorf("checkpoint file %q: bad digest", f.GetPath())
		}
		if seen[f.Path] {
			return fmt.Errorf("checkpoint lists %q twice", f.Path)
		}
		seen[f.Path] = true
		total += f.Blob.Size
	}
	if total != r.TotalSize {
		return errors.New("checkpoint total_size does not match its files")
	}
	return nil
}

// Committer takes checkpoints of one run. Commit is its ctl.CommitFunc.
type Committer struct {
	Dir         string      // host path of the guest's /ckpt
	Store       blobs.Store // where file and manifest blobs go
	ManifestDir string      // durable local record, one <seq>.json per checkpoint
	JobID       string
	Attempt     uint32
	MaxBytes    uint64 // 0 = unlimited
	// Keep is how many local manifests to keep (0 = all). With ExclusiveStore the blobs of dropped
	// manifests are removed too (a worker's store is a shared cache: its GC handles them).
	Keep           int
	ExclusiveStore bool
	// Emit records run-log events (checkpoint_begin, checkpoint_commit). May be nil.
	Emit func(typ string, fields map[string]any)
	// OnCommit is called after a checkpoint is durable locally, on the guest's goroutine. May be nil.
	OnCommit func(m *Manifest, manifest *pb.BlobRef)
	// Now is the clock (tests).
	Now func() time.Time

	mu  sync.Mutex
	seq uint64
}

// SetSeq sets the last sequence number used (the next commit is n+1): after a resume, n is the
// resumed checkpoint's seq, so seq keeps growing across attempts.
func (c *Committer) SetSeq(n uint64) { c.mu.Lock(); c.seq = n; c.mu.Unlock() }

func (c *Committer) emit(typ string, f map[string]any) {
	if c.Emit != nil {
		c.Emit(typ, f)
	}
}

// scanned is one file found under /ckpt.
type scanned struct {
	rel  string
	abs  string
	size int64
}

// scan lists the regular files under dir, sorted. Symlinks and special files are errors: the
// checkpoint is a plain file tree.
func scan(dir string, maxBytes uint64) ([]scanned, uint64, error) {
	var out []scanned
	var total uint64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			return nil
		case d.Type().IsRegular():
		default:
			return fmt.Errorf("/ckpt/%s is not a regular file (%s): checkpoints are plain file trees", rel, d.Type())
		}
		if err := vfs.ValidatePath(rel); err != nil {
			return fmt.Errorf("/ckpt/%s: %w", rel, err)
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if len(out) >= MaxFiles {
			return fmt.Errorf("more than %d files in /ckpt", MaxFiles)
		}
		total += uint64(st.Size())
		if maxBytes > 0 && total > maxBytes {
			return fmt.Errorf("%w: /ckpt holds more than %d bytes", ErrTooLarge, maxBytes)
		}
		out = append(out, scanned{rel: rel, abs: p, size: st.Size()})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, total, nil
}

// DirSize is the total size of the regular files under dir.
func DirSize(dir string) uint64 {
	var n uint64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if st, e := d.Info(); e == nil {
				n += uint64(st.Size())
			}
		}
		return nil
	})
	return n
}

// Commit snapshots the current contents of Dir. It copies every file into the blob store (a real
// copy, not a link: the guest keeps modifying the originals) while hashing it, stores the manifest
// as a blob, and only then writes the manifest file that makes the checkpoint exist: an atomic
// rename, so a failure or crash at any earlier point leaves the previous checkpoint the newest and
// at worst some unreferenced blobs. It returns the new sequence number.
func (c *Committer) Commit(ctx context.Context, step uint64, meta []byte) (uint64, error) {
	if len(meta) > MaxMeta {
		return 0, ErrBadMeta
	}
	var rawMeta json.RawMessage
	if len(bytes.TrimSpace(meta)) > 0 {
		if !json.Valid(meta) {
			return 0, ErrBadMeta
		}
		var buf bytes.Buffer
		json.Compact(&buf, meta)
		rawMeta = buf.Bytes()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	start := time.Now()
	seq := c.seq + 1
	c.emit("checkpoint_begin", map[string]any{"checkpoint_seq": seq, "step": step})

	files, total, err := scan(c.Dir, c.MaxBytes)
	if err != nil {
		c.emit("checkpoint_failed", map[string]any{"checkpoint_seq": seq, "step": step, "error": err.Error()})
		return 0, err
	}
	m := &Manifest{
		Version: FormatVersion, CheckpointID: newID(seq), JobID: c.JobID, Attempt: c.Attempt, Seq: seq, Step: step,
		Meta: rawMeta, CreatedAt: now().UTC(), TotalSize: total, Files: make([]File, 0, len(files)),
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		fh, err := os.Open(f.abs)
		if err != nil {
			c.emit("checkpoint_failed", map[string]any{"checkpoint_seq": seq, "step": step, "error": err.Error()})
			return 0, fmt.Errorf("checkpoint: %w", err)
		}
		d, n, err := c.Store.Put(fh)
		fh.Close()
		if err != nil {
			c.emit("checkpoint_failed", map[string]any{"checkpoint_seq": seq, "step": step, "error": err.Error()})
			return 0, fmt.Errorf("checkpoint: storing %s: %w", f.rel, err)
		}
		m.Files = append(m.Files, File{Path: f.rel, Digest: d, Size: n})
	}
	// The size was measured before copying; recompute from what was really stored.
	m.TotalSize = 0
	for _, f := range m.Files {
		m.TotalSize += uint64(f.Size)
	}
	doc, err := m.Marshal()
	if err != nil {
		return 0, err
	}
	md, mn, err := c.Store.Put(bytes.NewReader(doc))
	if err != nil {
		return 0, fmt.Errorf("checkpoint: storing the manifest: %w", err)
	}
	if err := os.MkdirAll(c.ManifestDir, 0o755); err != nil {
		return 0, fmt.Errorf("checkpoint: %w", err)
	}
	if err := writeAtomic(filepath.Join(c.ManifestDir, manifestName(seq)), doc); err != nil {
		c.emit("checkpoint_failed", map[string]any{"checkpoint_seq": seq, "step": step, "error": err.Error()})
		return 0, fmt.Errorf("checkpoint: recording the manifest: %w", err)
	}
	c.seq = seq
	ref := &pb.BlobRef{Digest: md, Size: uint64(mn)}
	c.emit("checkpoint_commit", map[string]any{
		"checkpoint_seq": seq, "step": step, "checkpoint_id": m.CheckpointID, "bytes": m.TotalSize, "files": len(m.Files),
		"seconds": time.Since(start).Seconds(), "manifest": md,
	})
	if c.OnCommit != nil {
		c.OnCommit(m, ref)
	}
	if c.Keep > 0 {
		Prune(c.ManifestDir, c.Store, c.Keep, c.ExclusiveStore)
	}
	return seq, nil
}

func manifestName(seq uint64) string { return fmt.Sprintf("%012d.json", seq) }

func newID(seq uint64) string {
	var b [4]byte
	rand.Read(b[:])
	return fmt.Sprintf("ck%d-%x", seq, b)
}

// writeAtomic writes path via a temporary file, fsync, rename and directory fsync.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	fail := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// List returns the manifests recorded in dir, oldest first, skipping unreadable or invalid files
// (a torn write can only ever be a temporary file, but be tolerant).
func List(dir string) ([]*Manifest, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Manifest
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		m, err := Parse(b)
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// Latest is the newest manifest in dir whose blobs are all present in store (nil store: do not
// check), or ErrNoManifest.
func Latest(dir string, store blobs.Store) (*Manifest, error) {
	ms, err := List(dir)
	if err != nil {
		return nil, err
	}
	for i := len(ms) - 1; i >= 0; i-- {
		if store == nil || complete(store, ms[i]) {
			return ms[i], nil
		}
	}
	return nil, ErrNoManifest
}

func complete(store blobs.Store, m *Manifest) bool {
	for _, f := range m.Files {
		if !store.Has(f.Digest) {
			return false
		}
	}
	return true
}

// ManifestBlob returns the manifest's own blob reference by re-hashing its document.
func ManifestBlob(m *Manifest) (*pb.BlobRef, error) {
	doc, err := m.Marshal()
	if err != nil {
		return nil, err
	}
	return &pb.BlobRef{Digest: blobs.DigestBytes(doc), Size: uint64(len(doc))}, nil
}

// Prune keeps the newest `keep` manifests in dir and deletes the rest. With removeBlobs it also
// removes from store the blobs only the deleted ones referenced (only for a store that holds
// nothing but these checkpoints).
func Prune(dir string, store blobs.Store, keep int, removeBlobs bool) {
	ms, err := List(dir)
	if err != nil || keep <= 0 || len(ms) <= keep {
		return
	}
	drop, kept := ms[:len(ms)-keep], ms[len(ms)-keep:]
	live := map[string]bool{}
	for _, m := range kept {
		for _, f := range m.Files {
			live[f.Digest] = true
		}
		if mb, err := ManifestBlob(m); err == nil {
			live[mb.Digest] = true
		}
	}
	for _, m := range drop {
		os.Remove(filepath.Join(dir, manifestName(m.Seq)))
		if !removeBlobs {
			continue
		}
		for _, f := range m.Files {
			if !live[f.Digest] {
				store.Remove(f.Digest)
				live[f.Digest] = true // removed once
			}
		}
		if mb, err := ManifestBlob(m); err == nil && !live[mb.Digest] {
			store.Remove(mb.Digest)
		}
	}
}

// Seq parses the sequence out of a manifest file name (for tools).
func Seq(name string) (uint64, bool) {
	n, err := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 64)
	return n, err == nil
}
