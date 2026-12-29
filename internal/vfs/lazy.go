package vfs

import (
	"errors"
	"io"
	"io/fs"
	"path"
	"sync"
	"time"
)

// LazyFile is the content of a lazily loaded input: a fixed-size, read-only byte source whose
// ReadAt may block while the bytes are fetched. ReadAt follows io.ReaderAt (a short read reports
// io.EOF at the end); any other error reaches the guest as an I/O error.
type LazyFile interface {
	io.ReaderAt
	Size() int64
}

// inFS is the guest's /in: the staged directory (os.DirFS) with the lazy inputs overlaid. Each lazy
// input has an empty placeholder in the directory (so listings and directory structure are those of
// the real tree); Open/Stat/ReadDir replace it with a regular, read-only file of the true size.
// Like os.DirFS, an fs.FS mount is read-only by construction.
type inFS struct {
	base fs.FS
	lazy map[string]LazyFile // slash path under /in
	mod  time.Time
}

var (
	_ fs.StatFS    = (*inFS)(nil)
	_ fs.ReadDirFS = (*inFS)(nil)
)

type lazyInfo struct {
	name string
	size int64
	mod  time.Time
}

func (i lazyInfo) Name() string       { return i.name }
func (i lazyInfo) Size() int64        { return i.size }
func (i lazyInfo) Mode() fs.FileMode  { return 0o444 }
func (i lazyInfo) ModTime() time.Time { return i.mod }
func (i lazyInfo) IsDir() bool        { return false }
func (i lazyInfo) Sys() any           { return nil }

func (f *inFS) info(name string, lf LazyFile) fs.FileInfo {
	return lazyInfo{name: path.Base(name), size: lf.Size(), mod: f.mod}
}

type lazyDirEntry struct{ fs.FileInfo }

func (e lazyDirEntry) Type() fs.FileMode          { return 0 }
func (e lazyDirEntry) Info() (fs.FileInfo, error) { return e.FileInfo, nil }

func (f *inFS) fixEntries(dir string, ents []fs.DirEntry) []fs.DirEntry {
	for i, e := range ents {
		if lf, ok := f.lazy[path.Join(dir, e.Name())]; ok && !e.IsDir() {
			ents[i] = lazyDirEntry{f.info(e.Name(), lf)}
		}
	}
	return ents
}

func (f *inFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if lf, ok := f.lazy[name]; ok {
		return &lazyReadFile{lf: lf, info: f.info(name, lf)}, nil
	}
	file, err := f.base.Open(name)
	if err != nil {
		return nil, err
	}
	if st, err := file.Stat(); err == nil && st.IsDir() {
		if rd, ok := file.(fs.ReadDirFile); ok {
			return &lazyDir{ReadDirFile: rd, fsys: f, name: name}, nil
		}
	}
	return file, nil
}

func (f *inFS) Stat(name string) (fs.FileInfo, error) {
	if lf, ok := f.lazy[name]; ok {
		return f.info(name, lf), nil
	}
	return fs.Stat(f.base, name)
}

func (f *inFS) ReadDir(name string) ([]fs.DirEntry, error) {
	ents, err := fs.ReadDir(f.base, name)
	if err != nil {
		return nil, err
	}
	return f.fixEntries(name, ents), nil
}

// lazyDir is a directory handle whose entries report the true sizes of lazy files.
type lazyDir struct {
	fs.ReadDirFile
	fsys *inFS
	name string
}

func (d *lazyDir) ReadDir(n int) ([]fs.DirEntry, error) {
	ents, err := d.ReadDirFile.ReadDir(n)
	return d.fsys.fixEntries(d.name, ents), err
}

// lazyReadFile is an open lazy input. It implements io.Reader, io.Seeker and io.ReaderAt (wazero
// uses ReadAt for pread and Read/Seek for read/lseek) and nothing that writes.
type lazyReadFile struct {
	lf   LazyFile
	info fs.FileInfo

	mu     sync.Mutex
	pos    int64
	closed bool
}

func (f *lazyReadFile) Stat() (fs.FileInfo, error) { return f.info, nil }

func (f *lazyReadFile) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *lazyReadFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, fs.ErrClosed
	}
	pos := f.pos
	f.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	n, err := f.lf.ReadAt(p, pos) // may block: not under the lock
	if err == io.EOF && n > 0 {
		err = nil
	}
	f.mu.Lock()
	f.pos = pos + int64(n)
	f.mu.Unlock()
	return n, err
}

func (f *lazyReadFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return 0, fs.ErrClosed
	}
	if off < 0 {
		return 0, &fs.PathError{Op: "readat", Path: f.info.Name(), Err: fs.ErrInvalid}
	}
	return f.lf.ReadAt(p, off)
}

func (f *lazyReadFile) Seek(off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, fs.ErrClosed
	}
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.pos
	case io.SeekEnd:
		base = f.lf.Size()
	default:
		return 0, errors.New("vfs: invalid whence")
	}
	if base+off < 0 {
		return 0, &fs.PathError{Op: "seek", Path: f.info.Name(), Err: fs.ErrInvalid}
	}
	f.pos = base + off
	return f.pos, nil
}
