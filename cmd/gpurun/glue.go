package main

import "gpurun/internal/gpu"

// newDevice creates the GPU device (a variable so tests can substitute the fake).
var newDevice = func() (gpu.Device, error) { return gpu.NewWGPU() }
