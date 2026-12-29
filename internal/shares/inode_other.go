//go:build !unix

package shares

import "io/fs"

func inodeOf(fs.FileInfo) uint64 { return 0 }
