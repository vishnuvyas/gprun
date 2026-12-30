//go:build unix

package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"gpurun/internal/ctl"
)

// watchSignals maps SIGUSR1 to a checkpoint request and SIGUSR2 to pause/resume (toggle) for a
// local run. The returned function stops listening.
func watchSignals(ctx context.Context, ctrl *ctl.Control, stderr io.Writer) func() {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGUSR1, syscall.SIGUSR2)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case s := <-ch:
				if s == syscall.SIGUSR1 {
					applyCommand(ctrl, "checkpoint", stderr)
				} else {
					applyCommand(ctrl, "toggle", stderr)
				}
			}
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}
