package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	in, out, tmp string
	jobJSON      []byte
	nodeJSON     []byte
	created      []string // paths removed by Close
	closeOnce    sync.Once
	closeErr     error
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
		if !blobs.ValidDigest(in.Digest) {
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
	if len(s.Inputs) > 0 && s.Store == nil {
		return nil, errors.New("vfs: Store is required when Inputs is non-empty")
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
	l := &Layout{}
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
		if err = s.Store.Link(in.Digest, dst); err != nil {
			return nil, fmt.Errorf("vfs: staging input %q: %w", in.Path, err)
		}
	}
	return l, nil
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
	return fc.
		WithReadOnlyDirMount(l.in, "/in").
		WithDirMount(l.out, "/out").
		WithDirMount(l.tmp, "/tmp").
		WithFSMount(fstest.MapFS{"spec.json": {Data: l.jobJSON, Mode: 0o444}}, "/job").
		WithFSMount(fstest.MapFS{"info.json": {Data: l.nodeJSON, Mode: 0o444}}, "/node")
}

// OutDir is the host path of /out.
func (l *Layout) OutDir() string { return l.out }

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
