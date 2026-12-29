package submit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gpurun/internal/pb"
)

// ValidateOutputs checks every OutputFile of a job before anything is written: valid paths,
// valid digests, no duplicates, no path that is both a file and a directory.
func ValidateOutputs(outs []*pb.OutputFile) error {
	files := map[string]bool{}
	dirs := map[string]bool{}
	for _, o := range outs {
		p := o.GetPath()
		if err := ValidRelPath(p); err != nil {
			return fmt.Errorf("unsafe output path %q: %w", p, err)
		}
		if !validDigest(o.GetBlob().GetDigest()) {
			return fmt.Errorf("output %q: malformed digest %q", p, o.GetBlob().GetDigest())
		}
		if files[p] {
			return fmt.Errorf("duplicate output path %q", p)
		}
		files[p] = true
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			dirs[strings.Join(parts[:i], "/")] = true
		}
	}
	for p := range files {
		if dirs[p] {
			return fmt.Errorf("output %q is both a file and a directory", p)
		}
	}
	return nil
}

// FetchOutputs downloads every output of info into dir (created if needed), verifying digests.
// All paths are validated first; nothing is ever written outside dir, and existing symlinks
// inside dir are never followed.
func (c *Client) FetchOutputs(ctx context.Context, info *pb.JobInfo, dir string) error {
	outs := info.GetOutputs()
	if err := ValidateOutputs(outs); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, o := range outs {
		if err := c.fetchOne(ctx, root, o); err != nil {
			return fmt.Errorf("fetching %s: %w", o.GetPath(), err)
		}
	}
	return nil
}

func (c *Client) fetchOne(ctx context.Context, root string, o *pb.OutputFile) error {
	parts := strings.Split(o.GetPath(), "/")
	cur := root
	for _, el := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, el)
		if err := mkdirNoSymlink(cur); err != nil {
			return err
		}
	}
	target := filepath.Join(cur, parts[len(parts)-1])
	if st, err := os.Lstat(target); err == nil && st.IsDir() {
		return fmt.Errorf("%s exists and is a directory", target)
	}
	f, err := os.CreateTemp(cur, ".gpurun-dl-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	dlErr := c.Download(ctx, o.GetBlob(), f)
	if cerr := f.Close(); dlErr == nil {
		dlErr = cerr
	}
	if dlErr != nil {
		return dlErr
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	// rename replaces a pre-existing file or symlink at target itself, never what it points to
	return os.Rename(tmp, target)
}

// mkdirNoSymlink creates dir if missing and refuses a symlink or non-directory in its place.
func mkdirNoSymlink(dir string) error {
	st, err := os.Lstat(dir)
	switch {
	case err == nil:
		if !st.IsDir() { // includes symlinks (Lstat does not follow)
			return fmt.Errorf("%s exists and is not a plain directory", dir)
		}
		return nil
	case errors.Is(err, os.ErrNotExist):
		return os.Mkdir(dir, 0o755)
	default:
		return err
	}
}
