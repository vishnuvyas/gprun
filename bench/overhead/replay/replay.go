// Package replay records a guest's Device calls (no GPU involved) and replays the recorded
// steps on a raw wgpu device with the minimum possible host overhead.
package replay

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cogentcore/webgpu/wgpu"

	igpu "gpurun/internal/gpu"
)

type Kind uint8

const (
	KBufCreate Kind = iota
	KBufWrite
	KShader
	KPipeline
	KDispatch
)

type Ev struct {
	Kind    Kind
	H       igpu.Handle // target handle (buffer for write, pipeline for dispatch); created handle for creates
	Off     uint64
	Size    uint64
	Usage   uint32
	Data    []byte
	Src     string // wgsl / entry
	Shader  igpu.Handle
	Binds   []igpu.Binding
	X, Y, Z uint32
}

// Recorder is an igpu.Device that only records.
type Recorder struct {
	Events []Ev
	next   igpu.Handle
}

func NewRecorder() *Recorder { return &Recorder{next: 1} }

func (r *Recorder) h() igpu.Handle { h := r.next; r.next++; return h }
func (r *Recorder) BufferCreate(size uint64, usage uint32) (igpu.Handle, igpu.Errno) {
	h := r.h()
	r.Events = append(r.Events, Ev{Kind: KBufCreate, H: h, Size: size, Usage: usage})
	return h, igpu.OK
}
func (r *Recorder) BufferWrite(buf igpu.Handle, off uint64, data []byte) igpu.Errno {
	r.Events = append(r.Events, Ev{Kind: KBufWrite, H: buf, Off: off, Data: append([]byte(nil), data...)})
	return igpu.OK
}
func (r *Recorder) BufferRead(buf igpu.Handle, off uint64, dst []byte) igpu.Errno { return igpu.OK }
func (r *Recorder) BufferDestroy(buf igpu.Handle) igpu.Errno                      { return igpu.OK }
func (r *Recorder) ShaderCreate(w string) (igpu.Handle, igpu.Errno) {
	h := r.h()
	r.Events = append(r.Events, Ev{Kind: KShader, H: h, Src: w})
	return h, igpu.OK
}
func (r *Recorder) PipelineCreate(s igpu.Handle, entry string) (igpu.Handle, igpu.Errno) {
	h := r.h()
	r.Events = append(r.Events, Ev{Kind: KPipeline, H: h, Shader: s, Src: entry})
	return h, igpu.OK
}
func (r *Recorder) Dispatch(p igpu.Handle, b []igpu.Binding, x, y, z uint32) igpu.Errno {
	r.Events = append(r.Events, Ev{Kind: KDispatch, H: p, Binds: append([]igpu.Binding(nil), b...), X: x, Y: y, Z: z})
	return igpu.OK
}
func (r *Recorder) Sync() igpu.Errno        { return igpu.OK }
func (r *Recorder) LastError() string       { return "" }
func (r *Recorder) Close()                  {}
func (r *Recorder) LastProgress() time.Time { return time.Time{} }
func (r *Recorder) Info() igpu.DeviceInfo   { return igpu.DeviceInfo{} }

// Options for Run.
type Options struct {
	Mode      string // "ppd" (one pass per dispatch, one submit per step) | "1pass" (one pass per step)
	Warm      int    // untimed warmup steps (then sync)
	Timed     int    // timed steps
	Depth     int    // sync every Depth steps (0 = only at end of the timed window)
	TS        bool   // GPU timestamps around each step
	Hist      igpu.Handle
	LossSlots []int
}

type step struct {
	write *Ev
	disp  []Ev
}

func key(e *Ev) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d|%d,%d,%d", e.H, e.X, e.Y, e.Z)
	for _, b := range e.Binds {
		fmt.Fprintf(&sb, ",%d:%d", b.Slot, b.Buffer)
	}
	return sb.String()
}

type rp struct {
	inst   *wgpu.Instance
	dev    *wgpu.Device
	q      *wgpu.Queue
	bufs   map[igpu.Handle]*wgpu.Buffer
	shs    map[igpu.Handle]*wgpu.ShaderModule
	pipes  map[igpu.Handle]*wgpu.ComputePipeline
	groups []*wgpu.BindGroup // per dispatch index of step 0
	pipeOf []*wgpu.ComputePipeline
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func writeBuf(q *wgpu.Queue, b *wgpu.Buffer, off uint64, data []byte) {
	if off%4 != 0 || len(data)%4 != 0 {
		panic("unaligned write")
	}
	if len(data) > 0 {
		must(q.WriteBuffer(b, off, data))
	}
}

// Run replays the recorded events and prints results.
func Run(evs []Ev, o Options) {
	if os.Getenv("OVH_LOG") != "" {
		wgpu.SetLogLevel(wgpu.LogLevelInfo)
	}
	r := &rp{bufs: map[igpu.Handle]*wgpu.Buffer{}, shs: map[igpu.Handle]*wgpu.ShaderModule{}, pipes: map[igpu.Handle]*wgpu.ComputePipeline{}}
	r.inst = wgpu.CreateInstance(nil)
	ad, err := r.inst.RequestAdapter(&wgpu.RequestAdapterOptions{PowerPreference: wgpu.PowerPreferenceHighPerformance})
	must(err)
	lim := ad.GetLimits()
	dd := &wgpu.DeviceDescriptor{Label: "replay", RequiredLimits: &wgpu.RequiredLimits{Limits: lim.Limits}}
	if o.TS {
		fmt.Printf("adapter has timestamp-query: %v; features: %v\n", ad.HasFeature(wgpu.FeatureNameTimestampQuery), ad.EnumerateFeatures())
		dd.RequiredFeatures = []wgpu.FeatureName{wgpu.FeatureNameTimestampQuery}
	}
	r.dev, err = ad.RequestDevice(dd)
	must(err)
	r.q = r.dev.GetQueue()

	// split events: setup / steps
	fd := -1
	for i := range evs {
		if evs[i].Kind == KDispatch {
			fd = i
			break
		}
	}
	lw := -1
	for i := 0; i < fd; i++ {
		if evs[i].Kind == KBufWrite {
			lw = i
		}
	}
	var steps []*step
	for i := range evs {
		e := &evs[i]
		switch {
		case i < fd && i != lw:
			r.setup(e)
		case i == lw:
			steps = append(steps, &step{write: e})
		case e.Kind == KDispatch:
			s := steps[len(steps)-1]
			s.disp = append(s.disp, *e)
		case e.Kind == KBufWrite:
			steps = append(steps, &step{write: e})
		default:
			panic("create after first dispatch")
		}
	}
	total := o.Warm + o.Timed
	if len(steps) < total {
		panic(fmt.Sprintf("only %d steps recorded, need %d", len(steps), total))
	}
	s0 := steps[0]
	for si, s := range steps {
		if len(s.disp) != len(s0.disp) {
			panic("step dispatch count differs")
		}
		for j := range s.disp {
			if key(&s.disp[j]) != key(&s0.disp[j]) {
				panic(fmt.Sprintf("step %d dispatch %d differs from step 0", si, j))
			}
		}
	}
	// bind groups once
	cache := map[string]*wgpu.BindGroup{}
	for j := range s0.disp {
		d := &s0.disp[j]
		p := r.pipes[d.H]
		k := fmt.Sprintf("%d", d.H)
		for _, b := range d.Binds {
			k += fmt.Sprintf(",%d:%d", b.Slot, b.Buffer)
		}
		g, ok := cache[k]
		if !ok {
			ents := make([]wgpu.BindGroupEntry, len(d.Binds))
			for i, b := range d.Binds {
				ents[i] = wgpu.BindGroupEntry{Binding: b.Slot, Buffer: r.bufs[b.Buffer], Size: wgpu.WholeSize}
			}
			g, err = r.dev.CreateBindGroup(&wgpu.BindGroupDescriptor{Layout: p.GetBindGroupLayout(0), Entries: ents})
			must(err)
			cache[k] = g
		}
		r.groups = append(r.groups, g)
		r.pipeOf = append(r.pipeOf, p)
	}
	nd := len(s0.disp)
	if os.Getenv("OVH_GRID1") != "" { // floor experiment: every grid 1x1x1 (GPU ~empty) => pure per-dispatch host+driver cost
		for _, s := range steps {
			for j := range s.disp {
				s.disp[j].X, s.disp[j].Y, s.disp[j].Z = 1, 1, 1
			}
		}
	}
	fmt.Printf("REPLAY mode=%s depth=%d dispatches/step=%d steps recorded=%d\n", o.Mode, o.Depth, nd, len(steps))

	var qs *wgpu.QuerySet
	var qbuf, qstage *wgpu.Buffer
	if o.TS {
		n := uint32(2 * o.Timed)
		qs, err = r.dev.CreateQuerySet(&wgpu.QuerySetDescriptor{Type: wgpu.QueryTypeTimestamp, Count: n})
		must(err)
		qbuf, err = r.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: uint64(n) * 8, Usage: wgpu.BufferUsageQueryResolve | wgpu.BufferUsageCopySrc})
		must(err)
		qstage, err = r.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: uint64(n) * 8, Usage: wgpu.BufferUsageMapRead | wgpu.BufferUsageCopyDst})
		must(err)
	}

	var last wgpu.SubmissionIndex
	var cpu, subT time.Duration
	wait := func() {
		r.dev.Poll(true, &wgpu.WrappedSubmissionIndex{Queue: r.q, SubmissionIndex: last})
	}
	runStep := func(si int, tsIdx int) {
		t0 := time.Now()
		s := steps[si]
		writeBuf(r.q, r.bufs[s.write.H], s.write.Off, s.write.Data)
		enc, err := r.dev.CreateCommandEncoder(nil)
		must(err)
		if tsIdx >= 0 {
			must(enc.WriteTimestamp(qs, uint32(2*tsIdx)))
		}
		if o.Mode == "1pass" {
			pass := enc.BeginComputePass(nil)
			for j := 0; j < nd; j++ {
				d := &s.disp[j]
				pass.SetPipeline(r.pipeOf[j])
				pass.SetBindGroup(0, r.groups[j], nil)
				pass.DispatchWorkgroups(d.X, d.Y, d.Z)
			}
			must(pass.End())
			pass.Release()
		} else {
			for j := 0; j < nd; j++ {
				d := &s.disp[j]
				pass := enc.BeginComputePass(nil)
				pass.SetPipeline(r.pipeOf[j])
				pass.SetBindGroup(0, r.groups[j], nil)
				pass.DispatchWorkgroups(d.X, d.Y, d.Z)
				must(pass.End())
				pass.Release()
			}
		}
		if tsIdx >= 0 {
			must(enc.WriteTimestamp(qs, uint32(2*tsIdx+1)))
		}
		cmd, err := enc.Finish(nil)
		must(err)
		t1 := time.Now()
		last = r.q.Submit(cmd)
		subT += time.Since(t1)
		cmd.Release()
		enc.Release()
		cpu += time.Since(t0)
	}

	for i := 0; i < o.Warm; i++ {
		runStep(i, -1)
	}
	wait()
	cpu, subT = 0, 0
	t0 := time.Now()
	for i := 0; i < o.Timed; i++ {
		runStep(o.Warm+i, tsi(o.TS, i))
		if o.Depth > 0 && (i+1)%o.Depth == 0 {
			wait()
		}
	}
	wait()
	wall := time.Since(t0)
	n := float64(o.Timed)
	fmt.Printf("STEADY (steps %d..%d): %.2f ms/step  (host CPU in step loop %.2f ms/step, of which queue.Submit %.2f)\n", o.Warm, total, wall.Seconds()*1000/n, cpu.Seconds()*1000/n, subT.Seconds()*1000/n)

	if o.TS {
		enc, err := r.dev.CreateCommandEncoder(nil)
		must(err)
		must(enc.ResolveQuerySet(qs, 0, uint32(2*o.Timed), qbuf, 0))
		must(enc.CopyBufferToBuffer(qbuf, 0, qstage, 0, uint64(2*o.Timed)*8))
		cmd, err := enc.Finish(nil)
		must(err)
		last = r.q.Submit(cmd)
		wait()
		raw := r.readStage(qstage, uint64(2*o.Timed)*8)
		ts := make([]uint64, 2*o.Timed)
		for i := range ts {
			ts[i] = binary.LittleEndian.Uint64(raw[i*8:])
		}
		var busy, gap []float64
		for i := 0; i < o.Timed; i++ {
			busy = append(busy, float64(ts[2*i+1]-ts[2*i])/1e6)
			if i > 0 {
				gap = append(gap, float64(int64(ts[2*i])-int64(ts[2*i-1]))/1e6)
			}
		}
		span := float64(ts[2*o.Timed-1]-ts[0]) / 1e6
		fmt.Printf("TIMESTAMPS (raw units assumed ns): first=%d last=%d span %.1f ms vs host wall %.1f ms\n", ts[0], ts[2*o.Timed-1], span, wall.Seconds()*1000)
		fmt.Printf("  per-step GPU busy (start->end stamp): median %.2f mean %.2f ms; inter-step idle gap: median %.3f mean %.3f ms\n", med(busy), mean(busy), med(gap), mean(gap))
		fmt.Printf("  GPU-side busy fraction of span: %.1f%%\n", 100*sum(busy)/span)
	}

	// loss check: read the whole history; zero slots mean steps that never ran (GPU error / dropped work)
	hb := r.readBuf(r.bufs[o.Hist], 0, uint64(total)*4)
	zeros := 0
	for i := 0; i < total; i++ {
		if math.Float32frombits(binary.LittleEndian.Uint32(hb[i*4:])) == 0 {
			zeros++
		}
	}
	for _, s := range o.LossSlots {
		fmt.Printf("step %4d train_loss %.4f\n", s, math.Float32frombits(binary.LittleEndian.Uint32(hb[s*4:])))
	}
	fmt.Printf("LOSS-HISTORY zero slots: %d of %d (must be 0 for a valid run)\n", zeros, total)
}

func tsi(on bool, i int) int {
	if on {
		return i
	}
	return -1
}

func sum(a []float64) (s float64) {
	for _, v := range a {
		s += v
	}
	return
}
func mean(a []float64) float64 { return sum(a) / float64(len(a)) }
func med(a []float64) float64 {
	b := append([]float64(nil), a...)
	sort.Float64s(b)
	return b[len(b)/2]
}

func (r *rp) setup(e *Ev) {
	switch e.Kind {
	case KBufCreate:
		alloc := (e.Size + 3) &^ 3
		if alloc < 4 {
			alloc = 4
		}
		u := wgpu.BufferUsageStorage | wgpu.BufferUsageCopySrc | wgpu.BufferUsageCopyDst
		if e.Usage&igpu.UsageUniform != 0 {
			u = wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst | wgpu.BufferUsageCopySrc
		}
		b, err := r.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: alloc, Usage: u})
		must(err)
		r.bufs[e.H] = b
	case KBufWrite:
		writeBuf(r.q, r.bufs[e.H], e.Off, e.Data)
	case KShader:
		m, err := r.dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{WGSLDescriptor: &wgpu.ShaderModuleWGSLDescriptor{Code: e.Src}})
		must(err)
		r.shs[e.H] = m
	case KPipeline:
		p, err := r.dev.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{Compute: wgpu.ProgrammableStageDescriptor{Module: r.shs[e.Shader], EntryPoint: e.Src}})
		must(err)
		r.pipes[e.H] = p
	}
}

func (r *rp) readStage(st *wgpu.Buffer, n uint64) []byte {
	status := wgpu.BufferMapAsyncStatusUnknown
	must(st.MapAsync(wgpu.MapModeRead, 0, n, func(s wgpu.BufferMapAsyncStatus) { status = s }))
	r.dev.Poll(true, nil)
	if status != wgpu.BufferMapAsyncStatusSuccess {
		panic(fmt.Sprint("map failed ", status))
	}
	out := append([]byte(nil), st.GetMappedRange(0, uint(n))...)
	must(st.Unmap())
	return out
}

func (r *rp) readBuf(b *wgpu.Buffer, off, n uint64) []byte {
	st, err := r.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: n, Usage: wgpu.BufferUsageMapRead | wgpu.BufferUsageCopyDst})
	must(err)
	enc, err := r.dev.CreateCommandEncoder(nil)
	must(err)
	must(enc.CopyBufferToBuffer(b, off, st, 0, n))
	cmd, err := enc.Finish(nil)
	must(err)
	r.q.Submit(cmd)
	return r.readStage(st, n)
}
