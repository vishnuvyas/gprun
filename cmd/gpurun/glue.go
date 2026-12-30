package main

import "gpurun/internal/gpu"

// newDevice creates the GPU device (a variable so tests can substitute the fake).
var newDevice = func() (gpu.Device, error) { return gpu.NewWGPU() }

// gpuProvider enumerates the worker's GPU adapters and opens one device per GPU slot (a variable
// so tests can substitute gpu.FakeProvider).
var gpuProvider gpu.Provider = gpu.WGPUProvider{}
