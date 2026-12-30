//go:build !unix

package main

import (
	"context"
	"io"

	"gpurun/internal/ctl"
)

// watchSignals is a no-op where SIGUSR1/SIGUSR2 do not exist; use --control-file.
func watchSignals(context.Context, *ctl.Control, io.Writer) func() { return func() {} }
