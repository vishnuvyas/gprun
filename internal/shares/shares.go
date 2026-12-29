// Package shares resolves and verifies input files that live on a shared file share (NFS, SMB, ...)
// mounted on both the submitter side and the worker (DIST.md §9).
//
// A share has a LOGICAL name ("lab-nfs"); each machine maps names to its own mount points
// (`gpurun client --share lab-nfs=/mnt/lab`). Only names ever cross the wire. Resolution is strict:
// the relative path passes vfs.ValidatePath, symlinks are resolved and the result must still be
// inside the share root, and only regular files are accepted. The worker never writes to a share.
package shares

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gpurun/internal/vfs"
)

// NameRE is the grammar of a logical share name.
var NameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidName checks a logical share name.
func ValidName(n string) error {
	if !NameRE.MatchString(n) {
		return fmt.Errorf("invalid share name %q (want [A-Za-z0-9][A-Za-z0-9._-]{0,63})", n)
	}
	return nil
}

// ErrEscape is wrapped by Resolve when a path (or a symlink in it) leaves the share root.
var ErrEscape = errors.New("shares: path escapes the share root")

// ErrUnknownRoot is wrapped by Resolve for a root this Set does not have.
var ErrUnknownRoot = errors.New("shares: unknown share")

// Set maps logical share names to local directories.
type Set struct {
	roots map[string]string // name -> symlink-resolved absolute directory
}

// ParseFlag splits "NAME=/local/path".
func ParseFlag(v string) (name, path string, err error) {
	name, path, ok := strings.Cut(v, "=")
	if !ok || name == "" || path == "" {
		return "", "", fmt.Errorf("%q: want NAME=/local/path", v)
	}
	if err := ValidName(name); err != nil {
		return "", "", err
	}
	return name, path, nil
}

// New builds a Set from name -> directory. Every directory must exist.
func New(m map[string]string) (*Set, error) {
	s := &Set{roots: map[string]string{}}
	for name, p := range m {
		if err := ValidName(name); err != nil {
			return nil, err
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("share %s: %w", name, err)
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("share %s: %w", name, err)
		}
		st, err := os.Stat(real)
		if err != nil {
			return nil, fmt.Errorf("share %s: %w", name, err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("share %s: %s is not a directory", name, p)
		}
		s.roots[name] = real
	}
	return s, nil
}

// Has reports whether the share is configured.
func (s *Set) Has(name string) bool {
	if s == nil {
		return false
	}
	_, ok := s.roots[name]
	return ok
}

// Names returns the configured share names, sorted.
func (s *Set) Names() []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, len(s.roots))
	for n := range s.roots {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Resolved is a file found on a share.
type Resolved struct {
	Root string      // logical name
	Rel  string      // validated relative path (slash-separated)
	Abs  string      // symlink-free absolute host path, inside the root
	Info fs.FileInfo // of Abs (regular file)
}

// Resolve maps (root, rel) to a regular file inside the share. It rejects an unknown root, an
// invalid relative path (absolute, "..", NUL, backslash, ...), symlinks whose target leaves the
// root, and anything that is not a regular file.
func (s *Set) Resolve(root, rel string) (*Resolved, error) {
	base, ok := s.roots[root]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownRoot, root)
	}
	if err := vfs.ValidatePath(rel); err != nil {
		return nil, fmt.Errorf("shared path %q: %w", rel, err)
	}
	joined := filepath.Join(base, filepath.FromSlash(rel))
	real, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return nil, fmt.Errorf("share %s: %s: %w", root, rel, unwrapPathErr(err))
	}
	if !within(base, real) {
		return nil, fmt.Errorf("%w: %s:%s", ErrEscape, root, rel)
	}
	st, err := os.Stat(real)
	if err != nil {
		return nil, fmt.Errorf("share %s: %s: %w", root, rel, unwrapPathErr(err))
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("share %s: %s is not a regular file (%s)", root, rel, st.Mode().Type())
	}
	return &Resolved{Root: root, Rel: rel, Abs: real, Info: st}, nil
}

// unwrapPathErr drops the host path from an *fs.PathError so messages that travel to the server
// (job errors, events) do not leak local mount points.
func unwrapPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func within(base, p string) bool {
	if p == base {
		return true
	}
	if !strings.HasSuffix(base, string(filepath.Separator)) {
		base += string(filepath.Separator)
	}
	return strings.HasPrefix(p, base)
}
