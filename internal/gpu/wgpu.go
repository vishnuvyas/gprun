//go:build cgo

package gpu

import (
	"encoding/binary"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cogentcore/webgpu/wgpu"
)

type bufEntry struct {
	buf  *wgpu.Buffer
	size uint64 // requested size
	// keys of cached bind groups referencing this buffer
	groups map[string]struct{}
}

type pipeEntry struct {
	pipe   *wgpu.ComputePipeline
	layout *wgpu.BindGroupLayout
	groups map[string]struct{}
}

type bgEntry struct {
	group    *wgpu.BindGroup
	pipeline Handle
	buffers  []Handle
}

type wgpuDevice struct {
	instance *wgpu.Instance
	adapter  *wgpu.Adapter
	device   *wgpu.Device
	queue    *wgpu.Queue

	next      Handle
	buffers   map[Handle]*bufEntry
	shaders   map[Handle]*wgpu.ShaderModule
	pipelines map[Handle]*pipeEntry
	groups    map[string]*bgEntry

	enc     *wgpu.CommandEncoder
	passes  int // compute passes recorded in enc since the last submission
	mon     *progressMonitor
	staging *wgpu.Buffer
	stageSz uint64

	// Integrity canary: every submitted chunk ends with a one-thread pass that increments
	// epochBuf; canaryWant counts the chunks submitted. A mismatch at a readback means a
	// submission was lost, and the device is failed instead of returning stale/zero data.
	epochBuf    *wgpu.Buffer
	canaryShd   *wgpu.ShaderModule
	canaryPipe  *wgpu.ComputePipeline
	canaryGroup *wgpu.BindGroup
	canaryWant  uint32
	lastVerify  time.Time

	lastErr string
	dead    string                 // non-empty: the device failed an integrity check; every call returns ErrDevice
	deadMsg atomic.Pointer[string] // same as dead, readable from any goroutine (FailureReporter)
	closed  bool
}

const canaryWGSL = `
@group(0) @binding(0) var<storage, read_write> epoch : array<atomic<u32>>;
@compute @workgroup_size(1)
fn main() { atomicAdd(&epoch[0], 1u); }
`

// verifyEvery bounds how often Sync pays for an integrity roundtrip. Reads verify every time
// for free (the epoch rides along in the same copy), and the canary count is cumulative, so a
// lost submission is always caught by the next check, however late.
const verifyEvery = 50 * time.Millisecond

// NewWGPU creates a Device backed by wgpu-native (Metal on macOS) on the adapter wgpu
// considers best (high-performance). Workers use NewWGPUAt, one device per GPU slot.
func NewWGPU() (Device, error) { return newWGPU(-1) }

// NewWGPUAt creates a Device bound to adapter `index` of ListWGPUAdapters (the same index the
// worker advertises in its GPU slot and `--gpu-slots` selects).
func NewWGPUAt(index int) (Device, error) {
	if index < 0 {
		return nil, fmt.Errorf("gpu: invalid adapter index %d", index)
	}
	return newWGPU(index)
}

// enumerateBackends are the backends adapters are listed from: the native APIs only (Metal,
// Vulkan, DX12), so one physical GPU does not also show up through the GL fallback.
const enumerateBackends = wgpu.InstanceBackendPrimary

// adapterInfo converts wgpu adapter details to a DeviceInfo.
func adapterInfo(a *wgpu.Adapter) DeviceInfo {
	ai := a.GetInfo()
	lim := a.GetLimits().Limits
	// cogentcore/webgpu v0.23.0 returns junk ("0x0") for Name and VendorName on Metal while
	// DriverDescription carries the real adapter name (e.g. "Apple M4"); work around it.
	junk := func(s string) bool { return s == "" || strings.HasPrefix(s, "0x") }
	name, vendor := ai.Name, ai.VendorName
	if junk(name) {
		name = ai.DriverDescription
	}
	if junk(vendor) {
		vendor = ""
		if !junk(ai.Architecture) {
			vendor = ai.Architecture
		}
	}
	return DeviceInfo{
		Name:                       name,
		Vendor:                     vendor,
		Backend:                    fmt.Sprint(ai.BackendType),
		DeviceType:                 fmt.Sprint(ai.AdapterType),
		Driver:                     ai.DriverDescription,
		MaxBufferSize:              lim.MaxBufferSize,
		MaxStorageBindingSize:      uint64(lim.MaxStorageBufferBindingSize),
		MaxInvocationsPerWorkgroup: lim.MaxComputeInvocationsPerWorkgroup,
	}
}

// ListWGPUAdapters enumerates the machine's adapters without opening a device. The order is the
// one NewWGPUAt indexes into.
func ListWGPUAdapters() ([]Adapter, error) {
	inst := wgpu.CreateInstance(&wgpu.InstanceDescriptor{Backends: enumerateBackends})
	defer inst.Release()
	list := inst.EnumerateAdapters(&wgpu.InstanceEnumerateAdapterOptons{Backends: enumerateBackends})
	out := make([]Adapter, 0, len(list))
	for i, a := range list {
		out = append(out, Adapter{Index: i, Info: adapterInfo(a)})
		a.Release()
	}
	return out, nil
}

// newWGPU opens a device; index < 0 asks wgpu for its preferred adapter.
func newWGPU(index int) (Device, error) {
	d := &wgpuDevice{
		next:      1,
		buffers:   map[Handle]*bufEntry{},
		shaders:   map[Handle]*wgpu.ShaderModule{},
		pipelines: map[Handle]*pipeEntry{},
		groups:    map[string]*bgEntry{},
	}
	var err error
	if index < 0 {
		d.instance = wgpu.CreateInstance(nil)
		d.adapter, err = d.instance.RequestAdapter(&wgpu.RequestAdapterOptions{
			PowerPreference: wgpu.PowerPreferenceHighPerformance,
		})
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("gpu: request adapter: %w", err)
		}
	} else {
		d.instance = wgpu.CreateInstance(&wgpu.InstanceDescriptor{Backends: enumerateBackends})
		list := d.instance.EnumerateAdapters(&wgpu.InstanceEnumerateAdapterOptons{Backends: enumerateBackends})
		for i, a := range list {
			if i == index {
				d.adapter = a
			} else {
				a.Release()
			}
		}
		if d.adapter == nil {
			d.Close()
			return nil, fmt.Errorf("gpu: no adapter with index %d (%d found)", index, len(list))
		}
	}
	lim := d.adapter.GetLimits()
	d.device, err = d.adapter.RequestDevice(&wgpu.DeviceDescriptor{
		Label:          "gpurun",
		RequiredLimits: &wgpu.RequiredLimits{Limits: lim.Limits},
	})
	if err != nil {
		// fall back to default limits
		d.device, err = d.adapter.RequestDevice(nil)
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("gpu: request device: %w", err)
		}
	}
	d.queue = d.device.GetQueue()
	if err := d.initCanary(); err != nil {
		d.Close()
		return nil, fmt.Errorf("gpu: integrity canary: %w", err)
	}
	d.mon = newProgressMonitor(d.device, d.queue)
	return d, nil
}

func (d *wgpuDevice) initCanary() error {
	var err error
	d.epochBuf, err = d.device.CreateBuffer(&wgpu.BufferDescriptor{
		Label: "epoch", Size: 16, Usage: wgpu.BufferUsageStorage | wgpu.BufferUsageCopySrc,
	})
	if err != nil {
		return err
	}
	d.canaryShd, err = d.device.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
		WGSLDescriptor: &wgpu.ShaderModuleWGSLDescriptor{Code: canaryWGSL},
	})
	if err != nil {
		return err
	}
	d.canaryPipe, err = d.device.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{
		Compute: wgpu.ProgrammableStageDescriptor{Module: d.canaryShd, EntryPoint: "main"},
	})
	if err != nil {
		return err
	}
	layout := d.canaryPipe.GetBindGroupLayout(0)
	defer layout.Release()
	d.canaryGroup, err = d.device.CreateBindGroup(&wgpu.BindGroupDescriptor{
		Layout:  layout,
		Entries: []wgpu.BindGroupEntry{{Binding: 0, Buffer: d.epochBuf, Size: wgpu.WholeSize}},
	})
	return err
}

// guard returns the sticky failure, if the device has failed an integrity check.
func (d *wgpuDevice) guard() Errno {
	if d.dead != "" {
		d.lastErr = d.dead
		return ErrDevice
	}
	return OK
}

// failDevice marks the device unusable: GPU work was lost, so no result can be trusted.
func (d *wgpuDevice) failDevice(format string, a ...any) Errno {
	d.dead = "gpu device failed: " + fmt.Sprintf(format, a...)
	d.lastErr = d.dead
	msg := d.dead
	d.deadMsg.Store(&msg)
	return ErrDevice
}

func (d *wgpuDevice) fail(e Errno, format string, a ...any) Errno {
	d.lastErr = fmt.Sprintf(format, a...)
	return e
}

func (d *wgpuDevice) newHandle() Handle {
	h := d.next
	d.next++
	if d.next == 0 {
		d.next = 1
	}
	return h
}

func (d *wgpuDevice) LastError() string { return d.lastErr }

func (d *wgpuDevice) BufferCreate(size uint64, usage uint32) (Handle, Errno) {
	if e := d.guard(); e != OK {
		return 0, e
	}
	if size > 1<<40 {
		return 0, d.fail(ErrRange, "buffer size %d too large", size)
	}
	alloc := (size + 3) &^ 3
	if alloc < 4 {
		alloc = 4
	}
	u := wgpu.BufferUsageStorage | wgpu.BufferUsageCopySrc | wgpu.BufferUsageCopyDst
	if usage&UsageUniform != 0 {
		u = wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst | wgpu.BufferUsageCopySrc
	}
	b, err := d.device.CreateBuffer(&wgpu.BufferDescriptor{Size: alloc, Usage: u})
	if err != nil {
		return 0, d.fail(ErrValidation, "buffer_create: %v", err)
	}
	h := d.newHandle()
	d.buffers[h] = &bufEntry{buf: b, size: size, groups: map[string]struct{}{}}
	return h, OK
}

// flush submits pending recorded work.
func (d *wgpuDevice) flush() Errno {
	if d.enc == nil {
		return OK
	}
	enc, passes := d.enc, d.passes
	d.enc, d.passes = nil, 0
	defer enc.Release()
	// Canary: the last pass of every chunk bumps the epoch counter (see canaryWant).
	pass := enc.BeginComputePass(nil)
	pass.SetPipeline(d.canaryPipe)
	pass.SetBindGroup(0, d.canaryGroup, nil)
	pass.DispatchWorkgroups(1, 1, 1)
	err := pass.End()
	pass.Release()
	if err != nil {
		return d.fail(ErrValidation, "submit: canary: %v", err)
	}
	cmd, err := enc.Finish(nil)
	if err != nil {
		return d.fail(ErrValidation, "submit: %v", err)
	}
	d.mon.submit(cmd, passes+1)
	d.canaryWant++
	cmd.Release()
	return OK
}

// Info implements Device.
func (d *wgpuDevice) Info() DeviceInfo { return adapterInfo(d.adapter) }

// LastProgress implements Device. Safe to call from another goroutine.
func (d *wgpuDevice) LastProgress() time.Time {
	if d.mon == nil {
		return time.Time{}
	}
	return d.mon.lastProgress()
}

func (d *wgpuDevice) rangeCheck(b *bufEntry, offset uint64, n int) bool {
	return offset <= b.size && uint64(n) <= b.size-offset
}

func (d *wgpuDevice) BufferWrite(buf Handle, offset uint64, data []byte) Errno {
	if e := d.guard(); e != OK {
		return e
	}
	b, ok := d.buffers[buf]
	if !ok {
		return d.fail(ErrInvalid, "buffer_write: invalid buffer handle %d", buf)
	}
	if !d.rangeCheck(b, offset, len(data)) {
		return d.fail(ErrRange, "buffer_write: range [%d,+%d) exceeds size %d", offset, len(data), b.size)
	}
	if e := d.flush(); e != OK {
		return e
	}
	if len(data) == 0 {
		return OK
	}
	start := offset &^ 3
	end := (offset + uint64(len(data)) + 3) &^ 3
	tmp := make([]byte, end-start)
	if offset != start {
		if e := d.readRaw(b.buf, start, tmp[:4]); e != OK {
			return e
		}
	}
	if offset+uint64(len(data)) != end {
		if e := d.readRaw(b.buf, end-4, tmp[len(tmp)-4:]); e != OK {
			return e
		}
	}
	copy(tmp[offset-start:], data)
	d.mon.noteWrite(uint64(len(tmp)))
	if err := d.queue.WriteBuffer(b.buf, start, tmp); err != nil {
		return d.fail(ErrValidation, "buffer_write: %v", err)
	}
	return OK
}

// readRaw reads an aligned range (offset and len multiples of 4) of src using a staging
// buffer. The integrity epoch is copied along in the same command and checked.
func (d *wgpuDevice) readRaw(src *wgpu.Buffer, offset uint64, dst []byte) Errno {
	n := uint64(len(dst))
	need := n + 4 // + the epoch word
	if d.staging == nil || d.stageSz < need {
		if d.staging != nil {
			d.staging.Destroy()
			d.staging.Release()
			d.staging = nil
		}
		sz := need
		if sz < 1<<16 {
			sz = 1 << 16
		}
		st, err := d.device.CreateBuffer(&wgpu.BufferDescriptor{
			Label: "staging", Size: sz, Usage: wgpu.BufferUsageMapRead | wgpu.BufferUsageCopyDst,
		})
		if err != nil {
			return d.fail(ErrDevice, "staging buffer: %v", err)
		}
		d.staging, d.stageSz = st, sz
	}
	// Wait for earlier chunks first (the monitor goroutine keeps reporting progress meanwhile).
	// From here until the readback finishes this goroutine is the only one polling the device,
	// so the map callback below cannot run on another thread.
	d.mon.waitIdle()
	enc, err := d.device.CreateCommandEncoder(nil)
	if err != nil {
		return d.fail(ErrDevice, "command encoder: %v", err)
	}
	defer enc.Release()
	if err := enc.CopyBufferToBuffer(src, offset, d.staging, 0, n); err != nil {
		return d.fail(ErrValidation, "copy: %v", err)
	}
	if err := enc.CopyBufferToBuffer(d.epochBuf, 0, d.staging, n, 4); err != nil {
		return d.fail(ErrValidation, "copy epoch: %v", err)
	}
	cmd, err := enc.Finish(nil)
	if err != nil {
		return d.fail(ErrValidation, "copy finish: %v", err)
	}
	d.mon.queue.Submit(cmd) // not a monitored job: this goroutine waits for it below
	cmd.Release()
	d.mon.pendingBytes = 0

	status := wgpu.BufferMapAsyncStatusUnknown
	if err := d.staging.MapAsync(wgpu.MapModeRead, 0, need, func(s wgpu.BufferMapAsyncStatus) { status = s }); err != nil {
		return d.fail(ErrDevice, "map: %v", err)
	}
	if legacyBlockingWait {
		d.device.Poll(true, nil)
	} else {
		pollUntil(d.device, func() bool { return status != wgpu.BufferMapAsyncStatusUnknown })
	}
	d.mon.markProgress()
	if status != wgpu.BufferMapAsyncStatusSuccess {
		return d.fail(ErrDevice, "map failed: status %v", status)
	}
	mapped := d.staging.GetMappedRange(0, uint(need))
	copy(dst, mapped[:n])
	got := binary.LittleEndian.Uint32(mapped[n:])
	if err := d.staging.Unmap(); err != nil {
		return d.fail(ErrDevice, "unmap: %v", err)
	}
	d.lastVerify = time.Now()
	if got != d.canaryWant {
		return d.failDevice("GPU work was lost: %d of %d submitted chunks executed (results are not trustworthy)", got, d.canaryWant)
	}
	return OK
}

func (d *wgpuDevice) BufferRead(buf Handle, offset uint64, dst []byte) Errno {
	if e := d.guard(); e != OK {
		return e
	}
	b, ok := d.buffers[buf]
	if !ok {
		return d.fail(ErrInvalid, "buffer_read: invalid buffer handle %d", buf)
	}
	if !d.rangeCheck(b, offset, len(dst)) {
		return d.fail(ErrRange, "buffer_read: range [%d,+%d) exceeds size %d", offset, len(dst), b.size)
	}
	if e := d.flush(); e != OK {
		return e
	}
	if len(dst) == 0 {
		return OK
	}
	start := offset &^ 3
	end := (offset + uint64(len(dst)) + 3) &^ 3
	if start == offset && end-start == uint64(len(dst)) {
		return d.readRaw(b.buf, start, dst)
	}
	tmp := make([]byte, end-start)
	if e := d.readRaw(b.buf, start, tmp); e != OK {
		return e
	}
	copy(dst, tmp[offset-start:])
	return OK
}

func (d *wgpuDevice) dropGroup(key string) {
	if g, ok := d.groups[key]; ok {
		g.group.Release()
		delete(d.groups, key)
		if p, ok := d.pipelines[g.pipeline]; ok {
			delete(p.groups, key)
		}
		for _, bh := range g.buffers {
			if b, ok := d.buffers[bh]; ok {
				delete(b.groups, key)
			}
		}
	}
}

func (d *wgpuDevice) BufferDestroy(buf Handle) Errno {
	if e := d.guard(); e != OK {
		return e
	}
	b, ok := d.buffers[buf]
	if !ok {
		return d.fail(ErrInvalid, "buffer_destroy: invalid buffer handle %d", buf)
	}
	if e := d.flush(); e != OK {
		return e
	}
	d.mon.waitIdle()
	for k := range b.groups {
		d.dropGroup(k)
	}
	delete(d.buffers, buf)
	b.buf.Destroy()
	b.buf.Release()
	return OK
}

func (d *wgpuDevice) ShaderCreate(wgsl string) (Handle, Errno) {
	if e := d.guard(); e != OK {
		return 0, e
	}
	if e := d.flush(); e != OK {
		return 0, e
	}
	m, err := d.device.CreateShaderModule(&wgpu.ShaderModuleDescriptor{
		WGSLDescriptor: &wgpu.ShaderModuleWGSLDescriptor{Code: wgsl},
	})
	if err != nil {
		return 0, d.fail(ErrValidation, "shader_create: %v", err)
	}
	h := d.newHandle()
	d.shaders[h] = m
	return h, OK
}

func (d *wgpuDevice) PipelineCreate(shader Handle, entry string) (Handle, Errno) {
	if e := d.guard(); e != OK {
		return 0, e
	}
	m, ok := d.shaders[shader]
	if !ok {
		return 0, d.fail(ErrInvalid, "pipeline_create: invalid shader handle %d", shader)
	}
	p, err := d.device.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{
		Compute: wgpu.ProgrammableStageDescriptor{Module: m, EntryPoint: entry},
	})
	if err != nil {
		return 0, d.fail(ErrValidation, "pipeline_create: %v", err)
	}
	layout := p.GetBindGroupLayout(0)
	h := d.newHandle()
	d.pipelines[h] = &pipeEntry{pipe: p, layout: layout, groups: map[string]struct{}{}}
	return h, OK
}

func (d *wgpuDevice) bindGroup(ph Handle, p *pipeEntry, binds []Binding) (*wgpu.BindGroup, Errno) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d", ph)
	for _, b := range binds {
		fmt.Fprintf(&sb, ",%d:%d", b.Slot, b.Buffer)
	}
	key := sb.String()
	if g, ok := d.groups[key]; ok {
		return g.group, OK
	}
	entries := make([]wgpu.BindGroupEntry, len(binds))
	hs := make([]Handle, len(binds))
	for i, b := range binds {
		be, ok := d.buffers[b.Buffer]
		if !ok {
			return nil, d.fail(ErrInvalid, "dispatch: invalid buffer handle %d at slot %d", b.Buffer, b.Slot)
		}
		entries[i] = wgpu.BindGroupEntry{Binding: b.Slot, Buffer: be.buf, Size: wgpu.WholeSize}
		hs[i] = b.Buffer
	}
	bg, err := d.device.CreateBindGroup(&wgpu.BindGroupDescriptor{Layout: p.layout, Entries: entries})
	if err != nil {
		return nil, d.fail(ErrValidation, "dispatch: bind group: %v", err)
	}
	d.groups[key] = &bgEntry{group: bg, pipeline: ph, buffers: hs}
	p.groups[key] = struct{}{}
	for _, h := range hs {
		d.buffers[h].groups[key] = struct{}{}
	}
	return bg, OK
}

func (d *wgpuDevice) Dispatch(pipeline Handle, binds []Binding, x, y, z uint32) Errno {
	if e := d.guard(); e != OK {
		return e
	}
	p, ok := d.pipelines[pipeline]
	if !ok {
		return d.fail(ErrInvalid, "dispatch: invalid pipeline handle %d", pipeline)
	}
	bg, e := d.bindGroup(pipeline, p, binds)
	if e != OK {
		return e
	}
	if d.enc == nil {
		enc, err := d.device.CreateCommandEncoder(nil)
		if err != nil {
			return d.fail(ErrDevice, "command encoder: %v", err)
		}
		d.enc = enc
	}
	pass := d.enc.BeginComputePass(nil)
	pass.SetPipeline(p.pipe)
	pass.SetBindGroup(0, bg, nil)
	pass.DispatchWorkgroups(x, y, z)
	err := pass.End()
	pass.Release() // must release before Finish/Submit
	if err != nil {
		// encoder is now invalid; discard it (earlier unsubmitted work is lost)
		d.enc.Release()
		d.enc, d.passes = nil, 0
		return d.fail(ErrValidation, "dispatch: %v", err)
	}
	d.passes++
	if d.passes >= int(d.mon.chunk.Load()) {
		return d.flush() // submit this chunk now; the GPU starts on it while the guest keeps recording
	}
	return OK
}

func (d *wgpuDevice) Sync() Errno {
	if e := d.guard(); e != OK {
		return e
	}
	if e := d.flush(); e != OK {
		return e
	}
	d.mon.waitIdle()
	if time.Since(d.lastVerify) >= verifyEvery {
		// Integrity roundtrip: a tiny readback that also checks the epoch.
		var w [4]byte
		return d.readRaw(d.epochBuf, 0, w[:])
	}
	return OK
}

func (d *wgpuDevice) Close() {
	if d.closed {
		return
	}
	d.closed = true
	if d.device != nil {
		d.flush()
	}
	if d.mon != nil {
		d.mon.close()
	}
	for k := range d.groups {
		d.dropGroup(k)
	}
	for _, p := range d.pipelines {
		p.layout.Release()
		p.pipe.Release()
	}
	for _, m := range d.shaders {
		m.Release()
	}
	for _, b := range d.buffers {
		b.buf.Destroy()
		b.buf.Release()
	}
	d.pipelines, d.shaders, d.buffers = nil, nil, nil
	if d.canaryGroup != nil {
		d.canaryGroup.Release()
	}
	if d.canaryPipe != nil {
		d.canaryPipe.Release()
	}
	if d.canaryShd != nil {
		d.canaryShd.Release()
	}
	if d.epochBuf != nil {
		d.epochBuf.Destroy()
		d.epochBuf.Release()
	}
	if d.staging != nil {
		d.staging.Destroy()
		d.staging.Release()
	}
	if d.queue != nil {
		d.queue.Release()
	}
	if d.device != nil {
		d.device.Release()
	}
	if d.adapter != nil {
		d.adapter.Release()
	}
	if d.instance != nil {
		d.instance.Release()
	}
}

// Failed implements FailureReporter.
func (d *wgpuDevice) Failed() (bool, string) {
	if m := d.deadMsg.Load(); m != nil {
		return true, *m
	}
	return false, ""
}
