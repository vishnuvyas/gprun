//go:build !darwin && !linux

package node

import "gpurun/internal/pb"

// osSample: no portable source on this platform; everything stays "unknown".
func osSample(h *pb.Health) {}

func processRSS() uint64 { return goHeapRSS() }
