//go:build cgo

package gpu

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cogentcore/webgpu/wgpu"
)

// TestReproRawWgpuWaitCap (opt-in: GPURUN_REPRO=1, ~20 s) reproduces the wgpu-native behavior
// that the backend's polling design works around, with no gpurun code involved: queue N steps
// (an 8 KB Queue.WriteBuffer + one encoder with 170 dispatches in a single compute pass, one
// submit), never sync, then Poll(true, lastSubmission). When the GPU needs more than 5 s, the
// wait returns after 5 s claiming the queue is empty, and every dispatch that still had to run
// is lost when queue writes are involved. Without queue writes the same sequence loses nothing,
// and neither does a non-blocking poll loop. The test only reports; it does not assert, because
// it documents a third-party defect.
func TestReproRawWgpuWaitCap(t *testing.T) {
	if os.Getenv("GPURUN_REPRO") == "" {
		t.Skip("set GPURUN_REPRO=1 to run the raw wgpu demonstration")
	}
	run := func(queueWrites, spin bool) (exec, want uint32, waitFor time.Duration) {
		const nd, heavy, hdrWords = 170, 256, 2048
		inst := wgpu.CreateInstance(nil)
		ad, err := inst.RequestAdapter(&wgpu.RequestAdapterOptions{PowerPreference: wgpu.PowerPreferenceHighPerformance})
		if err != nil {
			t.Skip(err)
		}
		dev, err := ad.RequestDevice(&wgpu.DeviceDescriptor{RequiredLimits: &wgpu.RequiredLimits{Limits: ad.GetLimits().Limits}})
		if err != nil {
			t.Fatal(err)
		}
		q := dev.GetQueue()
		buf := func(size uint64, u wgpu.BufferUsage) *wgpu.Buffer {
			b, err := dev.CreateBuffer(&wgpu.BufferDescriptor{Size: size, Usage: u})
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		hdr := buf(hdrWords*4, wgpu.BufferUsageStorage|wgpu.BufferUsageCopyDst)
		cnt := buf(8192, wgpu.BufferUsageStorage|wgpu.BufferUsageCopySrc)
		junk := buf(4<<20, wgpu.BufferUsageStorage)
		src := strings.Replace(burnWGSLTemplate, "BURN", "20000u", 1)
		sh, err := dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{WGSLDescriptor: &wgpu.ShaderModuleWGSLDescriptor{Code: src}})
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := dev.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{Compute: wgpu.ProgrammableStageDescriptor{Module: sh, EntryPoint: "main"}})
		if err != nil {
			t.Fatal(err)
		}
		bg, err := dev.CreateBindGroup(&wgpu.BindGroupDescriptor{Layout: pipe.GetBindGroupLayout(0), Entries: []wgpu.BindGroupEntry{
			{Binding: 0, Buffer: hdr, Size: wgpu.WholeSize}, {Binding: 1, Buffer: cnt, Size: wgpu.WholeSize}, {Binding: 2, Buffer: junk, Size: wgpu.WholeSize}}})
		if err != nil {
			t.Fatal(err)
		}
		const steps = 60 // ~10 s of GPU work on an M4
		data := make([]byte, hdrWords*4)
		var last wgpu.SubmissionIndex
		for s := 0; s < steps; s++ {
			for i := 0; i < hdrWords; i++ {
				binary.LittleEndian.PutUint32(data[i*4:], uint32(s*3+i))
			}
			binary.LittleEndian.PutUint32(data, uint32(s))
			if queueWrites || s == 0 {
				if err := q.WriteBuffer(hdr, 0, data); err != nil {
					t.Fatal(err)
				}
			}
			enc, _ := dev.CreateCommandEncoder(nil)
			p := enc.BeginComputePass(nil)
			for j := 0; j < nd; j++ {
				p.SetPipeline(pipe)
				p.SetBindGroup(0, bg, nil)
				p.DispatchWorkgroups(heavy, 1, 1)
			}
			p.End()
			p.Release()
			cmd, _ := enc.Finish(nil)
			last = q.Submit(cmd)
			cmd.Release()
			enc.Release()
		}
		start := time.Now()
		if spin {
			for !dev.Poll(false, nil) {
				time.Sleep(10 * time.Millisecond)
			}
		} else {
			dev.Poll(true, &wgpu.WrappedSubmissionIndex{Queue: q, SubmissionIndex: last})
			// The wait gave up (the GPU needs ~10 s); wait for real so the readback is not the issue.
			for i := 0; i < 2; i++ {
				dev.Poll(true, &wgpu.WrappedSubmissionIndex{Queue: q, SubmissionIndex: last})
			}
		}
		waitFor = time.Since(start)
		st := buf(8192, wgpu.BufferUsageMapRead|wgpu.BufferUsageCopyDst)
		enc, _ := dev.CreateCommandEncoder(nil)
		enc.CopyBufferToBuffer(cnt, 0, st, 0, 8192)
		cmd, _ := enc.Finish(nil)
		q.Submit(cmd)
		done := false
		st.MapAsync(wgpu.MapModeRead, 0, 8192, func(wgpu.BufferMapAsyncStatus) { done = true })
		for !done {
			dev.Poll(false, nil)
			time.Sleep(time.Millisecond)
		}
		out := st.GetMappedRange(0, 8192)
		return binary.LittleEndian.Uint32(out[8000:]), steps * nd, waitFor
	}
	for _, c := range []struct {
		name         string
		writes, spin bool
	}{
		{"blocking Poll(true) + queue writes", true, false},
		{"blocking Poll(true), no queue writes", false, false},
		{"polling loop + queue writes", true, true},
	} {
		exec, want, w := run(c.writes, c.spin)
		t.Logf("%-40s executed %5d of %5d dispatches (waited %v)", c.name, exec, want, w.Round(10*time.Millisecond))
	}
}
