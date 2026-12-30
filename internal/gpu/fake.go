package gpu

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// DispatchRecord is one recorded Dispatch call on a Fake.
type DispatchRecord struct {
	Pipeline Handle
	Binds    []Binding
	X, Y, Z  uint32
}

// Fake is an in-memory Device for tests. Buffers are plain byte slices.
type Fake struct {
	next       Handle
	buffers    map[Handle][]byte
	shaders    map[Handle]string
	pipelines  map[Handle]string // pipeline -> entry
	pipeShader map[Handle]Handle
	dispatches []DispatchRecord
	pending    int // number of trailing dispatches not yet "submitted"
	submits    int
	lastErr    string
	closed     bool
	failMsg    atomic.Pointer[string] // MarkFailed: the simulated sticky device failure
	progress   atomic.Int64           // monotonic nanos of last (simulated) completion
	name       string                 // Info().Name; "Fake GPU" if empty
	index      int
}

var _ Device = (*Fake)(nil)

// NewFake returns an empty fake device.
func NewFake() *Fake {
	return &Fake{
		next:       1,
		buffers:    map[Handle][]byte{},
		shaders:    map[Handle]string{},
		pipelines:  map[Handle]string{},
		pipeShader: map[Handle]Handle{},
	}
}

// Dispatches returns all recorded dispatches in call order.
func (f *Fake) Dispatches() []DispatchRecord { return append([]DispatchRecord(nil), f.dispatches...) }

// Pending returns the number of recorded dispatches not yet submitted.
func (f *Fake) Pending() int { return f.pending }

// Submits returns how many times pending work was flushed (non-empty).
func (f *Fake) Submits() int { return f.submits }

// Closed reports whether Close was called.
func (f *Fake) Closed() bool { return f.closed }

// BufferData returns the live backing bytes of a buffer (nil if unknown).
func (f *Fake) BufferData(h Handle) []byte { return f.buffers[h] }

// ShaderSource returns the stored WGSL of a shader handle.
func (f *Fake) ShaderSource(h Handle) string { return f.shaders[h] }

// Info implements Device with fixed, fake adapter details.
func (f *Fake) Info() DeviceInfo {
	name := f.name
	if name == "" {
		name = "Fake GPU"
	}
	return DeviceInfo{
		Name: name, Vendor: "gpurun", Backend: "fake", DeviceType: "cpu", Driver: "in-memory",
		MaxBufferSize: 1 << 30, MaxStorageBindingSize: 1 << 30, MaxInvocationsPerWorkgroup: 256,
	}
}

// MarkProgress records GPU progress now (tests simulate a GPU that is working through a backlog).
func (f *Fake) MarkProgress() { f.progress.Store(monoNow()) }

// LastProgress implements Device. The fake marks progress whenever it "submits" pending work.
func (f *Fake) LastProgress() time.Time {
	if n := f.progress.Load(); n > 0 {
		return monoTime(n)
	}
	return time.Time{}
}

func (f *Fake) flush() {
	f.MarkProgress()
	if f.pending > 0 {
		f.submits++
		f.pending = 0
	}
}

func (f *Fake) fail(e Errno, format string, a ...any) Errno {
	f.lastErr = fmt.Sprintf(format, a...)
	return e
}

func (f *Fake) alloc() Handle {
	h := f.next
	f.next++
	return h
}

func (f *Fake) BufferCreate(size uint64, usage uint32) (Handle, Errno) {
	f.flush()
	if size == 0 || size > 1<<31 {
		return 0, f.fail(ErrValidation, "buffer_create: bad size %d", size)
	}
	h := f.alloc()
	f.buffers[h] = make([]byte, (size+3)&^3)[:size]
	return h, OK
}

func (f *Fake) span(op string, buf Handle, offset uint64, n int) ([]byte, Errno) {
	b, ok := f.buffers[buf]
	if !ok {
		return nil, f.fail(ErrInvalid, "%s: invalid buffer handle %d", op, buf)
	}
	if offset > uint64(len(b)) || uint64(n) > uint64(len(b))-offset {
		return nil, f.fail(ErrRange, "%s: range [%d,+%d) exceeds buffer size %d", op, offset, n, len(b))
	}
	return b[offset : offset+uint64(n)], OK
}

func (f *Fake) BufferWrite(buf Handle, offset uint64, data []byte) Errno {
	f.flush()
	s, e := f.span("buffer_write", buf, offset, len(data))
	if e != OK {
		return e
	}
	copy(s, data)
	return OK
}

func (f *Fake) BufferRead(buf Handle, offset uint64, dst []byte) Errno {
	f.flush()
	s, e := f.span("buffer_read", buf, offset, len(dst))
	if e != OK {
		return e
	}
	copy(dst, s)
	return OK
}

func (f *Fake) BufferDestroy(buf Handle) Errno {
	f.flush()
	if _, ok := f.buffers[buf]; !ok {
		return f.fail(ErrInvalid, "buffer_destroy: invalid buffer handle %d", buf)
	}
	delete(f.buffers, buf)
	return OK
}

func (f *Fake) ShaderCreate(wgsl string) (Handle, Errno) {
	f.flush()
	if wgsl == "" {
		return 0, f.fail(ErrValidation, "shader_create: empty shader source")
	}
	h := f.alloc()
	f.shaders[h] = wgsl
	return h, OK
}

func (f *Fake) PipelineCreate(shader Handle, entry string) (Handle, Errno) {
	f.flush()
	if _, ok := f.shaders[shader]; !ok {
		return 0, f.fail(ErrInvalid, "pipeline_create: invalid shader handle %d", shader)
	}
	if entry == "" {
		return 0, f.fail(ErrValidation, "pipeline_create: empty entry point")
	}
	h := f.alloc()
	f.pipelines[h] = entry
	f.pipeShader[h] = shader
	return h, OK
}

func (f *Fake) Dispatch(pipeline Handle, binds []Binding, x, y, z uint32) Errno {
	if _, ok := f.pipelines[pipeline]; !ok {
		return f.fail(ErrInvalid, "dispatch: invalid pipeline handle %d", pipeline)
	}
	for _, b := range binds {
		if _, ok := f.buffers[b.Buffer]; !ok {
			return f.fail(ErrInvalid, "dispatch: invalid buffer handle %d at slot %d", b.Buffer, b.Slot)
		}
	}
	f.dispatches = append(f.dispatches, DispatchRecord{pipeline, append([]Binding(nil), binds...), x, y, z})
	f.pending++
	return OK
}

func (f *Fake) Sync() Errno {
	f.flush()
	return OK
}

func (f *Fake) LastError() string { return f.lastErr }

func (f *Fake) Close() { f.closed = true }

// FakeProvider is a Provider with N fake adapters ("Fake GPU 0", "Fake GPU 1", ...) for tests.
// Every Open returns a NEW Fake bound to that adapter; Opened records what was opened.
type FakeProvider struct {
	N        int
	Software map[int]bool // adapter indices reported as software ("cpu") adapters
	FailOpen map[int]bool // Open fails for these indices

	mu     sync.Mutex
	opened []*Fake
	idx    []int
}

var _ Provider = (*FakeProvider)(nil)

func fakeName(i int) string { return fmt.Sprintf("Fake GPU %d", i) }

// Adapters implements Provider.
func (p *FakeProvider) Adapters() ([]Adapter, error) {
	out := make([]Adapter, p.N)
	for i := range out {
		info := (&Fake{name: fakeName(i)}).Info()
		if p.Software[i] {
			info.DeviceType = "cpu"
		} else {
			info.DeviceType = "discrete-gpu"
		}
		out[i] = Adapter{Index: i, Info: info}
	}
	return out, nil
}

// Open implements Provider.
func (p *FakeProvider) Open(index int) (Device, error) {
	if index < 0 || index >= p.N {
		return nil, fmt.Errorf("fake provider: no adapter %d", index)
	}
	if p.FailOpen[index] {
		return nil, fmt.Errorf("fake provider: adapter %d refuses to open", index)
	}
	f := NewFake()
	f.name, f.index = fakeName(index), index
	p.mu.Lock()
	p.opened = append(p.opened, f)
	p.idx = append(p.idx, index)
	p.mu.Unlock()
	return f, nil
}

// OpenedIndices returns the adapter indices Open was called with (successfully), in order.
func (p *FakeProvider) OpenedIndices() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.idx...)
}

// Device returns the Fake opened on adapter index (the latest), or nil.
func (p *FakeProvider) Device(index int) *Fake {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out *Fake
	for i, n := range p.idx {
		if n == index {
			out = p.opened[i]
		}
	}
	return out
}

// MarkFailed simulates a device that failed for good (a lost-submission integrity failure): Failed
// reports it from now on. It does not change what the other methods return.
func (f *Fake) MarkFailed(msg string) { f.failMsg.Store(&msg) }

// Failed implements FailureReporter.
func (f *Fake) Failed() (bool, string) {
	if m := f.failMsg.Load(); m != nil {
		return true, *m
	}
	return false, ""
}
