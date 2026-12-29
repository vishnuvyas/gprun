//go:build !darwin && !linux

package node

import "runtime"

func hostCores() int      { return runtime.NumCPU() }
func totalMemory() uint64 { return 0 }
func availMemory() uint64 { return 0 }
func load1() float64      { return 0 }
