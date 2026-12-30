package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/tetratelabs/wazero"

	"gpurun/internal/blobs"
)

// ErrOutput is returned (wrapped) by Collect for invalid or oversize results.
var ErrOutput = errors.New("vfs: invalid output")

// DefaultMaxFiles is the file-count limit used when CollectLimits.MaxFiles is 0.
const DefaultMaxFiles = 100000

// Layout is a prepared guest filesystem.
type Layout struct {
	in, out, tmp, ckpt string
	jobJSON            []byte
	nodeJSON           []byte
	created            []string // paths removed by Close
	closeOnce          sync.Once
	closeErr           error
	// Staged describes how each remote-mode input was placed (same order as Spec.Inputs).
	Staged []StagedInput
	lazy   map[string]LazyFile
	mod    time.Time
}

// ValidatePath checks an input path: relative, slash-separated, no empty/"."/".." elements,
// no NUL, no backslash, valid UTF-8.
func ValidatePath(p string) error {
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

func render(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Prepare validates s, creates the directories and stages the inputs.
func Prepare(s Spec) (ret *Layout, err error) {
	if s.Dir == "" {
		return nil, errors.New("vfs: Spec.Dir is required")
	}
	local := s.LocalIn != "" || s.LocalOut != ""
	if local && len(s.Inputs) > 0 {
		return nil, errors.New("vfs: Inputs must be empty in local mode")
	}
	seen := map[string]bool{}
	dirs := map[string]bool{}
	names := make([]string, 0, len(s.Inputs))
	for _, in := range s.Inputs {
		if err := ValidatePath(in.Path); err != nil {
			return nil, fmt.Errorf("vfs: input %q: %w", in.Path, err)
		}
		if in.Lazy != nil {
			if in.Source != "" {
				return nil, fmt.Errorf("vfs: input %q: lazy and source are exclusive", in.Path)
			}
		} else if in.Source != "" {
			if !filepath.IsAbs(in.Source) {
				return nil, fmt.Errorf("vfs: input %q: source must be an absolute path", in.Path)
			}
		} else if !blobs.ValidDigest(in.Digest) {
			return nil, fmt.Errorf("vfs: input %q: %w", in.Path, blobs.ErrBadDigest)
		}
		if seen[in.Path] {
			return nil, fmt.Errorf("vfs: duplicate input path %q", in.Path)
		}
		seen[in.Path] = true
		names = append(names, in.Path)
		parts := strings.Split(in.Path, "/")
		for i := 1; i < len(parts); i++ {
			dirs[strings.Join(parts[:i], "/")] = true
		}
	}
	for _, n := range names {
		if dirs[n] {
			return nil, fmt.Errorf("vfs: input %q is both a file and a directory", n)
		}
	}
	for _, in := range s.Inputs {
		if in.Source == "" && in.Lazy == nil && s.Store == nil {
			return nil, errors.New("vfs: Store is required for blob inputs")
		}
	}
	if local && s.LocalIn != "" {
		names = listInputFiles(s.LocalIn) // local mode: /job/spec.json lists what is really in /in
	}
	sort.Strings(names)

	job := s.Job
	job.Inputs = names
	if job.Inputs == nil {
		job.Inputs = []string{}
	}
	if job.Args == nil {
		job.Args = []string{}
	}
	if job.Params == nil {
		job.Params = map[string]string{}
	}
	if job.Labels == nil {
		job.Labels = map[string]string{}
	}
	node := s.Node
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	l := &Layout{mod: time.Now()}
	if l.jobJSON, err = render(job); err != nil {
		return nil, err
	}
	if l.nodeJSON, err = render(node); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			l.Close()
			ret = nil
		}
	}()

	if err = os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("vfs: %w", err)
	}
	mk := func(p string) error {
		if err := os.Mkdir(p, 0o755); err != nil {
			return err
		}
		l.created = append(l.created, p)
		return nil
	}
	l.tmp = filepath.Join(s.Dir, "tmp")
	if err = mk(l.tmp); err != nil {
		return
	}
	l.ckpt = filepath.Join(s.Dir, "ckpt")
	if err = mk(l.ckpt); err != nil {
		return
	}
	if err = populateCkpt(l.ckpt, s.CkptFiles, s.CkptStore); err != nil {
		return nil, err
	}
	if local {
		if s.LocalIn != "" {
			if l.in, err = absDir(s.LocalIn); err != nil {
				return
			}
		} else {
			l.in = filepath.Join(s.Dir, "in")
			if err = mk(l.in); err != nil {
				return
			}
		}
		if s.LocalOut != "" {
			if err = os.MkdirAll(s.LocalOut, 0o755); err != nil {
				return nil, fmt.Errorf("vfs: %w", err)
			}
			if l.out, err = absDir(s.LocalOut); err != nil {
				return
			}
		} else {
			l.out = filepath.Join(s.Dir, "out")
			if err = mk(l.out); err != nil {
				return
			}
		}
		return l, nil
	}
	l.in = filepath.Join(s.Dir, "in")
	l.out = filepath.Join(s.Dir, "out")
	if err = mk(l.in); err != nil {
		return
	}
	if err = mk(l.out); err != nil {
		return
	}
	for _, in := range s.Inputs {
		dst := filepath.Join(l.in, filepath.FromSlash(in.Path))
		if err = os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, fmt.Errorf("vfs: %w", err)
		}
		if in.Lazy != nil {
			// An empty read-only placeholder keeps the directory tree real; FS overlays the content.
			f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
			if err != nil {
				return nil, fmt.Errorf("vfs: staging lazy input %q: %w", in.Path, err)
			}
			f.Close()
			if l.lazy == nil {
				l.lazy = map[string]LazyFile{}
			}
			l.lazy[in.Path] = in.Lazy
			l.Staged = append(l.Staged, StagedInput{Path: in.Path, Mode: "lazy"})
			continue
		}
		if in.Source != "" {
			st, serr := stageSource(in.Source, dst)
			if serr != nil {
				err = fmt.Errorf("vfs: staging input %q: %w", in.Path, serr)
				return nil, err
			}
			st.Path = in.Path
			l.Staged = append(l.Staged, st)
			continue
		}
		if err = s.Store.Link(in.Digest, dst); err != nil {
			return nil, fmt.Errorf("vfs: staging input %q: %w", in.Path, err)
		}
		l.Staged = append(l.Staged, StagedInput{Path: in.Path, Mode: "link"})
	}
	return l, nil
}

// stageSource exposes the host file src at dst without writing to src: a symlink, else a copy.
func stageSource(src, dst string) (StagedInput, error) {
	if err := os.Symlink(src, dst); err == nil {
		return StagedInput{Mode: "symlink"}, nil
	}
	n, err := copyReadOnly(src, dst)
	if err != nil {
		return StagedInput{}, err
	}
	return StagedInput{Mode: "copy", Bytes: n}, nil
}

func copyReadOnly(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
	}
	return n, err
}

func absDir(p string) (string, error) {
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(a)
	if err != nil {
		return "", fmt.Errorf("vfs: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("vfs: %s is not a directory", p)
	}
	return a, nil
}

// FS adds the guest mounts to fc. Matches runner.Config.FS.
func (l *Layout) FS(fc wazero.FSConfig) wazero.FSConfig {
	// /in is an fs.FS-backed mount, which is read-only by construction. (wazero's
	// WithReadOnlyDirMount rejects O_WRONLY/O_RDWR but still lets a guest open with
	// O_RDONLY|O_TRUNC and fchmod; with hardlinked cache blobs or symlinked share files that
	// would modify the underlying file.)
	return fc.
		WithFSMount(l.inFS(), "/in").
		WithDirMount(l.out, "/out").
		WithDirMount(l.tmp, "/tmp").
		WithDirMount(l.ckpt, "/ckpt").
		WithFSMount(fstest.MapFS{"spec.json": {Data: l.jobJSON, Mode: 0o444}}, "/job").
		WithFSMount(fstest.MapFS{"info.json": {Data: l.nodeJSON, Mode: 0o444}}, "/node")
}

func (l *Layout) inFS() fs.FS {
	base := os.DirFS(l.in)
	if len(l.lazy) == 0 {
		return base
	}
	return &inFS{base: base, lazy: l.lazy, mod: l.mod}
}

// OutDir is the host path of /out.
func (l *Layout) OutDir() string { return l.out }

// CkptDir is the host path of /ckpt.
func (l *Layout) CkptDir() string { return l.ckpt }

// populateCkpt copies the files of the checkpoint being resumed into dir. Real copies: the guest
// is free to modify them, and the blobs in the store must stay intact.
func populateCkpt(dir string, files []CkptFile, store blobs.Store) error {
	if len(files) == 0 {
		return nil
	}
	if store == nil {
		return errors.New("vfs: CkptStore is required to restore /ckpt")
	}
	seen := map[string]bool{}
	for _, f := range files {
		if err := ValidatePath(f.Path); err != nil {
			return fmt.Errorf("vfs: checkpoint file %q: %w", f.Path, err)
		}
		if seen[f.Path] {
			return fmt.Errorf("vfs: duplicate checkpoint file %q", f.Path)
		}
		seen[f.Path] = true
		dst := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("vfs: restoring /ckpt: %w", err)
		}
		r, err := store.Open(f.Digest)
		if err != nil {
			return fmt.Errorf("vfs: restoring /ckpt/%s: %w", f.Path, err)
		}
		w, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			r.Close()
			return fmt.Errorf("vfs: restoring /ckpt/%s: %w", f.Path, err)
		}
		_, err = io.Copy(w, r)
		r.Close()
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("vfs: restoring /ckpt/%s: %w", f.Path, err)
		}
	}
	return nil
}

// Collect walks /out and returns its regular files, sorted by path.
func (l *Layout) Collect(lim CollectLimits) ([]Output, error) {
	maxFiles := lim.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFiles
	}
	var outs []Output
	var total uint64
	var walk func(abs, rel string) error
	walk = func(abs, rel string) error {
		ents, err := os.ReadDir(abs) // sorted by filename
		if err != nil {
			return err
		}
		for _, e := range ents {
			name := e.Name()
			p := name
			if rel != "" {
				p = rel + "/" + name
			}
			if !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\\") {
				return fmt.Errorf("%w: invalid file name %q", ErrOutput, p)
			}
			a := filepath.Join(abs, name)
			t := e.Type()
			switch {
			case t.IsDir():
				if err := walk(a, p); err != nil {
					return err
				}
			case t.IsRegular():
				if len(outs) >= maxFiles {
					return fmt.Errorf("%w: more than %d files", ErrOutput, maxFiles)
				}
				st, err := os.Lstat(a)
				if err != nil {
					return err
				}
				total += uint64(st.Size())
				if lim.MaxBytes > 0 && total > lim.MaxBytes {
					return fmt.Errorf("%w: output exceeds %d bytes", ErrOutput, lim.MaxBytes)
				}
				d, n, err := blobs.HashFile(a)
				if err != nil {
					return err
				}
				outs = append(outs, Output{Path: p, Size: n, Digest: d, Abs: a})
			case t&fs.ModeSymlink != 0:
				return fmt.Errorf("%w: %q is a symlink", ErrOutput, p)
			default:
				return fmt.Errorf("%w: %q is not a regular file (%s)", ErrOutput, p, t)
			}
		}
		return nil
	}
	if err := walk(l.out, ""); err != nil {
		return nil, err
	}
	sort.Slice(outs, func(i, j int) bool { return outs[i].Path < outs[j].Path })
	return outs, nil
}

func dirSize(root string) uint64 {
	var n uint64
	filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			n += uint64(info.Size())
		}
		return nil
	})
	return n
}

// WatchOutput polls the total size of /out every `every` and calls onExceed(size) once when it
// exceeds maxBytes, then returns. It also returns when ctx is done. maxBytes == 0 disables it
// (returns immediately).
func (l *Layout) WatchOutput(ctx context.Context, maxBytes uint64, every time.Duration, onExceed func(size uint64)) {
	if maxBytes == 0 {
		return
	}
	if every <= 0 {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if sz := dirSize(l.out); sz > maxBytes {
				if onExceed != nil {
					onExceed(sz)
				}
				return
			}
		}
	}
}

// Close removes everything Prepare created under Dir. Idempotent. Never touches LocalIn/LocalOut.
func (l *Layout) Close() error {
	l.closeOnce.Do(func() {
		for _, p := range l.created {
			// make read-only staged files removable
			filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					os.Chmod(q, 0o755)
				}
				return nil
			})
			if err := os.RemoveAll(p); err != nil && l.closeErr == nil {
				l.closeErr = err
			}
		}
	})
	return l.closeErr
}

// listInputFiles returns the regular files under dir as slash-separated relative paths
// (symlinks and special files are skipped; capped at DefaultMaxFiles).
func listInputFiles(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || len(out) >= DefaultMaxFiles {
			return nil
		}
		if d.Type().IsRegular() {
			if rel, err := filepath.Rel(dir, p); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return out
}
