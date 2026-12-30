package client

import (
	"fmt"
	"time"

	"gpurun/internal/gpu"
	"gpurun/internal/node"
	"gpurun/internal/pb"
)

const defaultHealthEvery = 10 * time.Second

// startHealth takes a first host sample at once (so the first Status carries one) and then one every
// Config.HealthInterval until the worker closes. The sample travels in Status.health; the server
// derives ok/warn/critical from it (internal/health).
func (w *worker) startHealth() {
	devs := append([]gpu.Device(nil), w.gpuDevs...) // closeGPUs nils the field at shutdown
	hs := node.NewHealthSampler(w.workDir, func() (pb.GpuDeviceState, string) { return gpuState(devs) })
	w.health.Store(hs.Sample())
	every := w.cfg.HealthInterval
	if every <= 0 {
		every = defaultHealthEvery
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-w.bg.Done():
				return
			case <-t.C:
				w.health.Store(hs.Sample())
			}
		}
	}()
}

// gpuState summarises the GPU devices: unknown without any, failed when one reports a sticky failure
// (gpu.FailureReporter; the wgpu backend fails a device that lost submitted work), else ok.
func gpuState(devs []gpu.Device) (pb.GpuDeviceState, string) {
	if len(devs) == 0 {
		return pb.GpuDeviceState_GPU_DEVICE_UNKNOWN, ""
	}
	for i, d := range devs {
		if fr, ok := d.(gpu.FailureReporter); ok {
			if failed, why := fr.Failed(); failed {
				return pb.GpuDeviceState_GPU_DEVICE_FAILED, fmt.Sprintf("GPU slot %d: %s", i, why)
			}
		}
	}
	return pb.GpuDeviceState_GPU_DEVICE_OK, ""
}
