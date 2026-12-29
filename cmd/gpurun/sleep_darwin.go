//go:build darwin

package main

import (
	"os"
	"os/exec"
	"strconv"
)

// preventSleep stops macOS from idle-sleeping while this process runs, by starting
// `caffeinate -i -m -s -w <pid>` (-w: it exits by itself when gpurun exits, even on SIGKILL).
// Hours-long jobs would otherwise be suspended when the Mac idles. It cannot stop a forced
// sleep such as closing the lid of a laptop that is not in clamshell mode.
func preventSleep() (stop func(), ok bool) {
	path, err := exec.LookPath("caffeinate")
	if err != nil {
		return func() {}, false
	}
	cmd := exec.Command(path, "-i", "-m", "-s", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return func() {}, false
	}
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}, true
}
