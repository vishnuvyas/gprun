package pkg

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// MaxTotalSize is the maximum total size of file contents in a package.
const MaxTotalSize = 2 << 30

// Package is a fully loaded package.
type Package struct {
	Manifest *Manifest
	Wasm     []byte
	FS       fs.FS    // read-only, rooted at the tar root
	Files    []string // sorted regular file paths (includes manifest.json and entry)
}

// Read loads a .tar package fully into memory.
func Read(p string) (*Package, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadFrom(f)
}

// ReadFrom loads a tar stream as a package.
func ReadFrom(r io.Reader) (*Package, error) {
	tr := tar.NewReader(r)
	files := map[string][]byte{}
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading tar: %w", err)
		}
		name := h.Name
		if strings.HasPrefix(name, "/") {
			return nil, fmt.Errorf("tar entry %q: absolute path not allowed", h.Name)
		}
		if strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
			return nil, fmt.Errorf("tar entry %q: invalid characters in path", h.Name)
		}
		isDir := h.Typeflag == tar.TypeDir
		clean := path.Clean(strings.TrimSuffix(name, "/"))
		if clean == "." && isDir {
			continue
		}
		for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
			if seg == ".." {
				return nil, fmt.Errorf("tar entry %q: path traversal not allowed", h.Name)
			}
		}
		if !validName(clean) {
			return nil, fmt.Errorf("tar entry %q: invalid path", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
		case tar.TypeSymlink, tar.TypeLink:
			return nil, fmt.Errorf("tar entry %q: links not allowed", h.Name)
		default:
			return nil, fmt.Errorf("tar entry %q: non-regular file (type %q) not allowed", h.Name, h.Typeflag)
		}
		if h.Size < 0 || h.Size > MaxTotalSize-total {
			return nil, fmt.Errorf("package exceeds %d bytes", int64(MaxTotalSize))
		}
		total += h.Size
		if _, dup := files[clean]; dup {
			return nil, fmt.Errorf("tar entry %q: duplicate", h.Name)
		}
		data := make([]byte, h.Size)
		if _, err := io.ReadFull(tr, data); err != nil {
			return nil, fmt.Errorf("reading %q: %w", h.Name, err)
		}
		files[clean] = data
	}
	// A file may not also be used as a directory.
	for p := range files {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if _, bad := files[d]; bad {
				return nil, fmt.Errorf("tar entry %q conflicts with file %q", p, d)
			}
		}
	}
	mb, ok := files[ManifestName]
	if !ok {
		return nil, errors.New("package has no manifest.json")
	}
	m, err := ParseManifest(mb)
	if err != nil {
		return nil, err
	}
	wasm, ok := files[m.Entry]
	if !ok {
		return nil, fmt.Errorf("entry %q not found in package", m.Entry)
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	return &Package{Manifest: m, Wasm: wasm, FS: newMemFS(files), Files: names}, nil
}

// Pack validates dir (manifest.json + entry) and writes a deterministic tar to out.
func Pack(dir, out string) error {
	mb, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		return fmt.Errorf("reading manifest: %w", err)
	}
	m, err := ParseManifest(mb)
	if err != nil {
		return err
	}
	st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(m.Entry)))
	if err != nil {
		return fmt.Errorf("entry %q: %w", m.Entry, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("entry %q is not a regular file", m.Entry)
	}

	var rels []string
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file (symlinks and special files are not allowed)", rel)
		}
		// Don't pack the output into itself.
		if oi, e := os.Stat(out); e == nil {
			if si, e2 := d.Info(); e2 == nil && os.SameFile(oi, si) {
				return nil
			}
		}
		rels = append(rels, rel)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(rels)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	var total int64
	for _, rel := range rels {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		total += int64(len(data))
		if total > MaxTotalSize {
			return fmt.Errorf("package exceeds %d bytes", int64(MaxTotalSize))
		}
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     rel,
			Mode:     0o644,
			Size:     int64(len(data)),
			Format:   tar.FormatPAX,
		}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return os.WriteFile(out, buf.Bytes(), 0o644)
}
